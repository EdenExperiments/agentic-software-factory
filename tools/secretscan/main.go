// Command secretscan scans staged git diffs, tracked repository files, or
// explicit file paths for leaked secrets without ever printing raw secret values.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	fs := flag.NewFlagSet("secretscan", flag.ContinueOnError)
	staged := fs.Bool("staged", false, "scan staged git diff (git diff --cached)")
	all := fs.Bool("all", false, "scan all git-tracked files (git ls-files)")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	c := secretclassifier.New()
	var totalFindings int
	var err error

	switch {
	case *staged:
		totalFindings, err = scanStaged(c)
	case *all || fs.NArg() == 0:
		totalFindings, err = scanAllTracked(c)
	default:
		totalFindings, err = scanPaths(c, fs.Args())
	}

	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "secretscan: %v\n", err)
		return 2
	}
	if totalFindings > 0 {
		_, _ = fmt.Fprintf(os.Stderr, "secretscan: found %d potential secret(s); commit/scan blocked\n", totalFindings)
		return 1
	}
	return 0
}

func scanStaged(c *secretclassifier.Classifier) (int, error) {
	out, err := exec.Command("git", "-c", "core.hooksPath=/dev/null", "-c", "core.symlinks=false", "-c", "core.fsmonitor=false", "diff", "--cached", "--no-color", "-U0").Output()
	if err != nil {
		return 0, fmt.Errorf("git diff --cached: %w", err)
	}
	findings := c.ScanDiff(string(out))
	for _, f := range findings {
		_, _ = fmt.Fprintf(os.Stderr, "staged-diff:%d: [%s]\n", f.Line, f.Rule)
	}
	return len(findings), nil
}

func scanAllTracked(c *secretclassifier.Classifier) (int, error) {
	out, err := exec.Command("git", "-c", "core.hooksPath=/dev/null", "-c", "core.symlinks=false", "-c", "core.fsmonitor=false", "ls-files", "-z").Output()
	if err != nil {
		return 0, fmt.Errorf("git ls-files: %w", err)
	}
	rawPaths := bytes.Split(out, []byte{0})
	paths := make([]string, 0, len(rawPaths))
	for _, p := range rawPaths {
		if len(p) > 0 {
			paths = append(paths, string(p))
		}
	}
	return scanPaths(c, paths)
}

func scanPaths(c *secretclassifier.Classifier, paths []string) (int, error) {
	total := 0
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		data, err := readFileViaRoot(p)
		if err != nil {
			return total, fmt.Errorf("read %s: %w", p, err)
		}
		findings := c.ScanFile(p, data)
		for _, f := range findings {
			_, _ = fmt.Fprintf(os.Stderr, "%s:%d: [%s]\n", p, f.Line, f.Rule)
		}
		total += len(findings)
	}
	return total, nil
}

func readFileViaRoot(path string) ([]byte, error) {
	cleanPath := filepath.Clean(path)
	root, err := os.OpenRoot(filepath.Dir(cleanPath))
	if err != nil {
		return nil, fmt.Errorf("open root: %w", err)
	}
	defer func() { _ = root.Close() }()

	data, err := root.ReadFile(filepath.Base(cleanPath))
	if err != nil {
		return nil, fmt.Errorf("read file: %w", err)
	}
	return data, nil
}
