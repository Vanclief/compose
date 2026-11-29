package main

import (
	"bytes"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/scanner"
	"go/token"
	"io/fs"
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
// on lines changed since that git revision (and in untracked .go files) are
// returned.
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

// collectGoFiles resolves Go package patterns (such as "./...", "./pkg/...",
// "./pkg", ".", or a single ".go" file) into a deduplicated, sorted list of
// Go source files.
func collectGoFiles(patterns []string) ([]targetFile, error) {
	seen := map[string]bool{}
	var files []targetFile

	addFile := func(path, shown string) error {
		abs, err := resolvePath(path)
		if err != nil {
			return ez.New(ez.EINVALID, "cannot resolve "+shown+": "+err.Error(), err)
		}
		if seen[abs] {
			return nil
		}
		seen[abs] = true
		files = append(files, targetFile{shown: shown, abs: abs})
		return nil
	}

	for _, pattern := range patterns {
		recursive := false
		target := pattern
		if target == "..." {
			recursive = true
			target = "."
		} else if strings.HasSuffix(target, "/...") {
			recursive = true
			target = strings.TrimSuffix(target, "/...")
			if target == "" {
				target = "."
			}
		}
		target = filepath.FromSlash(target)

		info, err := os.Stat(target)
		if err != nil {
			return nil, ez.New(ez.EINVALID, "cannot read "+pattern+": "+err.Error(), err)
		}

		if !info.IsDir() {
			if recursive {
				return nil, ez.New(ez.EINVALID, pattern+" is not a directory", nil)
			}
			if strings.HasSuffix(target, ".go") {
				err = addFile(target, filepath.Clean(target))
				if err != nil {
					return nil, ez.Wrap(err)
				}
			}
			continue
		}

		if !recursive {
			entries, err := os.ReadDir(target)
			if err != nil {
				return nil, ez.New(ez.EINVALID, "cannot read "+target+": "+err.Error(), err)
			}
			for _, entry := range entries {
				name := entry.Name()
				if entry.IsDir() || !strings.HasSuffix(name, ".go") || isIgnoredName(name) {
					continue
				}
				full := filepath.Join(target, name)
				if !isRegularFile(full, entry) {
					continue
				}
				err = addFile(full, filepath.Clean(full))
				if err != nil {
					return nil, ez.Wrap(err)
				}
			}
			continue
		}

		root := filepath.Clean(target)
		err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return ez.New(ez.EINVALID, "cannot read "+path+": "+err.Error(), err)
			}
			name := entry.Name()
			if entry.IsDir() {
				if path != root && isSkippedDir(name) {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(name, ".go") || isIgnoredName(name) || !isRegularFile(path, entry) {
				return nil
			}
			return addFile(path, filepath.Clean(path))
		})
		if err != nil {
			return nil, ez.Wrap(err)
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
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return abs, nil
	}
	return resolved, nil
}

func isIgnoredName(name string) bool {
	return strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")
}

func isSkippedDir(name string) bool {
	return name == "vendor" || name == "testdata" || isIgnoredName(name)
}

func isRegularFile(path string, entry fs.DirEntry) bool {
	if entry.Type()&fs.ModeSymlink == 0 {
		return entry.Type().IsRegular()
	}
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func checkGoFile(tf targetFile) ([]finding, error) {
	src, err := os.ReadFile(tf.abs)
	if err != nil {
		return nil, ez.New(ez.EINVALID, "cannot read "+tf.shown+": "+err.Error(), err)
	}

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, tf.shown, src, parser.ParseComments|parser.SkipObjectResolution)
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
		position := fset.Position(t.pos)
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
			ident, ok := sel.X.(*ast.Ident)
			if !ok || ident.Name != stringsPkg {
				return true
			}
			switch sel.Sel.Name {
			case "Contains", "HasPrefix", "HasSuffix", "EqualFold":
				for _, arg := range n.Args {
					if isEzErrorMessageCall(arg, ezPkg) {
						position := fset.Position(n.Pos())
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
				position := fset.Position(n.Pos())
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
	ident, ok := sel.X.(*ast.Ident)
	return ok && ident.Name == ezPkg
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
			pos := fset.Position(comment.Pos())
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

// loadChangeFilter reads git diff against rev and untracked .go files so
// built-in convention findings can be scoped to changed lines.
func loadChangeFilter(rev string) (*changeFilter, error) {
	rootOut, err := runGit("rev-parse", "--show-toplevel")
	if err != nil {
		return nil, ez.New(ez.EINVALID, "cannot resolve git repository for -since "+rev+": "+err.Error(), err)
	}
	repoRoot, err := resolvePath(strings.TrimSpace(rootOut))
	if err != nil {
		return nil, ez.New(ez.EINTERNAL, "cannot resolve repository root: "+err.Error(), err)
	}

	diffOut, err := runGit("-c", "core.quotepath=false", "-c", "diff.noprefix=false", "diff", "--unified=0", "--no-color", "--diff-filter=AMCR", rev, "--")
	if err != nil {
		return nil, ez.New(ez.EINVALID, "cannot diff against "+rev+": "+err.Error(), err)
	}

	changed := parseDiffRanges(repoRoot, diffOut)

	untrackedOut, err := runGit("-c", "core.quotepath=false", "ls-files", "--others", "--exclude-standard", "--full-name", "--", "*.go")
	if err != nil {
		return nil, ez.New(ez.EINVALID, "cannot list untracked files: "+err.Error(), err)
	}

	untracked := map[string]bool{}
	for _, rel := range strings.Split(untrackedOut, "\n") {
		rel = strings.TrimSpace(rel)
		if rel == "" {
			continue
		}
		abs, err := resolvePath(filepath.Join(repoRoot, filepath.FromSlash(rel)))
		if err != nil {
			continue
		}
		untracked[abs] = true
	}

	return &changeFilter{
		untracked: untracked,
		changed:   changed,
	}, nil
}

func runGit(args ...string) (string, error) {
	cmd := exec.Command("git", args...)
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

func parseDiffRanges(repoRoot, diff string) map[string][]lineRange {
	changed := map[string][]lineRange{}
	currentFile := ""

	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "+++ ") {
			path := strings.TrimPrefix(line, "+++ ")
			if path == "/dev/null" {
				currentFile = ""
				continue
			}
			path = strings.TrimPrefix(path, "b/")
			abs, err := resolvePath(filepath.Join(repoRoot, filepath.FromSlash(path)))
			if err != nil {
				currentFile = ""
				continue
			}
			currentFile = abs
			continue
		}

		if currentFile == "" || !strings.HasPrefix(line, "@@ ") {
			continue
		}
		r, ok := parseHunkHeader(line)
		if ok {
			changed[currentFile] = append(changed[currentFile], r)
		}
	}
	return changed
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
