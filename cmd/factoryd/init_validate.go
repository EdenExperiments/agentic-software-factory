package main

import (
	"bufio"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/EdenExperiments/agentic-software-factory/internal/llmproxy"
	"github.com/EdenExperiments/agentic-software-factory/pkg/core/config"
)

type initFlags struct {
	cfgPath, repoCfg, envFile, signingKey, repoSlug, transport string
	force, interact, jsonOut                                   bool
}

func (c CLI) execInit(shared commonFlags, args []string) int {
	o := initFlags{cfgPath: shared.configPath, envFile: shared.envFile, repoSlug: "your-org/your-repo", transport: string(config.LLMProxyTransportNativeBridge), jsonOut: shared.jsonOut}
	fs := flag.NewFlagSet("factoryd init", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.cfgPath, "config", o.cfgPath, "")
	fs.StringVar(&o.repoCfg, "repo-config", "", "")
	fs.StringVar(&o.envFile, "env-file", o.envFile, "")
	fs.StringVar(&o.signingKey, "signing-key", "", "")
	fs.StringVar(&o.repoSlug, "repo", o.repoSlug, "")
	fs.StringVar(&o.transport, "transport", o.transport, "")
	fs.BoolVar(&o.force, "force", false, "")
	fs.BoolVar(&o.interact, "interactive", false, "")
	fs.BoolVar(&o.jsonOut, "json", o.jsonOut, "")
	if err := fs.Parse(args); err != nil {
		return c.handleFlagError("init", err)
	}
	if fs.NArg() > 0 {
		c.writeSubcommandError("init", "unexpected arguments: "+strings.Join(fs.Args(), " "), o.jsonOut)
		return 2
	}
	return c.runInit(o)
}

func (c CLI) runInit(o initFlags) int {
	if o.interact {
		rd := bufio.NewReader(c.Stdin)
		_, _ = fmt.Fprintf(c.Stdout, "Enrolled repository [%s]: ", o.repoSlug)
		if l, err := rd.ReadString('\n'); err == nil {
			o.repoSlug = firstNonEmpty(l, o.repoSlug)
		}
		_, _ = fmt.Fprintf(c.Stdout, "Transport mode [%s]: ", o.transport)
		if l, err := rd.ReadString('\n'); err == nil {
			o.transport = firstNonEmpty(l, o.transport)
		}
	}
	o.cfgPath = firstNonEmpty(o.cfgPath, "factoryd.yaml")
	mode := config.LLMProxyTransportMode(strings.ToLower(strings.TrimSpace(o.transport)))
	owner, name, ok := strings.Cut(strings.TrimSpace(o.repoSlug), "/")
	if !mode.IsValid() || !ok || strings.TrimSpace(owner) == "" || strings.TrimSpace(name) == "" || strings.Contains(name, "/") {
		c.writeSubcommandError("init", fmt.Sprintf("invalid --transport %q or --repo %q", o.transport, o.repoSlug), o.jsonOut)
		return 2
	}
	created, err := writeInitArtifacts(o, strings.TrimSpace(owner), strings.TrimSpace(name), mode)
	if err != nil {
		c.writeSubcommandError("init", err.Error(), o.jsonOut)
		return 1
	}
	if o.jsonOut {
		_ = writeIndentedJSON(c.Stdout, map[string]any{"ok": true, "command": "init", "transport_mode": mode, "created": created})
		return 0
	}
	_, _ = fmt.Fprintf(c.Stdout, "created: %s\nNext: factoryd config validate --config %s && factoryd doctor --config %s\n", strings.Join(created, ", "), o.cfgPath, o.cfgPath)
	return 0
}

func writeInitArtifacts(o initFlags, owner, name string, mode config.LLMProxyTransportMode) ([]string, error) {
	targets := [][2]string{{o.cfgPath, renderStarterDaemonYAML(owner, name, mode)}}
	if strings.TrimSpace(o.repoCfg) != "" {
		targets = append(targets, [2]string{o.repoCfg, renderStarterRepoYAML(owner)})
	}
	if strings.TrimSpace(o.envFile) != "" {
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			return nil, err
		}
		targets = append(targets, [2]string{o.envFile, "# 0600 factoryd env file\nFACTORYD_OPS_TOKEN=" + hex.EncodeToString(buf) + "\n"})
	}
	if strings.TrimSpace(o.signingKey) != "" {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		der, err := x509.MarshalPKCS8PrivateKey(priv)
		if err != nil {
			return nil, err
		}
		targets = append(targets, [2]string{o.signingKey, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))})
	}
	created := make([]string, 0, len(targets))
	for _, t := range targets {
		if err := writeStarterFile(t[0], t[1], o.force); err != nil {
			return nil, err
		}
		created = append(created, t[0])
	}
	return created, nil
}

func writeStarterFile(path, content string, force bool) error {
	clean := filepath.Clean(strings.TrimSpace(path))
	if info, err := os.Lstat(clean); err == nil {
		if !info.Mode().IsRegular() || !force {
			return fmt.Errorf("refusing to overwrite %q (non-regular or pass --force)", clean)
		}
		if err := os.Chmod(clean, 0o600); err != nil {
			return err
		}
	}
	if dir := filepath.Dir(clean); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return err
		}
	}
	return os.WriteFile(clean, []byte(content), 0o600)
}

func renderStarterDaemonYAML(owner, name string, mode config.LLMProxyTransportMode) string {
	wL, uL, gw := llmproxy.DefaultWriterListenAddr, llmproxy.DefaultUntrustedListenAddr, ""
	if mode == config.LLMProxyTransportContainerizedHostGateway {
		wL, uL, gw = llmproxy.DefaultHostGatewayWriterListenAddr, llmproxy.DefaultHostGatewayUntrustedListenAddr, `, host_gateway_host: "host.docker.internal"`
	}
	return fmt.Sprintf("version: 1\ndata_dir: \"/var/lib/factoryd\"\npostgres: { migrator_url_env: \"FACTORYD_MIGRATOR_DSN\", factory_url_env: \"FACTORYD_FACTORY_DSN\", review_url_env: \"FACTORYD_REVIEW_DSN\", ops_url_env: \"FACTORYD_OPS_DSN\" }\ngithub: { auth_mode: app, app_id: 123456, private_key_path: \"/etc/factoryd/github-app.pem\", allow_public_repos: false, webhook: { enabled: false, listen_addr: \"127.0.0.1:8081\", secret_env: \"FACTORYD_WEBHOOK_SECRET\" } }\nops: { listen_addr: \"127.0.0.1:8080\", bearer_token_env: \"FACTORYD_OPS_TOKEN\" }\nllm_proxy: { transport_mode: %q%s, writer_subnet: \"10.200.28.0/24\", writer_listen_addr: %q, writer_docker_network: \"factory_writer_net\", untrusted_subnet: \"10.200.29.0/24\", untrusted_listen_addr: %q, untrusted_docker_network: \"factory_untrusted_net\", allowed_endpoints: [\"/v1/messages\", \"/v1/chat/completions\", \"/v1/responses\", \"/v1beta/models/{model}:generateContent\", \"/v1beta/models/{model}:streamGenerateContent\"], providers: { anthropic: { protocol: \"anthropic\", base_url: \"https://api.anthropic.com\", auth_mode: \"api_key\", api_key_env: \"ANTHROPIC_API_KEY\" }, local_ollama: { protocol: \"openai_chat\", base_url: \"http://127.0.0.1:11434/v1\", auth_mode: \"none\" } } }\nmodels: { aliases: { frontier: \"anthropic/claude-opus-4-6\", standard: \"anthropic/claude-sonnet-4-6\", fast: \"anthropic/claude-haiku-4-5\" }, pricing_usd_per_1m: { \"anthropic/claude-opus-4-6\": { input: 15.00, output: 75.00, cache_read: 1.50, cache_write: 18.75 }, \"anthropic/claude-sonnet-4-6\": { input: 3.00, output: 15.00, cache_read: 0.30, cache_write: 3.75 }, \"anthropic/claude-haiku-4-5\": { input: 0.80, output: 4.00, cache_read: 0.08, cache_write: 1.00 } } }\nbudgets: { global_max_cost_usd_per_day: 50.00, default_repo_max_cost_usd_per_day: 25.00, default_max_cost_usd_per_task: { low: 2.00, medium: 5.00, high: 12.00 }, default_external_pr_max_cost_usd_per_day: 10.00, default_external_pr_max_reviews_per_hour: 10, reservation_ttl: \"30m\" }\nconcurrency: { max_active_containers: 2, per_repo_max_active: 1 }\nsandbox: { writer_runtime: \"docker\", path_a_runtime: \"runsc\", allowed_image_prefixes: [\"ghcr.io/%s/factory-sandbox-\"], require_digest_pinning: true }\nretention: { artifacts_ttl: \"720h\", clones_ttl: \"24h\", sessions_ttl: \"168h\", river_jobs_ttl: \"720h\", unused_cache_volumes_ttl: \"168h\" }\nenrolled_repos: [{ owner: %q, name: %q, enabled: true, max_cost_usd_per_day: 25.00, active_poll_interval: \"10s\", idle_poll_interval: \"45s\" }]\n", string(mode), gw, wL, uL, owner, owner, name)
}

func renderStarterRepoYAML(owner string) string {
	return fmt.Sprintf("version: 1\nbranching: { mode: direct, auto_rebase_clean: true }\nissue_contract: { mode: form }\nsandbox: { image: \"ghcr.io/%s/factory-sandbox-go@sha256:0000000000000000000000000000000000000000000000000000000000000000\", network_mode: \"proxy_only\", cpu_limit: \"2.0\", memory_limit: \"4g\" }\nexecution: { default_adapter: opencode, default_model: standard, budgets: { max_cost_usd_per_task: { low: 2.00, medium: 5.00, high: 12.00 }, max_cost_usd_per_day: 25.00, max_tokens_per_run: 500000 } }\nquality: { auto_detect: true, language_pack: \"go\", owning_paths_enforcement: advisory, max_files_changed: 25, max_diff_lines: 1500 }\nreview: { enabled: true, send_back: { level: high }, max_rounds: 3, external_prs: { enabled: true, trust_policy: collaborators_only, run_tier0_tests: false } }\n", owner)
}

func (c CLI) execConfig(shared commonFlags, args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		_, _ = io.WriteString(c.Stdout, subcommandUsage("config"))
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	if strings.TrimSpace(args[0]) != "validate" {
		c.writeError(fmt.Sprintf("unknown config subcommand %q (expected validate)", args[0]))
		return 2
	}
	return c.execConfigValidate(shared, args[1:])
}

func (c CLI) execConfigValidate(shared commonFlags, args []string) int {
	cfgPath, repoPath, repoName, jsonOut := shared.configPath, "", "", shared.jsonOut
	fs := flag.NewFlagSet("factoryd config validate", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&cfgPath, "config", cfgPath, "")
	fs.StringVar(&repoPath, "repo-config", "", "")
	fs.StringVar(&repoName, "repo", "", "")
	fs.BoolVar(&jsonOut, "json", jsonOut, "")
	if err := fs.Parse(args); err != nil {
		return c.handleFlagError("config", err)
	}
	cfgPath = firstNonEmpty(cfgPath, c.Getenv("FACTORYD_CONFIG"))
	if fs.NArg() > 0 || cfgPath == "" {
		c.writeSubcommandError("config validate", "--config is required with no positional arguments", jsonOut)
		return 2
	}
	summary, err := validateConfigs(cfgPath, strings.TrimSpace(repoPath), strings.TrimSpace(repoName))
	if err != nil {
		c.writeSubcommandError("config validate", err.Error(), jsonOut)
		return 1
	}
	if jsonOut {
		_ = writeIndentedJSON(c.Stdout, summary)
		return 0
	}
	_, _ = fmt.Fprintf(c.Stdout, "valid daemon config %s (transport=%s, repos=%d)\n", cfgPath, summary["transport_mode"], summary["enrolled_repos"])
	if repoPath != "" {
		_, _ = fmt.Fprintf(c.Stdout, "valid repo config %s (clamped for %s)\n", repoPath, summary["repo"])
	}
	return 0
}

func validateConfigs(cfgPath, repoPath, repoName string) (map[string]any, error) {
	daemonCfg, err := loadDaemonConfigFile(cfgPath)
	if err != nil {
		return nil, err
	}
	if _, _, _, _, err := llmproxy.ResolveProxyTransport(daemonCfg.LLMProxy); err != nil {
		return nil, fmt.Errorf("validate llm_proxy transport: %w", err)
	}
	summary := map[string]any{"ok": true, "command": "config validate", "config": cfgPath, "transport_mode": daemonCfg.LLMProxy.EffectiveTransportMode(), "enrolled_repos": len(daemonCfg.EnrolledRepos)}
	if repoPath == "" {
		return summary, nil
	}
	rawRepo, err := readHostFile(repoPath)
	if err != nil {
		return nil, fmt.Errorf("read repo config %q: %w", repoPath, err)
	}
	repoCfg, err := config.ParseRepoConfig(rawRepo)
	if err != nil {
		return nil, fmt.Errorf("parse repo config %q: %w", repoPath, err)
	}
	if repoName == "" && len(daemonCfg.EnrolledRepos) > 0 {
		repoName = daemonCfg.EnrolledRepos[0].Owner + "/" + daemonCfg.EnrolledRepos[0].Name
	}
	if _, err := config.ClampRepoConfig(daemonCfg, repoName, repoCfg); err != nil {
		return nil, fmt.Errorf("clamp repo config %q: %w", repoPath, err)
	}
	summary["repo_config"], summary["repo"] = repoPath, repoName
	return summary, nil
}

func (c CLI) handleFlagError(name string, err error) int {
	if errors.Is(err, flag.ErrHelp) {
		_, _ = io.WriteString(c.Stdout, subcommandUsage(name))
		return 0
	}
	c.writeError(err.Error())
	_, _ = io.WriteString(c.Stderr, subcommandUsage(name))
	return 2
}
