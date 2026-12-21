// Command reviewctl is the zero-DB stateless CLI for running local/CI code reviews,
// emitting the safe workflow_run GitHub Actions template, and executing writer/review
// golden evaluation suites.
package main

import (
	"os"
)

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr))
}
