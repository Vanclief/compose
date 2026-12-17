package main

import (
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/vanclief/ez"
)

//go:embed check_golangci.yml
var embeddedGolangciConfig []byte

const checkUsage = `Usage:
  compose check [flags] [packages ...]

Runs Go best-practice checks on the given packages (default ./...):
  1. Built-in convention checks (no explicit semicolons outside three-clause
     for headers; no matching ez.ErrorMessage instead of ez.ErrorCode)
  2. go vet (skipped when -since is set, where golangci-lint runs govet on
     changed lines only)
  3. golangci-lint (v2) using compose's embedded configuration

With -nil, also runs nilaway for whole-program nil-dereference analysis.
With -race, also runs go test -count=1 -race on the target packages.
With -since, restricts built-in convention checks and golangci-lint findings
to lines added or modified since the given git revision (plus untracked .go
files).

Flags go before the packages.

Flags:
`

// runCheck runs the check subcommand and returns the exit code.
func runCheck(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, checkUsage)
		fs.PrintDefaults()
	}

	since := fs.String("since", "", "report only findings on lines changed since this git revision")
	runNil := fs.Bool("nil", false, "also run nilaway for nil-dereference analysis")
	runRace := fs.Bool("race", false, "also run go test -count=1 -race")
	printConfig := fs.Bool("print-config", false, "print the embedded golangci-lint v2 config and exit")

	err := fs.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		return 2
	}

	packages := fs.Args()
	for _, pkg := range packages {
		if strings.HasPrefix(pkg, "-") {
			return usageError(fs, stderr, fmt.Sprintf("unexpected argument %q: flags go before the packages", pkg))
		}
	}

	if *printConfig {
		if *since != "" || *runNil || *runRace || len(packages) > 0 {
			return usageError(fs, stderr, "-print-config cannot be combined with other flags or packages")
		}
		_, err = stdout.Write(embeddedGolangciConfig)
		if err != nil {
			return fail(stderr, ez.New(ez.EINTERNAL, "cannot write the config: "+err.Error(), err))
		}
		return 0
	}

	if len(packages) == 0 {
		packages = []string{"./..."}
	}

	rev := ""
	if *since != "" {
		rev, err = resolveRevision(*since)
		if err != nil {
			return fail(stderr, err)
		}
	}

	failed := false

	findings, err := checkConventions(packages, rev)
	if err != nil {
		return fail(stderr, err)
	}
	for _, f := range findings {
		fmt.Fprintf(stdout, "%s:%d:%d: %s (%s)\n", f.file, f.line, f.col, f.msg, f.rule)
	}
	if len(findings) > 0 {
		failed = true
	}

	if rev == "" {
		vetArgs := append([]string{"vet"}, packages...)
		ok, err := runTool("go", vetArgs, stdout, stderr, "go not found in PATH")
		if err != nil {
			return fail(stderr, err)
		}
		if !ok {
			failed = true
		}
	}

	lintOK, err := runGolangciLint(packages, rev, stdout, stderr)
	if err != nil {
		return fail(stderr, err)
	}
	if !lintOK {
		failed = true
	}

	if *runNil {
		nilOK, err := runTool(
			"nilaway",
			packages,
			stdout,
			stderr,
			"nilaway not found in PATH; install with: go install go.uber.org/nilaway/cmd/nilaway@latest",
		)
		if err != nil {
			return fail(stderr, err)
		}
		if !nilOK {
			failed = true
		}
	}

	if *runRace {
		testArgs := append([]string{"test", "-count=1", "-race"}, packages...)
		raceOK, err := runTool("go", testArgs, stdout, stderr, "go not found in PATH")
		if err != nil {
			return fail(stderr, err)
		}
		if !raceOK {
			failed = true
		}
	}

	if failed {
		return 1
	}
	return 0
}

func runGolangciLint(packages []string, since string, stdout, stderr io.Writer) (bool, error) {
	bin, err := exec.LookPath("golangci-lint")
	if err != nil {
		return false, ez.New(
			ez.EUNAVAILABLE,
			"golangci-lint not found in PATH; install v2 with: go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest",
			err,
		)
	}

	tmp, err := os.CreateTemp("", "compose-golangci-*.yml")
	if err != nil {
		return false, ez.New(ez.EINTERNAL, "cannot create temporary golangci-lint config: "+err.Error(), err)
	}
	cfgPath := tmp.Name()
	defer func() {
		_ = os.Remove(cfgPath)
	}()

	_, err = tmp.Write(embeddedGolangciConfig)
	if err != nil {
		_ = tmp.Close()
		return false, ez.New(ez.EINTERNAL, "cannot write temporary golangci-lint config: "+err.Error(), err)
	}
	err = tmp.Close()
	if err != nil {
		return false, ez.New(ez.EINTERNAL, "cannot close temporary golangci-lint config: "+err.Error(), err)
	}

	args := []string{"run", "-c", cfgPath}
	if since != "" {
		args = append(args, "--new-from-rev="+since)
	}
	paths, err := golangciPaths(packages)
	if err != nil {
		return false, ez.Wrap(err)
	}
	args = append(args, paths...)

	return execTool(bin, args, stdout, stderr)
}

// golangciPaths replaces each import path pattern with the directories of the
// packages it matches, because golangci-lint reads every argument as a path.
func golangciPaths(patterns []string) ([]string, error) {
	var paths []string
	for _, pattern := range patterns {
		if strings.HasPrefix(pattern, ".") || filepath.IsAbs(pattern) || isGoFile(pattern) {
			paths = append(paths, pattern)
			continue
		}
		packages, err := listPackages([]string{pattern})
		if err != nil {
			return nil, ez.Wrap(err)
		}
		// Without arguments golangci-lint would check every package.
		if len(packages) == 0 {
			return nil, ez.New(ez.EINVALID, pattern+" matched no packages", nil)
		}
		for _, pkg := range packages {
			paths = append(paths, pkg.Dir)
		}
	}
	return paths, nil
}

func runTool(name string, args []string, stdout, stderr io.Writer, missingMsg string) (bool, error) {
	bin, err := exec.LookPath(name)
	if err != nil {
		return false, ez.New(ez.EUNAVAILABLE, missingMsg, err)
	}
	return execTool(bin, args, stdout, stderr)
}

func execTool(bin string, args []string, stdout, stderr io.Writer) (bool, error) {
	cmd := exec.Command(bin, args...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return false, nil
	}
	return false, ez.New(ez.EINTERNAL, "cannot run "+bin+": "+err.Error(), err)
}
