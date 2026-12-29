package durable

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

type durableCanary struct{ name, secret, frag, rule string }

func buildDurableCanaries(c *secretclassifier.Classifier) (string, []durableCanary) {
	ghPat := "ghp_" + strings.Repeat("D3f7", 9)
	anthropic := "sk-ant-api03-" + strings.Repeat("R4t8", 12)
	dsnPass := "RivC4n" + strings.Repeat("M9p2", 4)
	ephem := "river_ephem_" + strings.Repeat("K6q1", 8)
	c.RegisterLiteral("river_canary_cred", ephem)
	return "postgres://factory_role:" + dsnPass + "@db.internal:5432/factory", []durableCanary{
		{"github_pat", ghPat, "D3f7D3f7", "github_pat"},
		{"anthropic", anthropic, "R4t8R4t8", "anthropic_api_key"},
		{"dsn_password", dsnPass, "M9p2M9p2", "postgres_dsn_password"},
		{"ephemeral", ephem, "K6q1K6q1", "registered_literal"},
	}
}

func assertNoDurableLeak(t *testing.T, label, out string, canaries []durableCanary) {
	t.Helper()
	for _, c := range canaries {
		if strings.Contains(out, c.secret) || strings.Contains(out, c.frag) {
			t.Fatalf("%s leaked %s canary bytes", label, c.name)
		}
	}
}

func TestRiverErrorMiddlewareAndStepFailure_CanaryRedaction(t *testing.T) {
	t.Parallel()

	cls := secretclassifier.New()
	dsnFull, canaries := buildDurableCanaries(cls)
	mw := NewRedactingWorkerMiddleware(cls)
	const benignSHA = "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678"

	// Plain error carrying all canaries + benign SHA.
	plainErr := mw.Work(context.Background(), nil, func(context.Context) error {
		return fmt.Errorf("connect %s pat=%s key=%s tok=%s sha=%s", dsnFull, canaries[0].secret, canaries[1].secret, canaries[3].secret, benignSHA)
	})
	assertNoDurableLeak(t, "plain river error", plainErr.Error(), canaries)
	for _, c := range canaries {
		if !strings.Contains(plainErr.Error(), "[REDACTED:"+c.rule+"]") {
			t.Fatalf("missing [REDACTED:%s] in %q", c.rule, plainErr.Error())
		}
	}
	if !strings.Contains(plainErr.Error(), benignSHA) {
		t.Fatalf("benign SHA dropped from %q", plainErr.Error())
	}

	// Wrapped WorkflowError preserves transient_infra classification while scrubbing secrets.
	wfRaw := workflow.NewWorkflowError(workflow.ErrorClassTransientInfra, "pg_dial", "dial "+dsnFull, errors.New("pat="+canaries[0].secret))
	wfErr := mw.Work(context.Background(), nil, func(context.Context) error { return fmt.Errorf("outer %s: %w", canaries[1].secret, wfRaw) })
	assertNoDurableLeak(t, "wrapped WorkflowError", wfErr.Error(), canaries)
	if !workflow.ShouldRetryWithoutConsumingTier0(wfErr) {
		t.Fatalf("expected transient_infra preserved, got %v", workflow.ClassifyError(wfErr))
	}

	// river.JobCancel preserves *rivertype.JobCancelError while redacting inner secrets.
	cancelErr := mw.Work(context.Background(), nil, func(context.Context) error {
		return river.JobCancel(errors.New("halt " + canaries[0].secret + " " + canaries[3].secret))
	})
	var jce *rivertype.JobCancelError
	if !errors.As(cancelErr, &jce) {
		t.Fatalf("expected *rivertype.JobCancelError, got %T", cancelErr)
	}
	assertNoDurableLeak(t, "JobCancel error", cancelErr.Error(), canaries)

	// river.JobSnooze passes through untouched.
	var jse *rivertype.JobSnoozeError
	if got := mw.Work(context.Background(), nil, func(context.Context) error { return river.JobSnooze(3 * time.Second) }); !errors.As(got, &jse) || jse.Duration != 3*time.Second {
		t.Fatalf("expected JobSnooze(3s), got %v", got)
	}

	// StepStore.FailStep payload redaction.
	payloadBytes, err := encodeRedactedStepFailure(fmt.Sprintf("step fail dsn=%s pat=%s key=%s ephem=%s", dsnFull, canaries[0].secret, canaries[1].secret, canaries[3].secret), cls)
	if err != nil {
		t.Fatalf("encodeRedactedStepFailure: %v", err)
	}
	var decoded stepFailurePayload
	if err := json.Unmarshal(payloadBytes, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	assertNoDurableLeak(t, "run_steps JSON", string(payloadBytes), canaries)
	for _, c := range canaries {
		if !strings.Contains(decoded.Error, "[REDACTED:"+c.rule+"]") {
			t.Fatalf("missing [REDACTED:%s] in %q", c.rule, decoded.Error)
		}
	}
}
