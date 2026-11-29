// Command compose is the command line tool of the compose module.
//
// Install it with
//
//	go install github.com/vanclief/compose/cmd/compose@latest
//
// The reference subcommand renders the API reference page of an OpenAPI
// spec, optionally showing what changed since a base spec, to a file, to
// stdout, or from a local HTTP server that re-renders on every request:
//
//	compose reference -head openapi.yaml -base previous.yaml -out page.html
//	compose reference -head openapi.yaml -base previous.yaml -serve 127.0.0.1:8090
//
// The descriptions subcommand writes the doc comments of the Go types under
// the directories given, and of their fields, as the JSON file the route
// registry loads with api.Descriptions, to a file or to stdout:
//
//	compose descriptions -out descriptions.json .
//
// The check subcommand runs Go best-practice checks (built-in convention
// checks, go vet, and golangci-lint with compose's embedded configuration, plus
// optional nilaway and race-detector tests):
//
//	compose check ./...
//	compose check -since origin/master ./...
//
// Exit codes are 0 on success, 1 on a runtime error and 2 on a usage error.
package main

import (
	"fmt"
	"io"
	"os"
)

const usage = `Usage: compose <command> [flags]

Commands:
  check          run Go best-practice and convention checks
  reference      render the API reference page of an OpenAPI spec
  descriptions   write the doc comments of Go types for api.Descriptions
  help           show this help

Run 'compose <command> -h' for the flags of a command.
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run executes the command in args and returns the process exit code.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}

	switch args[0] {
	case "check":
		return runCheck(args[1:], stdout, stderr)
	case "reference":
		return runReference(args[1:], stdout, stderr)
	case "descriptions":
		return runDescriptions(args[1:], stdout, stderr)
	case "help", "-h", "-help", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	}

	fmt.Fprintf(stderr, "compose: unknown command %q\n\n", args[0])
	fmt.Fprint(stderr, usage)
	return 2
}
