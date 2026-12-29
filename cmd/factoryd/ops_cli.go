package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/internal/ops"
)

const (
	defaultOpsURL     = "http://127.0.0.1:8080"
	defaultOpsAuthEnv = "FACTORYD_OPS_TOKEN"
)

type opsCLIOptions struct {
	opsURL, cfgPath, envFile, authCred, actor, reason string
	timeout                                           time.Duration
	jsonOut                                           bool
}

type opsTaskItem struct {
	TaskID      string `json:"task_id"`
	Repo        string `json:"repo"`
	IssueNumber int64  `json:"issue_number"`
	Status      string `json:"status"`
	Lane        string `json:"lane"`
	PRNumber    int64  `json:"pr_number,omitempty"`
}

func (c CLI) execOpsCommand(ctx context.Context, cmd string, shared commonFlags, args []string) int {
	defTO := 15 * time.Second
	if cmd == "drain" {
		defTO = 35 * time.Second
	}
	o := opsCLIOptions{cfgPath: shared.configPath, envFile: shared.envFile, actor: "factoryd-cli", timeout: defTO, jsonOut: shared.jsonOut}
	fs := flag.NewFlagSet("factoryd "+cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.opsURL, "ops-url", "", "")
	fs.StringVar(&o.cfgPath, "config", o.cfgPath, "")
	fs.StringVar(&o.envFile, "env-file", o.envFile, "")
	fs.StringVar(&o.authCred, "token", "", "")
	fs.StringVar(&o.actor, "actor", o.actor, "")
	fs.StringVar(&o.reason, "reason", "", "")
	fs.DurationVar(&o.timeout, "timeout", o.timeout, "")
	fs.BoolVar(&o.jsonOut, "json", o.jsonOut, "")
	if err := fs.Parse(args); err != nil {
		return c.handleFlagError(cmd, err)
	}
	if fs.NArg() > 0 {
		c.writeSubcommandError(cmd, "unexpected arguments: "+strings.Join(fs.Args(), " "), o.jsonOut)
		return 2
	}
	baseURL, bearer, err := c.resolveOpsTarget(o)
	if err != nil {
		c.writeSubcommandError(cmd, err.Error(), o.jsonOut)
		return 1
	}
	client := &http.Client{Timeout: max(o.timeout, time.Second), CheckRedirect: func(*http.Request, []*http.Request) error {
		return errors.New("ops client: HTTP redirects are forbidden")
	}}
	switch cmd {
	case "status":
		return c.runOpsStatus(ctx, client, "status", baseURL, bearer, o.jsonOut, false)
	case "tasks":
		return c.runOpsTasks(ctx, client, baseURL, bearer, o.jsonOut)
	default:
		var out map[string]any
		if rc := c.doOpsJSON(ctx, client, cmd, http.MethodPost, baseURL+"/api/ops/"+cmd, bearer, map[string]string{"actor": o.actor, "reason": o.reason}, &out, o.jsonOut); rc != 0 {
			return rc
		}
		if o.jsonOut {
			_ = writeIndentedJSON(c.Stdout, out)
		} else {
			_, _ = fmt.Fprintf(c.Stdout, "%s succeeded: state=%v trace_id=%v\n", cmd, out["state"], out["trace_id"])
		}
		return 0
	}
}

func (c CLI) resolveOpsTarget(o opsCLIOptions) (string, string, error) {
	getenv, err := BuildEnvLookup(o.envFile, c.Getenv)
	if err != nil {
		return "", "", err
	}
	cfgURL, envKey := "", defaultOpsAuthEnv
	if strings.TrimSpace(o.cfgPath) != "" {
		cfg, cfgErr := loadDaemonConfigFile(o.cfgPath)
		if cfgErr != nil {
			return "", "", cfgErr
		}
		cfgURL, envKey = dialableOpsURL(cfg.Ops.ListenAddr), firstNonEmpty(cfg.Ops.BearerTokenEnv, envKey)
	}
	baseURL := firstNonEmpty(o.opsURL, getenv("FACTORYD_OPS_URL"), cfgURL, defaultOpsURL)
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", "", fmt.Errorf("invalid ops URL %q", baseURL)
	}
	return strings.TrimRight(u.String(), "/"), firstNonEmpty(o.authCred, getenv(envKey)), nil
}

func dialableOpsURL(listenAddr string) string {
	raw := strings.TrimSpace(listenAddr)
	if raw == "" {
		return ""
	}
	if host, port, err := net.SplitHostPort(raw); err == nil {
		switch strings.Trim(strings.TrimSpace(host), "[]") {
		case "", "0.0.0.0":
			raw = net.JoinHostPort("127.0.0.1", port)
		case "::":
			raw = net.JoinHostPort("::1", port)
		}
	}
	return ensureHTTPURL(raw, "127.0.0.1:8080")
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func doOpsHTTP(ctx context.Context, client *http.Client, method, targetURL, bearer string, body any) (int, []byte, error) {
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL, rdr)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, raw, err
}

func (c CLI) doOpsJSON(ctx context.Context, client *http.Client, cmd, method, u, bearer string, reqBody, dst any, jsonOut bool) int {
	code, raw, err := doOpsHTTP(ctx, client, method, u, bearer, reqBody)
	if err != nil || code != http.StatusOK {
		return c.writeOpsErr(cmd, code, raw, err, jsonOut)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		c.writeSubcommandError(cmd, err.Error(), jsonOut)
		return 1
	}
	return 0
}

func (c CLI) runOpsStatus(ctx context.Context, client *http.Client, cmd, baseURL, bearer string, jsonOut, tasksWrap bool) int {
	var st ops.StatusResponse
	if rc := c.doOpsJSON(ctx, client, cmd, http.MethodGet, baseURL+"/api/ops/status", bearer, nil, &st, jsonOut); rc != 0 {
		return rc
	}
	if jsonOut {
		var payload any = st
		if tasksWrap {
			payload = map[string]any{"state": st.State, "factory": st.Factory, "tasks": []opsTaskItem{}}
		}
		_ = writeIndentedJSON(c.Stdout, payload)
		return 0
	}
	_, _ = fmt.Fprintf(c.Stdout, "State: %s (trace_id=%s)\n", st.State, st.TraceID)
	if st.Factory != nil {
		_, _ = fmt.Fprintf(c.Stdout, "Tasks: active=%d queued=%d blocked=%d merged_prs=%d\n", st.Factory.ActiveRuns, st.Factory.QueuedTasks, st.Factory.BlockedTasks, st.Factory.MergedPRs)
	}
	if !tasksWrap && st.Budget != nil {
		_, _ = fmt.Fprintf(c.Stdout, "Budget: active_reservations=%d daily_spend_usd=%.4f\n", st.Budget.ActiveReservations, st.Budget.DailyTotalSpendUSD)
	}
	return 0
}

func (c CLI) runOpsTasks(ctx context.Context, client *http.Client, baseURL, bearer string, jsonOut bool) int {
	code, raw, err := doOpsHTTP(ctx, client, http.MethodGet, baseURL+"/api/ops/tasks", bearer, nil)
	if err == nil && code == http.StatusNotFound {
		return c.runOpsStatus(ctx, client, "tasks", baseURL, bearer, jsonOut, true)
	}
	if err != nil || code != http.StatusOK {
		return c.writeOpsErr("tasks", code, raw, err, jsonOut)
	}
	var resp struct {
		Tasks []opsTaskItem `json:"tasks"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		c.writeSubcommandError("tasks", err.Error(), jsonOut)
		return 1
	}
	if jsonOut {
		_ = writeIndentedJSON(c.Stdout, resp)
		return 0
	}
	_, _ = io.WriteString(c.Stdout, "TASK_ID\tREPO\tISSUE\tSTATUS\tLANE\tPR\n")
	for _, t := range resp.Tasks {
		_, _ = fmt.Fprintf(c.Stdout, "%s\t%s\t#%d\t%s\t%s\t%d\n", t.TaskID, t.Repo, t.IssueNumber, t.Status, t.Lane, t.PRNumber)
	}
	return 0
}

func (c CLI) writeOpsErr(cmd string, statusCode int, body []byte, err error, jsonOut bool) int {
	if err != nil {
		c.writeSubcommandError(cmd, err.Error(), jsonOut)
		return 1
	}
	var parsed struct {
		Error string `json:"error"`
	}
	msg := strings.TrimSpace(string(body))
	if json.Unmarshal(body, &parsed) == nil && strings.TrimSpace(parsed.Error) != "" {
		msg = parsed.Error
	}
	if statusCode == http.StatusUnauthorized {
		msg = fmt.Sprintf("HTTP 401 %s (set %s or pass --token)", msg, defaultOpsAuthEnv)
	} else {
		msg = fmt.Sprintf("HTTP %d: %s", statusCode, msg)
	}
	c.writeSubcommandError(cmd, msg, jsonOut)
	return 1
}
