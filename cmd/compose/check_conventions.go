package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/scanner"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/vanclief/ez"
)

const (
	ruleSemicolon      = "semicolon"
	ruleEzMessageMatch = "ez-message-match"
)

// finding is a violation at its physical position, which //line directives do
// not move, because git diff and //nolint comments go by physical lines.
type finding struct {
	file string
	abs  string
	line int
	col  int
	rule string
	msg  string
}

type targetFile struct {
	shown string
	abs   string
}

type lineRange struct {
	start int
	end   int
}

type changeFilter struct {
	untracked map[string]bool
	changed   map[string][]lineRange
}

func (cf *changeFilter) includes(absPath string, line int) bool {
	if cf == nil {
		return true
	}
	if cf.untracked[absPath] {
		return true
	}
	for _, r := range cf.changed[absPath] {
		if line >= r.start && line <= r.end {
			return true
		}
	}
	return false
}

// checkConventions runs compose's built-in Go convention checks across the
// given package patterns or file paths. When since is non-empty, only findings
// on lines changed since that git revision, which the caller resolves with
// resolveRevision, and in untracked .go files are returned.
func checkConventions(patterns []string, since string) ([]finding, error) {
	files, err := collectGoFiles(patterns)
	if err != nil {
		return nil, ez.Wrap(err)
	}

	var filter *changeFilter
	if since != "" {
		filter, err = loadChangeFilter(since)
		if err != nil {
			return nil, ez.Wrap(err)
		}
	}

	var findings []finding
	for _, tf := range files {
		fileFindings, err := checkGoFile(tf)
		if err != nil {
			return nil, ez.Wrap(err)
		}
		for _, f := range fileFindings {
			if filter.includes(f.abs, f.line) {
				findings = append(findings, f)
			}
		}
	}
	return findings, nil
}

// goPackage holds the fields of go list's output that the checks read.
type goPackage struct {
	Dir            string
	ImportPath     string
	GoFiles        []string
	CgoFiles       []string
	IgnoredGoFiles []string
	TestGoFiles    []string
	XTestGoFiles   []string
	Error          *struct {
		Err string
	}
}

func (p goPackage) files() []string {
	return slices.Concat(p.GoFiles, p.CgoFiles, p.IgnoredGoFiles, p.TestGoFiles, p.XTestGoFiles)
}

// listPackages resolves package patterns with go list, so they select the same
// packages as in every other go command.
func listPackages(patterns []string) ([]goPackage, error) {
	args := []string{
		"list", "-e", "-find",
		"-json=Dir,ImportPath,GoFiles,CgoFiles,IgnoredGoFiles,TestGoFiles,XTestGoFiles,Error",
		"--",
	}
	out, err := commandOutput("go", append(args, patterns...)...)
	if err != nil {
		return nil, ez.New(ez.EINVALID, "cannot list packages: "+ez.ErrorMessage(err), err)
	}

	var packages []goPackage
	decoder := json.NewDecoder(strings.NewReader(out))
	for {
		var pkg goPackage
		err := decoder.Decode(&pkg)
		if errors.Is(err, io.EOF) {
			return packages, nil
		}
		if err != nil {
			return nil, ez.New(ez.EINTERNAL, "cannot read the output of go list: "+err.Error(), err)
		}
		// A package that does not load but has files is still checked: go vet
		// and golangci-lint report what is wrong with it.
		if pkg.Error != nil && len(pkg.files()) == 0 {
			return nil, ez.New(ez.EINVALID, "cannot load "+pkg.ImportPath+": "+pkg.Error.Err, nil)
		}
		packages = append(packages, pkg)
	}
}

// isGoFile reports whether an argument names a Go file and not a package, by
// the rule of the go command: an import path can end in ".go" too.
func isGoFile(arg string) bool {
	if !strings.HasSuffix(arg, ".go") {
		return false
	}
	info, err := os.Stat(arg)
	return err == nil && !info.IsDir()
}

// collectGoFiles resolves package patterns and ".go" file paths into a
// deduplicated, sorted list of Go source files. The files a build constraint
// excludes from a package are included.
func collectGoFiles(patterns []string) ([]targetFile, error) {
	seen := map[string]bool{}
	var files []targetFile

	addFile := func(path, shown string) error {
		abs, err := resolvePath(path)
		if err != nil {
			return ez.Wrap(err)
		}
		if seen[abs] {
			return nil
		}
		seen[abs] = true
		files = append(files, targetFile{shown: shown, abs: abs})
		return nil
	}

	var packagePatterns []string
	for _, pattern := range patterns {
		if !isGoFile(pattern) {
			packagePatterns = append(packagePatterns, pattern)
			continue
		}
		err := addFile(pattern, filepath.Clean(pattern))
		if err != nil {
			return nil, ez.Wrap(err)
		}
	}

	if len(packagePatterns) > 0 {
		packages, err := listPackages(packagePatterns)
		if err != nil {
			return nil, ez.Wrap(err)
		}
		cwd, err := resolvePath(".")
		if err != nil {
			return nil, ez.Wrap(err)
		}
		for _, pkg := range packages {
			dir, err := resolvePath(pkg.Dir)
			if err != nil {
				return nil, ez.Wrap(err)
			}
			shownDir, err := filepath.Rel(cwd, dir)
			if err != nil {
				// No relative path leads to another Windows drive.
				shownDir = dir
			}
			for _, name := range pkg.files() {
				err = addFile(filepath.Join(dir, name), filepath.Join(shownDir, name))
				if err != nil {
					return nil, ez.Wrap(err)
				}
			}
		}
	}

	slices.SortFunc(files, func(a, b targetFile) int {
		return strings.Compare(a.shown, b.shown)
	})
	return files, nil
}

func resolvePath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", ez.New(ez.EINTERNAL, "cannot resolve "+path+": "+err.Error(), err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return abs, nil
	}
	return resolved, nil
}

func checkGoFile(tf targetFile) ([]finding, error) {
	src, err := os.ReadFile(tf.abs)
	if err != nil {
		return nil, ez.New(ez.EINVALID, "cannot read "+tf.shown+": "+err.Error(), err)
	}

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, tf.shown, src, parser.ParseComments)
	if err != nil {
		// Let go vet / golangci-lint report syntax errors once rather than
		// failing early with a duplicate parse error.
		return nil, nil
	}
	if isBuildIgnored(file) || isGeneratedFile(file) || file.Name.Name == "documentation" {
		return nil, nil
	}

	var findings []finding
	findings = append(findings, checkSemicolons(tf, fset, file, src)...)
	if !strings.HasSuffix(tf.shown, "_test.go") {
		findings = append(findings, checkEzMessageMatch(tf, fset, file)...)
	}

	if len(findings) == 0 {
		return nil, nil
	}

	var kept []finding
	for _, f := range findings {
		if !isSuppressed(fset, file, src, f.line, f.rule) {
			kept = append(kept, f)
		}
	}
	slices.SortFunc(kept, func(a, b finding) int {
		if a.line != b.line {
			return a.line - b.line
		}
		if a.col != b.col {
			return a.col - b.col
		}
		return strings.Compare(a.rule, b.rule)
	})
	return kept, nil
}

func isBuildIgnored(file *ast.File) bool {
	for _, group := range file.Comments {
		if group.Pos() > file.Package {
			return false
		}
		for _, comment := range group.List {
			if !constraint.IsGoBuild(comment.Text) {
				continue
			}
			expr, err := constraint.Parse(comment.Text)
			if err != nil {
				return false
			}
			tag, ok := expr.(*constraint.TagExpr)
			return ok && tag.Tag == "ignore"
		}
	}
	return false
}

func isGeneratedFile(file *ast.File) bool {
	for _, group := range file.Comments {
		if group.Pos() > file.Package {
			return false
		}
		for _, comment := range group.List {
			if strings.HasPrefix(comment.Text, "// Code generated ") && strings.HasSuffix(comment.Text, "DO NOT EDIT.") {
				return true
			}
		}
	}
	return false
}

type scannedToken struct {
	pos token.Pos
	tok token.Token
	lit string
}

// checkSemicolons flags every explicit ';' token outside the two separators
// of a three-clause `for init; cond; post` header.
func checkSemicolons(tf targetFile, fset *token.FileSet, file *ast.File, src []byte) []finding {
	tokenFile := fset.File(file.Package)
	if tokenFile == nil {
		return nil
	}

	var s scanner.Scanner
	s.Init(tokenFile, src, nil, 0)

	var tokens []scannedToken
	hasExplicit := false
	for {
		pos, tok, lit := s.Scan()
		if tok == token.EOF {
			break
		}
		tokens = append(tokens, scannedToken{pos: pos, tok: tok, lit: lit})
		if tok == token.SEMICOLON && lit == ";" {
			hasExplicit = true
		}
	}
	if !hasExplicit {
		return nil
	}

	allowed := map[token.Pos]bool{}
	ast.Inspect(file, func(node ast.Node) bool {
		forStmt, ok := node.(*ast.ForStmt)
		if !ok || forStmt.Body == nil {
			return true
		}
		start := forStmt.For
		end := forStmt.Body.Lbrace
		idx, _ := slices.BinarySearchFunc(tokens, start, func(t scannedToken, target token.Pos) int {
			return int(t.pos - target)
		})
		depth := 0
		for i := idx; i < len(tokens) && tokens[i].pos < end; i++ {
			switch tokens[i].tok {
			case token.LPAREN, token.LBRACK, token.LBRACE:
				depth++
			case token.RPAREN, token.RBRACK, token.RBRACE:
				if depth > 0 {
					depth--
				}
			case token.SEMICOLON:
				if depth == 0 && tokens[i].lit == ";" {
					allowed[tokens[i].pos] = true
				}
			}
		}
		return true
	})

	var findings []finding
	for _, t := range tokens {
		if t.tok != token.SEMICOLON || t.lit != ";" || allowed[t.pos] {
			continue
		}
		position := fset.PositionFor(t.pos, false)
		findings = append(findings, finding{
			file: tf.shown,
			abs:  tf.abs,
			line: position.Line,
			col:  position.Column,
			rule: ruleSemicolon,
			msg:  "explicit semicolon outside a three-clause for header; put each statement on its own line",
		})
	}
	return findings
}

// checkEzMessageMatch flags production code that classifies ez errors by
// inspecting ez.ErrorMessage(...) with string matching instead of
// ez.ErrorCode(err).
func checkEzMessageMatch(tf targetFile, fset *token.FileSet, file *ast.File) []finding {
	ezPkg := importLocalName(file, "github.com/vanclief/ez")
	if ezPkg == "" {
		return nil
	}
	stringsPkg := importLocalName(file, "strings")

	var findings []finding
	ast.Inspect(file, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.CallExpr:
			if stringsPkg == "" {
				return true
			}
			sel, ok := n.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if !isPackageName(sel.X, stringsPkg) {
				return true
			}
			switch sel.Sel.Name {
			case "Contains", "HasPrefix", "HasSuffix", "EqualFold":
				for _, arg := range n.Args {
					if isEzErrorMessageCall(arg, ezPkg) {
						position := fset.PositionFor(n.Pos(), false)
						findings = append(findings, finding{
							file: tf.shown,
							abs:  tf.abs,
							line: position.Line,
							col:  position.Column,
							rule: ruleEzMessageMatch,
							msg:  "classify ez errors with ez.ErrorCode(err) rather than matching ez.ErrorMessage(err)",
						})
						break
					}
				}
			}
		case *ast.BinaryExpr:
			if n.Op != token.EQL && n.Op != token.NEQ {
				return true
			}
			matchesLeft := isEzErrorMessageCall(n.X, ezPkg) && isNonEmptyStringLit(n.Y)
			matchesRight := isEzErrorMessageCall(n.Y, ezPkg) && isNonEmptyStringLit(n.X)
			if matchesLeft || matchesRight {
				position := fset.PositionFor(n.Pos(), false)
				findings = append(findings, finding{
					file: tf.shown,
					abs:  tf.abs,
					line: position.Line,
					col:  position.Column,
					rule: ruleEzMessageMatch,
					msg:  "classify ez errors with ez.ErrorCode(err) rather than comparing ez.ErrorMessage(err)",
				})
			}
		}
		return true
	})
	return findings
}

func importLocalName(file *ast.File, targetPath string) string {
	for _, imp := range file.Imports {
		importPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil || importPath != targetPath {
			continue
		}
		if imp.Name != nil {
			if imp.Name.Name == "_" || imp.Name.Name == "." {
				return ""
			}
			return imp.Name.Name
		}
		parts := strings.Split(importPath, "/")
		return parts[len(parts)-1]
	}
	return ""
}

func isEzErrorMessageCall(expr ast.Expr, ezPkg string) bool {
	for {
		paren, ok := expr.(*ast.ParenExpr)
		if !ok {
			break
		}
		expr = paren.X
	}
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "ErrorMessage" {
		return false
	}
	return isPackageName(sel.X, ezPkg)
}

// isPackageName reports whether expr is the name of the package imported as
// name. The parser leaves Obj nil on the name of an import and sets it on one
// that a declaration in the file, such as a parameter, shadows.
func isPackageName(expr ast.Expr, name string) bool {
	ident, ok := expr.(*ast.Ident)
	return ok && ident.Name == name && ident.Obj == nil
}

func isNonEmptyStringLit(expr ast.Expr) bool {
	for {
		paren, ok := expr.(*ast.ParenExpr)
		if !ok {
			break
		}
		expr = paren.X
	}
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return false
	}
	val, err := strconv.Unquote(lit.Value)
	return err == nil && val != ""
}

// isSuppressed reports whether a //nolint comment on line (or a standalone
// //nolint comment on line-1) suppresses rule.
func isSuppressed(fset *token.FileSet, file *ast.File, src []byte, line int, rule string) bool {
	for _, group := range file.Comments {
		for _, comment := range group.List {
			pos := fset.PositionFor(comment.Pos(), false)
			if pos.Line == line && nolintMatches(comment.Text, rule) {
				return true
			}
			if pos.Line == line-1 && isStandaloneComment(src, pos.Offset) && nolintMatches(comment.Text, rule) {
				return true
			}
		}
	}
	return false
}

func isStandaloneComment(src []byte, offset int) bool {
	if offset < 0 || offset > len(src) {
		return false
	}
	for i := offset - 1; i >= 0; i-- {
		if src[i] == '\n' {
			return true
		}
		if src[i] != ' ' && src[i] != '\t' && src[i] != '\r' {
			return false
		}
	}
	return true
}

func nolintMatches(commentText, rule string) bool {
	if !strings.HasPrefix(commentText, "//") {
		return false
	}
	rest := strings.TrimSpace(strings.TrimPrefix(commentText, "//"))
	if !strings.HasPrefix(rest, "nolint") {
		return false
	}
	rest = strings.TrimPrefix(rest, "nolint")
	if rest == "" || rest[0] == ' ' || rest[0] == '\t' || strings.HasPrefix(rest, "//") {
		return true
	}
	if rest[0] != ':' {
		return false
	}
	rest = strings.TrimPrefix(rest, ":")
	idx := strings.Index(rest, "//")
	if idx >= 0 {
		rest = rest[:idx]
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return false
	}
	for _, name := range strings.Split(fields[0], ",") {
		trimmed := strings.TrimSpace(name)
		if trimmed == "all" || trimmed == rule {
			return true
		}
	}
	return false
}

// resolveRevision returns the object name of the single git revision rev, so
// rev is never read as an option or a range by the commands that take it.
func resolveRevision(rev string) (string, error) {
	out, err := commandOutput("git", "rev-parse", "--verify", "--end-of-options", rev)
	if err != nil {
		return "", ez.New(ez.EINVALID, "cannot resolve -since "+rev+": "+ez.ErrorMessage(err), err)
	}
	// --verify accepts a range and prints a line for each of its ends.
	resolved := strings.TrimSpace(out)
	if strings.Contains(resolved, "\n") {
		return "", ez.New(ez.EINVALID, "cannot resolve -since "+rev+": it is a range and not a single revision", nil)
	}
	return resolved, nil
}

// loadChangeFilter reads git diff against rev, as resolved by resolveRevision,
// and untracked .go files so built-in convention findings can be scoped to
// changed lines.
func loadChangeFilter(rev string) (*changeFilter, error) {
	rootOut, err := commandOutput("git", "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, ez.New(ez.EINVALID, "cannot resolve the git repository for -since: "+ez.ErrorMessage(err), err)
	}
	repoRoot, err := resolvePath(strings.TrimSpace(rootOut))
	if err != nil {
		return nil, ez.Wrap(err)
	}

	// Each option pins a part of the output that the user's git configuration
	// can change and parseDiffRanges depends on.
	diffOut, err := commandOutput(
		"git", "-c", "core.quotepath=true",
		"diff", "--unified=0", "--inter-hunk-context=0", "--no-color", "--no-ext-diff", "--no-textconv",
		"--no-relative", "--src-prefix=a/", "--dst-prefix=b/", "--diff-filter=AMCR", rev, "--",
	)
	if err != nil {
		return nil, ez.New(ez.EINVALID, "cannot diff against "+rev+": "+ez.ErrorMessage(err), err)
	}
	changed, err := parseDiffRanges(repoRoot, diffOut)
	if err != nil {
		return nil, ez.Wrap(err)
	}

	untrackedOut, err := commandOutput("git", "ls-files", "-z", "--others", "--exclude-standard", "--full-name", "--", ":(top)*.go")
	if err != nil {
		return nil, ez.New(ez.EINVALID, "cannot list untracked files: "+ez.ErrorMessage(err), err)
	}

	untracked := map[string]bool{}
	for _, rel := range strings.Split(untrackedOut, "\x00") {
		if rel == "" {
			continue
		}
		abs, err := resolvePath(filepath.Join(repoRoot, filepath.FromSlash(rel)))
		if err != nil {
			return nil, ez.Wrap(err)
		}
		untracked[abs] = true
	}

	return &changeFilter{
		untracked: untracked,
		changed:   changed,
	}, nil
}

// commandOutput runs a command and returns its standard output. The message of
// its error is what the command wrote to standard error.
func commandOutput(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", ez.New(ez.EINTERNAL, msg, err)
	}
	return stdout.String(), nil
}

func parseDiffRanges(repoRoot, diff string) (map[string][]lineRange, error) {
	changed := map[string][]lineRange{}
	currentFile := ""
	// An added line that starts with "++ " looks like a "+++ " header, which
	// only comes before the first hunk of a file.
	inHeader := false

	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			currentFile = ""
			inHeader = true
			continue
		}
		if inHeader && strings.HasPrefix(line, "+++ ") {
			path, err := parseDiffPath(strings.TrimPrefix(line, "+++ "))
			if err != nil {
				return nil, ez.Wrap(err)
			}
			currentFile, err = resolvePath(filepath.Join(repoRoot, filepath.FromSlash(path)))
			if err != nil {
				return nil, ez.Wrap(err)
			}
			continue
		}

		if currentFile == "" || !strings.HasPrefix(line, "@@ ") {
			continue
		}
		inHeader = false
		r, ok := parseHunkHeader(line)
		if ok {
			changed[currentFile] = append(changed[currentFile], r)
		}
	}
	return changed, nil
}

// parseDiffPath returns the repository-relative path in a "+++ " header. Git
// ends the header with a tab when the path has a space, and writes a path with
// special characters as a C string, whose escapes Go also has.
func parseDiffPath(header string) (string, error) {
	path := strings.TrimSuffix(header, "\t")
	if strings.HasPrefix(path, `"`) {
		unquoted, err := strconv.Unquote(path)
		if err != nil {
			return "", ez.New(ez.EINTERNAL, "cannot read the path "+path+" in the output of git diff: "+err.Error(), err)
		}
		path = unquoted
	}
	return strings.TrimPrefix(path, "b/"), nil
}

// parseHunkHeader extracts the new-file line range from a unified diff header
// of the form "@@ -a[,b] +c[,d] @@".
func parseHunkHeader(line string) (lineRange, bool) {
	plusIdx := strings.Index(line, "+")
	if plusIdx < 0 {
		return lineRange{}, false
	}
	rest := line[plusIdx+1:]
	spaceIdx := strings.IndexByte(rest, ' ')
	if spaceIdx >= 0 {
		rest = rest[:spaceIdx]
	}
	startStr, countStr, hasCount := strings.Cut(rest, ",")
	start, err := strconv.Atoi(startStr)
	if err != nil {
		return lineRange{}, false
	}
	count := 1
	if hasCount {
		count, err = strconv.Atoi(countStr)
		if err != nil {
			return lineRange{}, false
		}
	}
	if count == 0 {
		return lineRange{}, false
	}
	return lineRange{start: start, end: start + count - 1}, true
}
