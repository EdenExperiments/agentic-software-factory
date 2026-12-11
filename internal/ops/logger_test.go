package ops_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/EdenExperiments/agentic-software-factory/internal/ops"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

func TestTraceIDContextHelpers(t *testing.T) {
	t.Parallel()

	if got := ops.TraceIDFromContext(nil); got != "" { //nolint:staticcheck // intentional nil-context coverage
		t.Fatalf("TraceIDFromContext(nil) = %q, want empty", got)
	}
	if got := ops.TraceIDFromContext(context.Background()); got != "" {
		t.Fatalf("TraceIDFromContext(bg) = %q, want empty", got)
	}

	ctx := ops.WithTraceID(context.Background(), "  trace-123  ")
	if got := ops.TraceIDFromContext(ctx); got != "trace-123" {
		t.Fatalf("TraceIDFromContext = %q, want trace-123", got)
	}

	blankCtx := ops.WithTraceID(context.Background(), "   ")
	if got := ops.TraceIDFromContext(blankCtx); got != "" {
		t.Fatalf("TraceIDFromContext(blank) = %q, want empty", got)
	}

	ctx2, ensured := ops.EnsureTraceID(ctx)
	if ensured != "trace-123" || ops.TraceIDFromContext(ctx2) != "trace-123" {
		t.Fatalf("EnsureTraceID altered existing trace_id: %q", ensured)
	}

	ctx3, generated := ops.EnsureTraceID(context.Background())
	if generated == "" || !strings.HasPrefix(generated, "tr-") || ops.TraceIDFromContext(ctx3) != generated {
		t.Fatalf("EnsureTraceID failed to generate trace_id: %q", generated)
	}
}

func TestRedactingSlogLogger(t *testing.T) {
	t.Parallel()

	if _, err := ops.NewRedactingSlogHandler(nil, nil, nil); err == nil {
		t.Fatal("expected error for nil writer")
	}
	if _, _, err := ops.NewLogger(nil, nil, nil); err == nil {
		t.Fatal("expected error for nil writer in NewLogger")
	}

	var buf bytes.Buffer
	classifier := secretclassifier.New()
	ephemeralCred := "ephemeral_sample_literal_" + strings.Repeat("x", 12)
	classifier.RegisterLiteral("ephemeral_auth", ephemeralCred)

	logger, handler, err := ops.NewLogger(&buf, classifier, &slog.HandlerOptions{Level: slog.LevelInfo})
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}
	t.Cleanup(func() { _ = handler.Close() })

	ctx := ops.WithTraceID(context.Background(), "trace-ops-42")
	verifyLogRedaction(t, logger, &buf, ctx, ephemeralCred)
	verifyChildLoggerAttrs(t, logger, &buf, ctx)
}

func verifyLogRedaction(t *testing.T, logger *slog.Logger, buf *bytes.Buffer, ctx context.Context, ephemeralCred string) {
	t.Helper()
	fakeGitHubCred := "ghp_" + strings.Repeat("aB3d", 10)
	fakeBearer := "Bearer " + strings.Repeat("Z9y8X7w6", 4)

	logger.InfoContext(ctx, "dispatched event",
		"gh_cred", fakeGitHubCred,
		"auth", fakeBearer,
		"ephemeral", ephemeralCred,
		"extra", "ok",
	)

	var entry map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &entry); err != nil {
		t.Fatalf("unmarshal redacted slog JSON (%q): %v", buf.String(), err)
	}
	if entry["trace_id"] != "trace-ops-42" || entry["msg"] != "dispatched event" {
		t.Fatalf("unexpected log entry: %+v", entry)
	}
	rawOutput := buf.String()
	for _, secretVal := range []string{fakeGitHubCred, "Z9y8X7w6", ephemeralCred} {
		if strings.Contains(rawOutput, secretVal) {
			t.Fatalf("raw secret leaked in log output: %s", rawOutput)
		}
	}
	if !strings.Contains(rawOutput, "[REDACTED:") {
		t.Fatalf("expected [REDACTED:...] marker in output: %s", rawOutput)
	}
}

func verifyChildLoggerAttrs(t *testing.T, logger *slog.Logger, buf *bytes.Buffer, ctx context.Context) {
	t.Helper()
	buf.Reset()
	child := logger.With("component", "ops").WithGroup("req")
	child.InfoContext(ctx, "child log", slog.String("trace_id", "explicit-trace"))
	if count := strings.Count(buf.String(), `"trace_id"`); count != 1 {
		t.Fatalf("expected 1 trace_id field, got %d in %s", count, buf.String())
	}

	buf.Reset()
	withTrace := logger.With("trace_id", "pinned-trace")
	withTrace.InfoContext(ctx, "pinned log")
	if count := strings.Count(buf.String(), `"trace_id"`); count != 1 {
		t.Fatalf("expected 1 trace_id field with WithAttrs, got %d in %s", count, buf.String())
	}
	if !strings.Contains(buf.String(), `"pinned-trace"`) {
		t.Fatalf("expected pinned-trace in %s", buf.String())
	}
}

func TestRedactingSlogLoggerConcurrent(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	logger, handler, err := ops.NewLogger(&buf, nil, &slog.HandlerOptions{Level: slog.LevelInfo})
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}
	defer func() { _ = handler.Close() }()

	const workers = 16
	const linesPerWorker = 20
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx := ops.WithTraceID(context.Background(), uniqueID("tr"))
			for i := range linesPerWorker {
				logger.InfoContext(ctx, "concurrent log",
					"worker", id,
					"iter", i,
					"cred", "ghp_"+strings.Repeat("Q7r8", 10),
				)
			}
		}(w)
	}
	wg.Wait()
	if err := handler.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != workers*linesPerWorker {
		t.Fatalf("logged %d lines, want %d", len(lines), workers*linesPerWorker)
	}
	for i, line := range lines {
		if strings.Contains(line, "Q7r8") {
			t.Fatalf("line %d leaked raw secret: %s", i, line)
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("line %d invalid JSON (%v): %s", i, err, line)
		}
		if obj["trace_id"] == "" {
			t.Fatalf("line %d missing trace_id: %s", i, line)
		}
	}
}
