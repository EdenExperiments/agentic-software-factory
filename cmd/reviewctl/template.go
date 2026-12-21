package main

import (
	_ "embed"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

//go:embed templates/workflow_run_review.yml
var workflowRunReviewTemplate string

func runTemplateCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("template", flag.ContinueOnError)
	fs.SetOutput(stderr)
	outPath := fs.String("out", "", "optional file path to write the workflow_run reference YAML")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "reviewctl template: unexpected arguments: %v\n", fs.Args())
		return 2
	}
	if err := writeOutput(strings.TrimSpace(*outPath), []byte(workflowRunReviewTemplate), stdout); err != nil {
		_, _ = fmt.Fprintf(stderr, "reviewctl template: %v\n", err)
		return 1
	}
	return 0
}

func writeOutput(outPath string, data []byte, stdout io.Writer) error {
	if outPath == "" {
		_, err := stdout.Write(data)
		return err
	}
	clean := filepath.Clean(outPath)
	dir := filepath.Dir(clean)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create output directory %q: %w", dir, err)
	}
	if err := os.WriteFile(clean, data, 0o600); err != nil {
		return fmt.Errorf("write output %q: %w", clean, err)
	}
	return nil
}
