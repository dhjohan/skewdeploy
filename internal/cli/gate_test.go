package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/source"
)

type fakeGateEvaluator struct {
	report  domain.GateReport
	err     error
	gotRepo string
}

func (f *fakeGateEvaluator) Evaluate(_ context.Context, repoDir string) (domain.GateReport, error) {
	f.gotRepo = repoDir
	return f.report, f.err
}

func testDeps(evaluator GateEvaluator) GateDeps {
	return GateDeps{
		NewEvaluator: func() GateEvaluator { return evaluator },
	}
}

func TestRunGateEmitsVersionedJSONWithoutVerdict(t *testing.T) {
	t.Parallel()

	evaluator := &fakeGateEvaluator{report: domain.NewRunRequiredReport([]string{"db/migrations/001_init.sql"}, false)}
	var stdout, stderr bytes.Buffer
	code := RunGate(context.Background(), []string{flagRepo, "example-repo"}, testDeps(evaluator), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr=%s", code, stderr.String())
	}
	if evaluator.gotRepo != "example-repo" {
		t.Fatalf("repo = %q, want example-repo", evaluator.gotRepo)
	}

	var report domain.GateReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode stdout: %v\n%s", err, stdout.String())
	}
	if report.Status != domain.GateStatusRunRequired || report.SchemaVersion != domain.GateSchemaVersion {
		t.Fatalf("report = %+v", report)
	}
	if strings.Contains(stdout.String(), `"PASS"`) || strings.Contains(stdout.String(), `"verdict"`) {
		t.Fatalf("stdout contains forbidden verdict surface: %s", stdout.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}
}

func TestRunGateExitCodesAndValidation(t *testing.T) {
	t.Parallel()

	skipped := &fakeGateEvaluator{report: domain.NewSkippedReport()}
	var stdout, stderr bytes.Buffer
	if code := RunGate(context.Background(), nil, testDeps(skipped), &stdout, &stderr); code != 0 {
		t.Fatalf("skipped exit = %d, want 0", code)
	}

	infraErr := errors.New("git status failed")
	failing := &fakeGateEvaluator{report: domain.NewErrorReport(domain.ErrorKindCommandFailed, "git status failed"), err: infraErr}
	stdout.Reset()
	stderr.Reset()
	if code := RunGate(context.Background(), nil, testDeps(failing), &stdout, &stderr); code != 2 {
		t.Fatalf("infra exit = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "git status failed") {
		t.Fatalf("stderr missing diagnostic: %q", stderr.String())
	}

	canceled := &fakeGateEvaluator{report: domain.NewCancelledReport(), err: context.Canceled}
	stdout.Reset()
	stderr.Reset()
	if code := RunGate(context.Background(), nil, testDeps(canceled), &stdout, &stderr); code != 130 {
		t.Fatalf("cancelled exit = %d, want 130", code)
	}

	stdout.Reset()
	stderr.Reset()
	if code := RunGate(context.Background(), []string{"--format", "yaml"}, testDeps(skipped), &stdout, &stderr); code != 2 {
		t.Fatalf("bad format exit = %d, want 2", code)
	}
	if code := RunGate(context.Background(), []string{"extra"}, testDeps(skipped), &stdout, &stderr); code != 2 {
		t.Fatalf("extra arg exit = %d, want 2", code)
	}
}

func TestRunGateRedactsSourceFailureOutput(t *testing.T) {
	t.Parallel()

	marker := "cli-gate-test-credential"
	sourceErr := &source.Error{
		Kind:   domain.ErrorKindCommandFailed,
		Op:     "git status",
		Detail: "git failed: password=" + marker,
	}
	evaluator := &fakeGateEvaluator{
		report: domain.NewErrorReport(sourceErr.Kind, sourceErr.Error()),
		err:    sourceErr,
	}
	var stdout, stderr bytes.Buffer
	if code := RunGate(context.Background(), nil, testDeps(evaluator), &stdout, &stderr); code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	for name, output := range map[string]string{"stdout": stdout.String(), "stderr": stderr.String()} {
		if strings.Contains(output, marker) {
			t.Fatalf("%s leaked credential-shaped text: %q", name, output)
		}
		if !strings.Contains(output, "[REDACTED]") {
			t.Fatalf("%s = %q, want redaction placeholder", name, output)
		}
	}
}

func TestMainHelpAndUnknownCommand(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	if code := Main(context.Background(), []string{"help"}, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "skewdeploy gate") {
		t.Fatalf("help code=%d stdout=%q", code, stdout.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := Main(context.Background(), []string{"bogus"}, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "unknown command") {
		t.Fatalf("unknown code=%d stderr=%q", code, stderr.String())
	}
}
