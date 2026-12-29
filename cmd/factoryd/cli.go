package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

const maxEnvFileBytes = 1 << 20 // 1 MiB

// RunOptions configures the `factoryd run` subcommand.
type RunOptions struct {
	ConfigPath string
	DryRun     bool
	EnvFile    string
	JSON       bool
}

// MigrateOptions configures the `factoryd migrate` subcommand.
type MigrateOptions struct {
	ConfigPath string
	EnvFile    string
	JSON       bool
}

// CLI dispatches factoryd subcommands (`run`, `migrate`, `doctor`) with
// injectable I/O, environment, probes, and execution callbacks for testing.
type CLI struct {
	Stdin        io.Reader
	Stdout       io.Writer
	Stderr       io.Writer
	Getenv       func(string) string
	DoctorProbes DoctorProbes
	RunDaemon    func(ctx context.Context, opts RunOptions) error
	RunMigrate   func(ctx context.Context, opts MigrateOptions) error
}

type commonFlags struct {
	configPath string
	envFile    string
	dryRun     bool
	jsonOut    bool
}

// Run parses CLI arguments, handles `--help`, dispatches `run`, `migrate`, or
// `doctor`, and returns the POSIX process exit code.
func (c CLI) Run(ctx context.Context, args []string) int {
	if ctx == nil {
		ctx = context.Background()
	}
	c = c.withDefaults()

	shared, rest, exitCode, handled := c.parseGlobalFlags(args)
	if handled {
		return exitCode
	}
	if len(rest) == 0 {
		c.writeError("subcommand is required: run, migrate, or doctor")
		_, _ = io.WriteString(c.Stderr, topLevelUsage())
		return 2
	}

	subcmd := strings.TrimSpace(rest[0])
	subArgs := rest[1:]
	switch subcmd {
	case "help":
		return c.execHelp(subArgs)
	case "init":
		return c.execInit(shared, subArgs)
	case "config":
		return c.execConfig(shared, subArgs)
	case "status", "pause", "drain", "resume", "tasks":
		return c.execOpsCommand(ctx, subcmd, shared, subArgs)
	case "smoke-stub":
		return c.execSmokeStub(ctx, subArgs)
	case "doctor":
		return c.execDoctor(ctx, shared, subArgs)
	case "migrate":
		return c.execMigrate(ctx, shared, subArgs)
	case "run":
		return c.execRun(ctx, shared, subArgs)
	default:
		c.writeError(fmt.Sprintf("unknown subcommand %q", subcmd))
		_, _ = io.WriteString(c.Stderr, topLevelUsage())
		return 2
	}
}

func (c CLI) withDefaults() CLI {
	if c.Stdin == nil {
		c.Stdin = os.Stdin
	}
	if c.Stdout == nil {
		c.Stdout = os.Stdout
	}
	if c.Stderr == nil {
		c.Stderr = os.Stderr
	}
	if c.Getenv == nil {
		c.Getenv = os.Getenv
	}
	return c
}

func (c CLI) parseGlobalFlags(args []string) (commonFlags, []string, int, bool) {
	var shared commonFlags
	fs := flag.NewFlagSet("factoryd", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerCommonFlags(fs, &shared, true, true)

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = io.WriteString(c.Stdout, topLevelUsage())
			return commonFlags{}, nil, 0, true
		}
		c.writeError(err.Error())
		_, _ = io.WriteString(c.Stderr, topLevelUsage())
		return commonFlags{}, nil, 2, true
	}
	return shared, fs.Args(), 0, false
}

func registerCommonFlags(fs *flag.FlagSet, dst *commonFlags, includeDryRun, includeJSON bool) {
	fs.StringVar(&dst.configPath, "config", dst.configPath, "path to factoryd.yaml")
	fs.StringVar(&dst.envFile, "env-file", dst.envFile, "path to 0600 environment file")
	if includeDryRun {
		fs.BoolVar(&dst.dryRun, "dry-run", dst.dryRun, "run with FakeForge and FakeAgentAdapter without mutating GitHub")
	}
	if includeJSON {
		fs.BoolVar(&dst.jsonOut, "json", dst.jsonOut, "emit machine-readable JSON output")
	}
}

func (c CLI) execHelp(args []string) int {
	if len(args) > 0 {
		name := strings.TrimSpace(args[0])
		if name != "" {
			_, _ = io.WriteString(c.Stdout, subcommandUsage(name))
			return 0
		}
	}
	_, _ = io.WriteString(c.Stdout, topLevelUsage())
	return 0
}

func (c CLI) execDoctor(ctx context.Context, shared commonFlags, args []string) int {
	opts, ok, exitCode := c.parseSubcommandFlags("doctor", shared, args, false, true)
	if !ok {
		return exitCode
	}
	if opts.configPath == "" {
		c.writeSubcommandError("doctor", "--config is required", opts.jsonOut)
		return 2
	}

	probes := c.DoctorProbes
	if probes.Getenv == nil {
		probes.Getenv = c.Getenv
	}
	report := RunDoctor(ctx, DoctorOptions{
		ConfigPath: opts.configPath,
		EnvFile:    opts.envFile,
	}, probes)

	if opts.jsonOut {
		if err := writeIndentedJSON(c.Stdout, report); err != nil {
			c.writeError(fmt.Sprintf("encode doctor JSON: %v", err))
			return 1
		}
	} else {
		_, _ = io.WriteString(c.Stdout, FormatDoctorReportText(report))
	}

	if !report.OK {
		return 1
	}
	return 0
}

func (c CLI) execMigrate(ctx context.Context, shared commonFlags, args []string) int {
	opts, ok, exitCode := c.parseSubcommandFlags("migrate", shared, args, false, true)
	if !ok {
		return exitCode
	}
	if opts.configPath == "" {
		c.writeSubcommandError("migrate", "--config is required", opts.jsonOut)
		return 2
	}
	if c.RunMigrate == nil {
		c.writeSubcommandError("migrate", "migrate runner is not configured", opts.jsonOut)
		return 1
	}
	err := c.RunMigrate(ctx, MigrateOptions{
		ConfigPath: opts.configPath,
		EnvFile:    opts.envFile,
		JSON:       opts.jsonOut,
	})
	if err != nil {
		c.writeSubcommandError("migrate", err.Error(), opts.jsonOut)
		return 1
	}
	if opts.jsonOut {
		_ = writeIndentedJSON(c.Stdout, map[string]any{
			"ok":      true,
			"command": "migrate",
			"config":  opts.configPath,
		})
	} else {
		_, _ = fmt.Fprintf(c.Stdout, "migrations applied cleanly (%s)\n", opts.configPath)
	}
	return 0
}

func (c CLI) execRun(ctx context.Context, shared commonFlags, args []string) int {
	opts, ok, exitCode := c.parseSubcommandFlags("run", shared, args, true, true)
	if !ok {
		return exitCode
	}
	if opts.configPath == "" {
		c.writeSubcommandError("run", "--config is required", opts.jsonOut)
		return 2
	}
	if c.RunDaemon == nil {
		c.writeSubcommandError("run", "daemon runner is not configured", opts.jsonOut)
		return 1
	}
	err := c.RunDaemon(ctx, RunOptions{
		ConfigPath: opts.configPath,
		DryRun:     opts.dryRun,
		EnvFile:    opts.envFile,
		JSON:       opts.jsonOut,
	})
	if err != nil {
		c.writeSubcommandError("run", err.Error(), opts.jsonOut)
		return 1
	}
	return 0
}

func (c CLI) parseSubcommandFlags(
	name string,
	shared commonFlags,
	args []string,
	allowDryRun bool,
	allowJSON bool,
) (commonFlags, bool, int) {
	parsed := shared
	fs := flag.NewFlagSet("factoryd "+name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerCommonFlags(fs, &parsed, allowDryRun, allowJSON)

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = io.WriteString(c.Stdout, subcommandUsage(name))
			return commonFlags{}, false, 0
		}
		c.writeError(err.Error())
		_, _ = io.WriteString(c.Stderr, subcommandUsage(name))
		return commonFlags{}, false, 2
	}
	if fs.NArg() > 0 {
		c.writeError(fmt.Sprintf("unexpected arguments for %s: %s", name, strings.Join(fs.Args(), " ")))
		_, _ = io.WriteString(c.Stderr, subcommandUsage(name))
		return commonFlags{}, false, 2
	}
	parsed.configPath = strings.TrimSpace(parsed.configPath)
	if parsed.configPath == "" {
		parsed.configPath = strings.TrimSpace(c.Getenv("FACTORYD_CONFIG"))
	}
	parsed.envFile = strings.TrimSpace(parsed.envFile)
	return parsed, true, 0
}

func (c CLI) writeSubcommandError(command, msg string, jsonOut bool) {
	if jsonOut {
		_ = writeIndentedJSON(c.Stdout, map[string]any{
			"ok":      false,
			"command": command,
			"error":   msg,
		})
		return
	}
	c.writeError(msg)
}

func (c CLI) writeError(msg string) {
	_, _ = fmt.Fprintf(c.Stderr, "factoryd: %s\n", msg)
}

func writeIndentedJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func topLevelUsage() string {
	return `Usage:
  factoryd <command> [flags]

Commands:
  init        Generate starter factoryd.yaml, optional /factory.yml, and 0600 credentials
  config      Validate factoryd.yaml and optional /factory.yml (config validate)
  run         Start the factoryd daemon
  migrate     Apply embedded PostgreSQL goose and River schema migrations
  doctor      Verify Docker transport, bridges, RAM, secret permissions, and ext4 data_dir
  status      Query daemon operational state and metrics via local Ops API
  pause       Pause task dispatch via authenticated Ops API
  drain       Gracefully drain in-flight episodes via authenticated Ops API
  resume      Resume task dispatch via authenticated Ops API
  tasks       List active/queued tasks via Ops API
  smoke-stub  Run deterministic keyless modelstub or gitstub HTTP server for smoke tests
  help        Show help for factoryd or a subcommand

Flags:
  --config <path>     Path to factoryd.yaml configuration file
  --dry-run           Run in dry-run mode using FakeForge and FakeAgentAdapter (run only)
  --env-file <path>   Path to 0600 environment variable file
  --json              Emit structured JSON output
  --help              Show help information
`
}

func subcommandUsage(name string) string {
	switch name {
	case "init":
		return "Usage:\n  factoryd init [--config factoryd.yaml] [--repo-config factory.yml] [--env-file .env] [--signing-key key.pem] [--repo owner/name] [--transport native_bridge|containerized_host_gateway] [--interactive] [--force] [--json]\n"
	case "config":
		return "Usage:\n  factoryd config validate --config <path> [--repo-config <path>] [--repo owner/name] [--json]\n"
	case "status", "pause", "drain", "resume", "tasks":
		return fmt.Sprintf("Usage:\n  factoryd %s [--ops-url http://127.0.0.1:8080] [--config <path>] [--env-file <path>] [--token <bearer>] [--actor <name>] [--reason <text>] [--timeout 15s] [--json]\n", name)
	case "smoke-stub":
		return "Usage:\n  factoryd smoke-stub --mode <model|git> --listen <host:port>\n"
	case "run":
		return `Usage:
  factoryd run --config <path> [--dry-run] [--env-file <path>] [--json] [--help]

Flags:
  --config <path>     Path to factoryd.yaml configuration file (required)
  --dry-run           Run with FakeForge and FakeAgentAdapter without mutating GitHub
  --env-file <path>   Path to 0600 environment variable file
  --json              Emit structured JSON startup/error output
  --help              Show help for run
`
	case "migrate":
		return `Usage:
  factoryd migrate --config <path> [--env-file <path>] [--json] [--help]

Flags:
  --config <path>     Path to factoryd.yaml configuration file (required)
  --env-file <path>   Path to 0600 environment variable file
  --json              Emit structured JSON output
  --help              Show help for migrate
`
	case "doctor":
		return `Usage:
  factoryd doctor --config <path> [--env-file <path>] [--json] [--help]

Flags:
  --config <path>     Path to factoryd.yaml configuration file (required)
  --env-file <path>   Path to 0600 environment variable file to verify
  --json              Emit structured JSON diagnostic report
  --help              Show help for doctor
`
	default:
		return topLevelUsage()
	}
}

// BuildEnvLookup loads an optional 0600 KEY=VALUE env-file and returns a getenv
// closure where process environment variables take precedence over file values.
func BuildEnvLookup(envFile string, baseGetenv func(string) string) (func(string) string, error) {
	if baseGetenv == nil {
		baseGetenv = os.Getenv
	}
	trimmed := strings.TrimSpace(envFile)
	if trimmed == "" {
		return baseGetenv, nil
	}
	values, err := loadEnvFileValues(trimmed)
	if err != nil {
		return nil, err
	}
	return func(key string) string {
		if val := baseGetenv(key); val != "" {
			return val
		}
		return values[key]
	}, nil
}

func loadEnvFileValues(envFile string) (map[string]string, error) {
	raw, err := readHostFile(envFile)
	if err != nil {
		return nil, fmt.Errorf("read env-file %q: %w", envFile, err)
	}
	if len(raw) > maxEnvFileBytes {
		return nil, fmt.Errorf("env-file %q exceeds %d bytes", envFile, maxEnvFileBytes)
	}
	return parseEnvFileContent(raw)
}

func parseEnvFileContent(raw []byte) (map[string]string, error) {
	out := make(map[string]string)
	lines := strings.Split(string(raw), "\n")
	for idx, rawLine := range lines {
		line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("invalid env-file line %d: missing '='", idx+1)
		}
		key = strings.TrimSpace(key)
		if key == "" {
			return nil, fmt.Errorf("invalid env-file line %d: empty key", idx+1)
		}
		out[key] = unquoteEnvValue(strings.TrimSpace(val))
	}
	return out, nil
}

func unquoteEnvValue(val string) string {
	if len(val) >= 2 {
		if (val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'') {
			return val[1 : len(val)-1]
		}
	}
	return val
}
