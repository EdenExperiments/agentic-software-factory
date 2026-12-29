package main

import (
	"fmt"
	"io"
	"strings"
)

const reviewctlVersion = "0.3.0"

func runCLI(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}
	cmd := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]

	switch cmd {
	case "review":
		return runReviewCmd(rest, stdout, stderr)
	case "template", "init-workflow":
		return runTemplateCmd(rest, stdout, stderr)
	case "eval":
		return runEvalCmd(rest, stdout, stderr)
	case "verify":
		return runVerifyCmd(rest, stdout, stderr)
	case "version", "-v", "--version":
		_, _ = fmt.Fprintf(stdout, "reviewctl %s\n", reviewctlVersion)
		return 0
	case "help", "-h", "--help":
		printUsage(stdout)
		return 0
	default:
		_, _ = fmt.Fprintf(stderr, "reviewctl: unknown subcommand %q\n\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprint(w, `reviewctl — zero-DB stateless review, offline verify & golden eval CLI

Usage:
  reviewctl <command> [flags]

Commands:
  review         Review a local git range or diff without Postgres/River
  verify         Verify a DSSE + in-toto Statement v1 evidence receipt offline
  template       Print the safe workflow_run GitHub Actions reference template
  init-workflow  Alias for template
  eval           Run golden evaluation suite (--writer, --adapter fake|live)
  version        Print reviewctl version
  help           Show this help message
`)
}
