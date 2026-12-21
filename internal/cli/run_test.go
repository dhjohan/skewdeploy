package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/oci"
	"github.com/dhjohan/skewdeploy/internal/run"
)

// runsDirName is the durable run-state directory below a state root. It is
// named here only so this test can apply the same cleanup guard the runstore
// and run test helpers apply.
const runsDirName = "runs"

// guardRunStateCleanup removes the durable run tree explicitly, before
// t.TempDir's own RemoveAll walks it. On Windows a directory whose entries
// were just unlinked can still read as non-empty while the OS unwinds the
// asynchronous unlink, so leaving the removal to TempDir makes these tests
// intermittently fail for reasons unrelated to the CLI. Cleanup runs LIFO, so
// this fires first. No sleeps are used.
func guardRunStateCleanup(t *testing.T, root string) {
	t.Helper()
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(root, runsDirName)) })
}

// testBackground is the ambient context for the run command tests.
var testBackground = context.Background()

// Shared literals for the run command tests. The subcommand names come from
// the production constants in run.go.
const (
	flagStateRoot = "--state-root"
	flagOutcome   = "--outcome"
	testRunID     = "run-0001-abcd"
	testRunID2    = "run-0002-efgh"
)

// outcomeCompleted is the --outcome value the close tests drive.
const outcomeCompleted = "COMPLETED"

// runTestDeps opens real managers on test state roots with a fixed clock, so
// the CLI is exercised against the same durable behavior production uses.
func runTestDeps(t *testing.T) RunDeps {
	t.Helper()
	return runTestDepsAt(t, func() time.Time { return time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC) })
}

// runTestDepsAt is runTestDeps with an injectable clock, so a test can lapse a
// lease by advancing now instead of sleeping.
func runTestDepsAt(t *testing.T, now func() time.Time) RunDeps {
	t.Helper()
	return RunDeps{
		NewManager: func(stateRoot string, verify func(context.Context, domain.LedgerResource) error) (*run.Manager, error) {
			return run.OpenManager(stateRoot, run.Options{
				Now:           now,
				HolderID:      "holder-1",
				LeaseTTL:      time.Hour,
				CloseVerifier: verify,
			})
		},
	}
}

// startRunViaManager creates and starts the shared test run through a
// manager from deps, so a CLI test has a RUNNING run with a live lease to
// close or reconcile. The manager is a separate short-lived handle on the
// same durable state root.
func startRunViaManager(t *testing.T, deps RunDeps, root string) {
	t.Helper()
	m, err := deps.NewManager(root, nil)
	if err != nil {
		t.Fatalf("NewManager = %v, want nil", err)
	}
	if _, err := m.Create(testBackground, testRunID); err != nil {
		t.Fatalf("Create = %v, want nil", err)
	}
	if _, err := m.Start(testBackground, testRunID); err != nil {
		t.Fatalf("Start = %v, want nil", err)
	}
	if err := m.CloseStore(testBackground); err != nil {
		t.Fatalf("CloseStore = %v, want nil", err)
	}
}

func TestRunCreateAndInspect(t *testing.T) {
	root := t.TempDir()
	guardRunStateCleanup(t, root)
	deps := runTestDeps(t)

	var out, errOut bytes.Buffer
	code := RunRun(testBackground, subCreate, []string{flagStateRoot, root, testRunID}, deps, &out, &errOut)
	if code != 0 {
		t.Fatalf("run create exit = %d, want 0 (stderr=%s)", code, errOut.String())
	}
	var created domain.RunReport
	if err := json.Unmarshal(out.Bytes(), &created); err != nil {
		t.Fatalf("run create output is not valid JSON: %v\n%s", err, out.String())
	}
	if created.RunID != "run-0001-abcd" || created.Status != domain.RunStatusCreated {
		t.Fatalf("created = %+v, want CREATED run-0001-abcd", created)
	}

	out.Reset()
	errOut.Reset()
	code = RunRun(testBackground, subInspect, []string{flagStateRoot, root, testRunID}, deps, &out, &errOut)
	if code != 0 {
		t.Fatalf("run inspect exit = %d, want 0 (stderr=%s)", code, errOut.String())
	}
	var inspection run.Inspection
	if err := json.Unmarshal(out.Bytes(), &inspection); err != nil {
		t.Fatalf("run inspect output is not valid JSON: %v\n%s", err, out.String())
	}
	if inspection.Report.Status != domain.RunStatusCreated {
		t.Fatalf("status = %s, want CREATED", inspection.Report.Status)
	}
	if inspection.LeaseState != run.LeaseStateNone {
		t.Fatalf("leaseState = %s, want NONE for an unleased run", inspection.LeaseState)
	}
	if len(inspection.Events) != 1 || inspection.Events[0].Type != domain.RunEventCreated {
		t.Fatalf("events = %+v, want the single creation event", inspection.Events)
	}
	// The report is path-free: durable state locations never reach stdout.
	if strings.Contains(out.String(), root) {
		t.Fatalf("output leaks the state root path: %s", out.String())
	}
}

func TestRunCreateDuplicateFails(t *testing.T) {
	root := t.TempDir()
	guardRunStateCleanup(t, root)
	deps := runTestDeps(t)

	var out, errOut bytes.Buffer
	if code := RunRun(testBackground, subCreate, []string{flagStateRoot, root, testRunID}, deps, &out, &errOut); code != 0 {
		t.Fatalf("first create exit = %d, want 0 (stderr=%s)", code, errOut.String())
	}
	code := RunRun(testBackground, subCreate, []string{flagStateRoot, root, testRunID}, deps, &out, &errOut)
	if code == 0 {
		t.Fatal("duplicate create exit = 0, want a classified failure")
	}
	if !strings.Contains(errOut.String(), "run already exists") {
		t.Fatalf("stderr = %q, want the duplicate-create explanation", errOut.String())
	}
}

func TestRunInspectUnknownRunFails(t *testing.T) {
	var out, errOut bytes.Buffer
	code := RunRun(testBackground, subInspect, []string{flagStateRoot, t.TempDir(), "run-9999-zzzz"}, runTestDeps(t), &out, &errOut)
	if code == 0 {
		t.Fatal("inspect of an unknown run exit = 0, want a classified failure")
	}
	if !strings.Contains(errOut.String(), "run record not found") && !strings.Contains(errOut.String(), "run state not found") {
		t.Fatalf("stderr = %q, want the missing-run explanation", errOut.String())
	}
}

func TestRunRejectsMissingRunID(t *testing.T) {
	var out, errOut bytes.Buffer
	code := RunRun(testBackground, subCreate, []string{flagStateRoot, t.TempDir()}, runTestDeps(t), &out, &errOut)
	if code != 2 {
		t.Fatalf("create without a run id exit = %d, want 2", code)
	}
}

func TestRunRejectsUnknownSubcommand(t *testing.T) {
	var out, errOut bytes.Buffer
	code := RunRun(testBackground, "delete", []string{testRunID}, runTestDeps(t), &out, &errOut)
	if code != 2 {
		t.Fatalf("unknown subcommand exit = %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), "unknown subcommand") {
		t.Fatalf("stderr = %q, want the unknown-subcommand explanation", errOut.String())
	}
}

// TestMainDispatchesRun exercises the production wiring: Main must route the
// run subcommand to a real manager over the given state root.
func TestMainDispatchesRun(t *testing.T) {
	root := t.TempDir()
	guardRunStateCleanup(t, root)
	var out, errOut bytes.Buffer
	code := Main(testBackground, []string{"run", subCreate, flagStateRoot, root, testRunID2}, &out, &errOut)
	if code != 0 {
		t.Fatalf("Main(run create) exit = %d, want 0 (stderr=%s)", code, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	code = Main(testBackground, []string{"run", subInspect, flagStateRoot, root, testRunID2}, &out, &errOut)
	if code != 0 {
		t.Fatalf("Main(run inspect) exit = %d, want 0 (stderr=%s)", code, errOut.String())
	}
	var inspection run.Inspection
	if err := json.Unmarshal(out.Bytes(), &inspection); err != nil {
		t.Fatalf("inspect output is not valid JSON: %v", err)
	}
	if inspection.Report.RunID != "run-0002-efgh" || inspection.Report.Status != domain.RunStatusCreated {
		t.Fatalf("inspection = %+v, want CREATED run-0002-efgh", inspection.Report)
	}
}

// TestRunCloseCompletesARun: close prints the terminal report only after the
// durable transition committed, with the reason redacted in transit (the
// JSON encoder HTML-escapes it) and no host path on stdout.
func TestRunCloseCompletesARun(t *testing.T) {
	root := t.TempDir()
	guardRunStateCleanup(t, root)
	deps := runTestDeps(t)
	startRunViaManager(t, deps, root)

	var out, errOut bytes.Buffer
	args := []string{flagStateRoot, root, flagOutcome, outcomeCompleted, "--reason", "done <b>", testRunID}
	code := RunRun(testBackground, subClose, args, deps, &out, &errOut)
	if code != 0 {
		t.Fatalf("run close exit = %d, want 0 (stderr=%s)", code, errOut.String())
	}
	var report domain.RunReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("run close output is not valid JSON: %v\n%s", err, out.String())
	}
	if report.RunID != testRunID || report.Status != domain.RunStatusCompleted {
		t.Fatalf("report = %+v, want COMPLETED %s", report, testRunID)
	}
	if report.Terminal == nil || report.Terminal.Outcome != domain.RunOutcomeCompleted {
		t.Fatalf("terminal = %+v, want outcome COMPLETED", report.Terminal)
	}
	if report.Terminal.Reconciled {
		t.Fatal("close must never mark the run reconciled")
	}
	if report.Terminal.Reason != "done <b>" {
		t.Fatalf("reason = %q, want the redacted reason echoed back", report.Terminal.Reason)
	}
	// The encoder escapes HTML-significant characters: the raw markup must
	// never appear and the escaped form must.
	if strings.Contains(out.String(), "<b>") {
		t.Fatalf("raw markup in the JSON output: %s", out.String())
	}
	if !strings.Contains(out.String(), "u003c") {
		t.Fatalf("reason must appear HTML-escaped in the JSON output: %s", out.String())
	}
	if strings.Contains(out.String(), root) {
		t.Fatalf("output leaks the state root path: %s", out.String())
	}
}

// TestRunCloseWithoutReason: --reason is optional; an empty reason persists
// as an empty one.
func TestRunCloseWithoutReason(t *testing.T) {
	root := t.TempDir()
	guardRunStateCleanup(t, root)
	deps := runTestDeps(t)
	startRunViaManager(t, deps, root)

	var out, errOut bytes.Buffer
	code := RunRun(testBackground, subClose, []string{flagStateRoot, root, flagOutcome, "FAILED", testRunID}, deps, &out, &errOut)
	if code != 0 {
		t.Fatalf("run close exit = %d, want 0 (stderr=%s)", code, errOut.String())
	}
	var report domain.RunReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("run close output is not valid JSON: %v\n%s", err, out.String())
	}
	if report.Status != domain.RunStatusFailed || report.Terminal == nil || report.Terminal.Reason != "" {
		t.Fatalf("report = %+v, want FAILED with an empty reason", report)
	}
}

// TestRunCloseOutcomeValidation pins the flag contract: --outcome is required,
// unknown values are rejected, and ERROR is reserved for reconcile.
func TestRunCloseOutcomeValidation(t *testing.T) {
	root := t.TempDir()
	guardRunStateCleanup(t, root)
	deps := runTestDeps(t)
	startRunViaManager(t, deps, root)

	cases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"missing outcome", []string{flagStateRoot, root, testRunID}, "--outcome is required"},
		{"error reserved for reconcile", []string{flagStateRoot, root, flagOutcome, "ERROR", testRunID}, "reserved for 'run reconcile'"},
		{"unknown outcome", []string{flagStateRoot, root, flagOutcome, "BOGUS", testRunID}, "unknown outcome"},
	}
	for _, tc := range cases {
		var out, errOut bytes.Buffer
		code := RunRun(testBackground, subClose, tc.args, deps, &out, &errOut)
		if code != 2 {
			t.Fatalf("%s: exit = %d, want 2", tc.name, code)
		}
		if out.Len() != 0 {
			t.Fatalf("%s: stdout = %q, want empty on a usage failure", tc.name, out.String())
		}
		if !strings.Contains(errOut.String(), tc.wantErr) {
			t.Fatalf("%s: stderr = %q, want it to mention %q", tc.name, errOut.String(), tc.wantErr)
		}
	}
}

// TestRunCloseUnknownRunFails: a close against a run that does not exist
// writes nothing to stdout and exits non-zero.
func TestRunCloseUnknownRunFails(t *testing.T) {
	var out, errOut bytes.Buffer
	code := RunRun(testBackground, subClose, []string{flagStateRoot, t.TempDir(), flagOutcome, outcomeCompleted, "run-9999-zzzz"}, runTestDeps(t), &out, &errOut)
	if code == 0 {
		t.Fatal("close of an unknown run exit = 0, want a classified failure")
	}
	if out.Len() != 0 {
		t.Fatalf("stdout = %q, want empty when the durable write did not commit", out.String())
	}
	if errOut.Len() == 0 {
		t.Fatal("stderr is empty, want the classified error")
	}
}

// TestRunReconcileAfterCrash: a lapsed lease is a crash; reconcile writes the
// terminal ERROR report with Reconciled: true.
func TestRunReconcileAfterCrash(t *testing.T) {
	root := t.TempDir()
	guardRunStateCleanup(t, root)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	deps := runTestDepsAt(t, func() time.Time { return now })
	startRunViaManager(t, deps, root)

	now = now.Add(2 * time.Hour) // the lease TTL is one hour: the lease lapsed

	var out, errOut bytes.Buffer
	args := []string{flagStateRoot, root, "--reason", "worker process died", testRunID}
	code := RunRun(testBackground, subReconcile, args, deps, &out, &errOut)
	if code != 0 {
		t.Fatalf("run reconcile exit = %d, want 0 (stderr=%s)", code, errOut.String())
	}
	var report domain.RunReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("run reconcile output is not valid JSON: %v\n%s", err, out.String())
	}
	if report.Status != domain.RunStatusError || report.Terminal == nil || !report.Terminal.Reconciled {
		t.Fatalf("report = %+v, want terminal ERROR with Reconciled = true", report)
	}
	if report.Terminal.Reason != "worker process died" {
		t.Fatalf("reason = %q, want the redacted reason echoed back", report.Terminal.Reason)
	}
	if strings.Contains(out.String(), root) {
		t.Fatalf("output leaks the state root path: %s", out.String())
	}
}

// TestRunReconcileRefusesALiveRun: reconcile against a run whose lease is
// still live fails classified and writes nothing to stdout.
func TestRunReconcileRefusesALiveRun(t *testing.T) {
	root := t.TempDir()
	guardRunStateCleanup(t, root)
	deps := runTestDeps(t)
	startRunViaManager(t, deps, root)

	var out, errOut bytes.Buffer
	code := RunRun(testBackground, subReconcile, []string{flagStateRoot, root, testRunID}, deps, &out, &errOut)
	if code == 0 {
		t.Fatal("reconcile of a live run exit = 0, want LEASE_NOT_OWNED")
	}
	if !strings.Contains(errOut.String(), "lease is still live") {
		t.Fatalf("stderr = %q, want the live-lease refusal", errOut.String())
	}
	if out.Len() != 0 {
		t.Fatalf("stdout = %q, want empty when the durable write did not commit", out.String())
	}
}

// TestRunList: list emits the path-free envelope with every run in sorted
// order; on an empty root it is an empty list, not an error.
func TestRunList(t *testing.T) {
	root := t.TempDir()
	guardRunStateCleanup(t, root)
	deps := runTestDeps(t)
	for _, id := range []string{testRunID2, testRunID} {
		var out, errOut bytes.Buffer
		if code := RunRun(testBackground, subCreate, []string{flagStateRoot, root, id}, deps, &out, &errOut); code != 0 {
			t.Fatalf("create %s exit = %d, want 0 (stderr=%s)", id, code, errOut.String())
		}
	}

	var out, errOut bytes.Buffer
	code := RunRun(testBackground, subList, []string{flagStateRoot, root}, deps, &out, &errOut)
	if code != 0 {
		t.Fatalf("run list exit = %d, want 0 (stderr=%s)", code, errOut.String())
	}
	var report domain.RunListReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("run list output is not valid JSON: %v\n%s", err, out.String())
	}
	if report.SchemaVersion != domain.RunListSchemaVersion {
		t.Fatalf("schemaVersion = %q, want %q", report.SchemaVersion, domain.RunListSchemaVersion)
	}
	if len(report.Runs) != 2 || report.Runs[0].RunID != testRunID || report.Runs[1].RunID != testRunID2 {
		t.Fatalf("runs = %+v, want [%s %s] in sorted order", report.Runs, testRunID, testRunID2)
	}
	if strings.Contains(out.String(), root) {
		t.Fatalf("output leaks the state root path: %s", out.String())
	}

	var emptyOut, emptyErr bytes.Buffer
	emptyRoot := t.TempDir()
	guardRunStateCleanup(t, emptyRoot)
	code = RunRun(testBackground, subList, []string{flagStateRoot, emptyRoot}, deps, &emptyOut, &emptyErr)
	if code != 0 {
		t.Fatalf("run list on an empty root exit = %d, want 0 (stderr=%s)", code, emptyErr.String())
	}
	var emptyReport domain.RunListReport
	if err := json.Unmarshal(emptyOut.Bytes(), &emptyReport); err != nil {
		t.Fatalf("empty list output is not valid JSON: %v", err)
	}
	if len(emptyReport.Runs) != 0 {
		t.Fatalf("runs = %+v, want empty", emptyReport.Runs)
	}
}

// TestRunCloseVerifierFactoryFailureRefuses: when the verifier cannot be
// built (daemon unreachable), `run close` refuses before the manager opens —
// nothing is written, stdout stays empty, and the run is still live
// afterwards. Cleanup is never claimed without proof capability.
func TestRunCloseVerifierFactoryFailureRefuses(t *testing.T) {
	root := t.TempDir()
	guardRunStateCleanup(t, root)
	deps := runTestDeps(t)
	startRunViaManager(t, deps, root)
	deps.NewCloseVerifier = func(context.Context) (func(context.Context, domain.LedgerResource) error, error) {
		return nil, &oci.Error{Kind: oci.FailureKindDaemonUnavailable, Op: "oci", Detail: "daemon unreachable"}
	}

	var out, errOut bytes.Buffer
	code := RunRun(testBackground, subClose, []string{flagStateRoot, root, flagOutcome, outcomeCompleted, testRunID}, deps, &out, &errOut)
	if code == 0 {
		t.Fatal("close with an unbuildable verifier exit = 0, want a classified refusal")
	}
	if out.Len() != 0 {
		t.Fatalf("stdout = %q, want empty when nothing was written", out.String())
	}
	if !strings.Contains(errOut.String(), "daemon unreachable") {
		t.Fatalf("stderr = %q, want the daemon-unreachable explanation", errOut.String())
	}

	// The run must still be live: the refusal happened before any write.
	m, err := deps.NewManager(root, nil)
	if err != nil {
		t.Fatalf("NewManager = %v, want nil", err)
	}
	defer func() { _ = m.CloseStore(testBackground) }()
	insp, err := m.Inspect(testBackground, testRunID)
	if err != nil {
		t.Fatalf("Inspect = %v, want nil", err)
	}
	if insp.Report.Status != domain.RunStatusRunning {
		t.Fatalf("status = %s, want RUNNING (the refused close wrote nothing)", insp.Report.Status)
	}
}

// TestRunListRejectsARunID: list takes no positional argument.
func TestRunListRejectsARunID(t *testing.T) {
	var out, errOut bytes.Buffer
	code := RunRun(testBackground, subList, []string{flagStateRoot, t.TempDir(), testRunID}, runTestDeps(t), &out, &errOut)
	if code != 2 {
		t.Fatalf("list with a run id exit = %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), "takes no run id") {
		t.Fatalf("stderr = %q, want the no-positional explanation", errOut.String())
	}
}

// TestRunCloseValidatesOutcomeBeforeDaemonAndStore falsifies the validation
// ordering fix: an invalid --outcome must be a usage error and must not reach
// the close verifier factory (the daemon ping) or open the manager (which
// creates the state root). Before the fix, `run close --outcome BOGUS` on a
// host without a daemon reported "daemon unreachable" and left a state-root
// directory behind for a command that could never run.
func TestRunCloseValidatesOutcomeBeforeDaemonAndStore(t *testing.T) {
	root := t.TempDir()
	guardRunStateCleanup(t, root)
	verifierCalled := false
	managerCalled := false
	deps := RunDeps{
		NewCloseVerifier: func(context.Context) (func(context.Context, domain.LedgerResource) error, error) {
			verifierCalled = true
			return nil, nil
		},
		NewManager: func(string, func(context.Context, domain.LedgerResource) error) (*run.Manager, error) {
			managerCalled = true
			return nil, errors.New("the manager must not be opened for an invalid outcome")
		},
	}
	var out, errOut bytes.Buffer
	code := RunRun(testBackground, subClose, []string{flagStateRoot, root, flagOutcome, "BOGUS", testRunID}, deps, &out, &errOut)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2 (usage error for an invalid outcome)", code)
	}
	if verifierCalled {
		t.Fatal("the close verifier factory was invoked for an invalid --outcome")
	}
	if managerCalled {
		t.Fatal("the manager was opened for an invalid --outcome")
	}
	if out.Len() != 0 {
		t.Fatalf("stdout = %q, want it empty on failure", out.String())
	}
	if !strings.Contains(errOut.String(), "outcome") {
		t.Fatalf("stderr = %q, want it to explain the outcome problem", errOut.String())
	}
}
