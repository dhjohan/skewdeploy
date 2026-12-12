package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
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
	testRunID     = "run-0001-abcd"
	testRunID2    = "run-0002-efgh"
)

// runTestDeps opens real managers on test state roots with a fixed clock, so
// the CLI is exercised against the same durable behavior production uses.
func runTestDeps(t *testing.T) RunDeps {
	t.Helper()
	return RunDeps{
		NewManager: func(stateRoot string) (*run.Manager, error) {
			return run.OpenManager(stateRoot, run.Options{
				Now:      func() time.Time { return time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC) },
				HolderID: "holder-1",
				LeaseTTL: time.Hour,
			})
		},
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
