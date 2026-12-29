package gate

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/EdenExperiments/agentic-software-factory/pkg/core/workflow"
)

// Pipeline orchestrates the ordered, short-circuiting Tier-0 and Tier-0.5 gate
// across Steps 1-8 plus pre-push pkg/secretclassifier scanning.
type Pipeline struct {
	runner GateCommandRunner
}

// NewPipeline constructs a Pipeline backed by runner (typically *DockerGateRunner).
func NewPipeline(runner GateCommandRunner) *Pipeline {
	return &Pipeline{runner: runner}
}

// Run executes Steps 1->8 and the pre-push secret scan in strict short-circuit order.
func (p *Pipeline) Run(ctx context.Context, req GateRequest) (GateReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	nowFn := req.Clock
	if nowFn == nil {
		nowFn = time.Now
	}
	start := nowFn()
	report := GateReport{}

	diff, err := InspectDiff(ctx, req.RepoDir, req.BaseSHA, req.HeadSHA)
	if err != nil {
		if wfErr, ok := terminalPolicyWorkflowError(err); ok {
			out := failReportWithStep(&report, StepOutcome{
				Step:    1,
				Name:    "diff_policy",
				Status:  StepFailed,
				Verdict: VerdictTerminalPolicy,
				Code:    wfErr.Code,
				Message: wfErr.Message,
			}, nowFn().Sub(start))
			out.Redact(req.SecretLiterals)
			return out, nil
		}
		return report, err
	}
	report.Diff = diff

	if done, out := p.runPolicySteps(ctx, req, diff, &report, nowFn); done {
		out.Duration = nowFn().Sub(start)
		out.Redact(req.SecretLiterals)
		return out, nil
	}

	pack, err := DetectLanguagePack(ctx, req, diff)
	if err != nil {
		return report, err
	}
	report.Diff.LanguagePack = pack

	if done, out, runErr := p.runExecutionSteps(ctx, req, report.Diff, pack, &report, nowFn); runErr != nil {
		return report, runErr
	} else if done {
		out.Duration = nowFn().Sub(start)
		out.Redact(req.SecretLiterals)
		return out, nil
	}

	if done, out := runPrePushSecretScan(req, report.Diff, &report, nowFn); done {
		out.Duration = nowFn().Sub(start)
		out.Redact(req.SecretLiterals)
		return out, nil
	}

	report.Passed = true
	report.Verdict = VerdictPassed
	report.Duration = nowFn().Sub(start)
	report.Redact(req.SecretLiterals)
	return report, nil
}

func (p *Pipeline) runPolicySteps(
	ctx context.Context,
	req GateRequest,
	diff DiffSummary,
	report *GateReport,
	nowFn func() time.Time,
) (bool, GateReport) {
	t1 := nowFn()
	ownRes, s1 := EvaluateStep1DiffPolicy(req, diff, t1)
	s1.Duration = nowFn().Sub(t1)
	report.OwningPaths = ownRes
	if ownRes.EscalateArchitectureLens {
		report.EscalateArchitectureLens = true
	}
	if ownRes.PRBodyCallout != "" {
		report.OutOfScopeCallouts = append(report.OutOfScopeCallouts, ownRes.PRBodyCallout)
	}
	if s1.Status == StepFailed {
		return true, failReportWithStep(report, s1, 0)
	}
	report.Steps = append(report.Steps, s1)

	t2 := nowFn()
	s2 := EvaluateStep2ProtectedAndManifests(ctx, req, diff)
	s2.Duration = nowFn().Sub(t2)
	if s2.Status == StepFailed {
		return true, failReportWithStep(report, s2, 0)
	}
	report.Steps = append(report.Steps, s2)

	t3 := nowFn()
	s3 := EvaluateStep3DependabotGuard(req, diff)
	s3.Duration = nowFn().Sub(t3)
	if s3.Status == StepFailed {
		return true, failReportWithStep(report, s3, 0)
	}
	report.Steps = append(report.Steps, s3)

	return false, *report
}

func (p *Pipeline) runExecutionSteps(
	ctx context.Context,
	req GateRequest,
	diff DiffSummary,
	pack string,
	report *GateReport,
	nowFn func() time.Time,
) (bool, GateReport, error) {
	var runner GateCommandRunner
	if p != nil {
		runner = p.runner
	}

	steps := []func() (bool, error){
		func() (bool, error) { return runStep4(ctx, runner, req, diff, pack, report, nowFn) },
		func() (bool, error) { return runStep5(ctx, runner, req, diff, pack, report, nowFn) },
		func() (bool, error) { return runStep6(ctx, runner, req, diff, pack, report, nowFn) },
		func() (bool, error) { return runStep7(ctx, runner, req, diff, pack, report, nowFn) },
		func() (bool, error) { return runStep8(ctx, req, diff, report, nowFn) },
	}
	for _, fn := range steps {
		done, err := fn()
		if err != nil || done {
			return done, *report, err
		}
	}
	return false, *report, nil
}

func runStep4(
	ctx context.Context,
	runner GateCommandRunner,
	req GateRequest,
	diff DiffSummary,
	pack string,
	report *GateReport,
	nowFn func() time.Time,
) (bool, error) {
	t := nowFn()
	supps, s, err := EvaluateStep4StaticAndLint(ctx, runner, req, diff, pack)
	report.Suppressions = supps
	return recordStepResult(4, "static_lint", s, err, report, nowFn().Sub(t))
}

func runStep5(
	ctx context.Context,
	runner GateCommandRunner,
	req GateRequest,
	diff DiffSummary,
	pack string,
	report *GateReport,
	nowFn func() time.Time,
) (bool, error) {
	t := nowFn()
	r2g, s, err := EvaluateStep5VerifyAndRedToGreen(ctx, runner, req, diff, pack)
	report.RedToGreen = r2g
	return recordStepResult(5, "verify_tests", s, err, report, nowFn().Sub(t))
}

func runStep6(
	ctx context.Context,
	runner GateCommandRunner,
	req GateRequest,
	diff DiffSummary,
	pack string,
	report *GateReport,
	nowFn func() time.Time,
) (bool, error) {
	t := nowFn()
	sarif, s, err := EvaluateStep6SASTAndDeadCode(ctx, runner, req, diff, pack)
	report.SAST = sarif
	return recordStepResult(6, "sast_deadcode", s, err, report, nowFn().Sub(t))
}

func runStep7(
	ctx context.Context,
	runner GateCommandRunner,
	req GateRequest,
	diff DiffSummary,
	pack string,
	report *GateReport,
	nowFn func() time.Time,
) (bool, error) {
	t := nowFn()
	mut, s, err := EvaluateStep7Mutation(ctx, runner, req, diff, pack)
	report.Mutation = mut
	return recordStepResult(7, "mutation", s, err, report, nowFn().Sub(t))
}

func runStep8(
	ctx context.Context,
	req GateRequest,
	diff DiffSummary,
	report *GateReport,
	nowFn func() time.Time,
) (bool, error) {
	t := nowFn()
	ti, s, err := EvaluateStep8TestIntegrity(ctx, req, diff)
	report.TestIntegrity = ti
	if ti.EscalateTestIntegrityLens {
		report.EscalateTestIntegrityLens = true
	}
	if len(ti.TestChangeCallouts) > 0 {
		report.TestChangeCallouts = append(report.TestChangeCallouts, ti.TestChangeCallouts...)
	}
	return recordStepResult(8, "test_integrity", s, err, report, nowFn().Sub(t))
}

func recordStepResult(
	stepNum int,
	stepName string,
	outcome StepOutcome,
	err error,
	report *GateReport,
	elapsed time.Duration,
) (bool, error) {
	if err != nil {
		if wfErr, ok := terminalPolicyWorkflowError(err); ok {
			outcome = *failStep(stepNum, stepName, VerdictTerminalPolicy, wfErr.Code, wfErr.Message)
			outcome.Duration = elapsed
			failReportWithStep(report, outcome, 0)
			return true, nil
		}
		return false, err
	}
	outcome.Duration = elapsed
	if outcome.Status == StepFailed {
		failReportWithStep(report, outcome, 0)
		return true, nil
	}
	report.Steps = append(report.Steps, outcome)
	return false, nil
}

func runPrePushSecretScan(
	req GateRequest,
	diff DiffSummary,
	report *GateReport,
	nowFn func() time.Time,
) (bool, GateReport) {
	t := nowFn()
	findings := ScanSecrets(diff, req.SecretLiterals)
	report.SecretFindings = findings
	if len(findings) > 0 {
		first := findings[0]
		s := *failStep(9, "secret_scan", VerdictTerminalPolicy, "gate_secret_leak_detected",
			fmt.Sprintf("potential secret detected (%s at %s line %d); %d total finding(s)",
				first.Rule, first.Location, first.Line, len(findings)))
		s.Duration = nowFn().Sub(t)
		return true, failReportWithStep(report, s, 0)
	}
	report.Steps = append(report.Steps, StepOutcome{
		Step:     9,
		Name:     "secret_scan",
		Status:   StepPassed,
		Duration: nowFn().Sub(t),
	})
	return false, *report
}

func failReportWithStep(report *GateReport, outcome StepOutcome, totalDur time.Duration) GateReport {
	report.Passed = false
	report.Verdict = outcome.Verdict
	if report.Verdict == "" {
		report.Verdict = VerdictTerminalPolicy
	}
	report.ErrorClass = report.Verdict.ErrorClass()
	report.FailedStep = outcome.Step
	report.FailureCode = outcome.Code
	report.FailureMessage = outcome.Message
	report.Steps = append(report.Steps, outcome)
	if totalDur > 0 {
		report.Duration = totalDur
	}
	return *report
}

func terminalPolicyWorkflowError(err error) (*workflow.WorkflowError, bool) {
	var wfErr *workflow.WorkflowError
	if errors.As(err, &wfErr) && wfErr.Class == workflow.ErrorClassTerminalPolicy {
		return wfErr, true
	}
	return nil, false
}
