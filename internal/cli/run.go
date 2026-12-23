package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/oci"
	"github.com/dhjohan/skewdeploy/internal/run"
	"github.com/dhjohan/skewdeploy/internal/source"
)

// runCloseTimeout bounds the store drain at the end of a run command, so a
// shutdown can never hang the CLI.
const runCloseTimeout = 5 * time.Second

// The run subcommands.
const (
	subCreate    = "create"
	subInspect   = "inspect"
	subClose     = "close"
	subReconcile = "reconcile"
	subList      = "list"
)

// RunDeps carries injectable collaborators for the run command surface. The
// CLI owns parsing, exit codes, and rendering; the manager owns lifecycle.
type RunDeps struct {
	// NewManager opens a manager on the given state root. verify is the
	// close verifier for this invocation (nil outside `run close`, where
	// the M1 seam applies) — see NewCloseVerifier.
	NewManager func(stateRoot string, verify func(context.Context, domain.LedgerResource) error) (*run.Manager, error)
	// NewCloseVerifier builds the resource verifier for `run close` only.
	// It is consulted before the manager opens: a construction failure
	// (e.g. the daemon is unreachable) refuses the command before anything
	// is written, rather than terminalizing cleanup nobody can prove.
	// Nil leaves the M1 seam in place (tests).
	NewCloseVerifier func(ctx context.Context) (func(context.Context, domain.LedgerResource) error, error)
}

// containmentRoot returns the repository root that contains dir, discovered
// through the source boundary, so the containment boundary is the repository
// and not merely the directory the process happened to be started in. Git
// resolves the repository by walking upward, so a state root anywhere inside
// the repository is caught even when the CLI runs from a subdirectory. When dir
// is not inside a discoverable work tree — outside any repository, inside a
// bare repository, or git unavailable — it falls back to dir itself, which
// preserves the previous conservative behaviour.
func containmentRoot(ctx context.Context, dir string) string {
	if root, err := source.NewGitClient().RepoRoot(ctx, dir); err == nil && root != "" {
		return root
	}
	return dir
}

// DefaultRunDeps wires the production manager factory. The repository root
// containing the working directory is the containment root, so a state root
// inside the target repository is rejected rather than silently writing durable
// state into it.
func DefaultRunDeps() RunDeps {
	return RunDeps{
		NewManager: func(stateRoot string, verify func(context.Context, domain.LedgerResource) error) (*run.Manager, error) {
			wd, err := os.Getwd()
			if err != nil {
				return nil, err
			}
			repoDir := containmentRoot(context.Background(), wd)
			return run.OpenManager(stateRoot, run.Options{RepoDir: repoDir, CloseVerifier: verify})
		},
		NewCloseVerifier: func(ctx context.Context) (func(context.Context, domain.LedgerResource) error, error) {
			rt, err := oci.NewDockerRuntimeFromEnv(ctx)
			if err != nil {
				return nil, err
			}
			return run.CloseVerifierForRuntime(rt), nil
		},
	}
}

// defaultStateRoot returns the default durable run-state root: the OS user
// cache directory, which is outside any target repository.
func defaultStateRoot() string {
	cache, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(cache, "skewdeploy", "state")
}

// RunRun executes the run subcommands: create, inspect, close, reconcile, and
// list. The subcommand is an explicit parameter and args are the arguments
// after it, so this function never slices the command line itself.
//
// Success means the durable transition committed: the report is written to
// stdout only after the manager returned it without error. On any failure
// stdout stays empty and the classified error goes to stderr with a non-zero
// exit code.
func RunRun(ctx context.Context, sub string, args []string, deps RunDeps, stdout, stderr io.Writer) int {
	switch sub {
	case subCreate, subInspect, subClose, subReconcile, subList:
	default:
		_, _ = fmt.Fprintf(stderr, "skewdeploy run: unknown subcommand %q\n", sub)
		writeRunUsage(stderr)
		return 2
	}

	fs := flag.NewFlagSet("run "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	stateRoot := fs.String("state-root", defaultStateRoot(), "durable run-state root (outside the repository)")
	var reason, outcome *string
	if sub == subClose || sub == subReconcile {
		reason = fs.String("reason", "", "terminal reason; redacted and bounded before it is persisted")
	}
	if sub == subClose {
		outcome = fs.String("outcome", "", "terminal outcome: COMPLETED, FAILED, or CANCELLED")
	}
	// Flags precede the run id, the Go flag convention: the package stops
	// parsing at the first positional argument, and peeling a leading id off by
	// hand is how "exactly one run id is required" claims started.
	if err := fs.Parse(args); err != nil {
		return 2
	}
	wantArgs := 1
	if sub == subList {
		wantArgs = 0
	}
	if fs.NArg() != wantArgs {
		if wantArgs == 1 {
			_, _ = fmt.Fprintf(stderr, "skewdeploy run %s: exactly one run id is required\n", sub)
		} else {
			_, _ = fmt.Fprintf(stderr, "skewdeploy run %s: takes no run id\n", sub)
		}
		return 2
	}
	runID := ""
	if wantArgs == 1 {
		runID = fs.Arg(0)
	}
	if *stateRoot == "" {
		_, _ = fmt.Fprintln(stderr, "skewdeploy run: a state root is required (use --state-root)")
		return 2
	}

	// Validate the terminal outcome before any daemon or store work. A
	// malformed --outcome must be a usage error, not a daemon ping or a
	// created state root: otherwise `run close --outcome BOGUS` on a host
	// without a daemon reports "daemon unreachable" and leaves a state-root
	// directory behind for a command that could never run.
	var closeOutcome domain.RunOutcome
	if sub == subClose {
		var ok bool
		closeOutcome, ok = parseCloseOutcome(*outcome, stderr)
		if !ok {
			return 2
		}
	}

	// Only `run close` needs a verifier, and only close builds one: other
	// subcommands never pay a daemon ping. A construction failure refuses
	// the command before the manager opens — nothing is written.
	var verifier func(context.Context, domain.LedgerResource) error
	if sub == subClose && deps.NewCloseVerifier != nil {
		v, err := deps.NewCloseVerifier(ctx)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "skewdeploy run %s: %v\n", sub, err)
			return exitCodeForError(err)
		}
		verifier = v
	}

	manager, err := deps.NewManager(*stateRoot, verifier)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "skewdeploy run %s: %v\n", sub, err)
		return exitCodeForError(err)
	}
	defer closeRunManager(ctx, manager)

	switch sub {
	case subCreate:
		rec, err := manager.Create(ctx, runID)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "skewdeploy run create: %v\n", err)
			return exitCodeForError(err)
		}
		return encodeRunJSON(stdout, domain.NewRunReport(rec), stderr)
	case subInspect:
		inspection, err := manager.Inspect(ctx, runID)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "skewdeploy run inspect: %v\n", err)
			return exitCodeForError(err)
		}
		return encodeRunJSON(stdout, inspection, stderr)
	case subClose:
		rec, err := manager.Close(ctx, runID, closeOutcome, *reason)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "skewdeploy run close: %v\n", err)
			return exitCodeForError(err)
		}
		return encodeRunJSON(stdout, domain.NewRunReport(rec), stderr)
	case subReconcile:
		rec, err := manager.Reconcile(ctx, runID, *reason)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "skewdeploy run reconcile: %v\n", err)
			return exitCodeForError(err)
		}
		return encodeRunJSON(stdout, domain.NewRunReport(rec), stderr)
	case subList:
		report, err := manager.List(ctx)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "skewdeploy run list: %v\n", err)
			return exitCodeForError(err)
		}
		return encodeRunJSON(stdout, report, stderr)
	default:
		return 2 // unreachable: sub was validated above
	}
}

// parseCloseOutcome validates the --outcome flag for run close. ERROR is
// rejected here on purpose: reconciliation owns the Reconciled: true ERROR
// write (ADR 0008), and the transition table would otherwise let a close
// write an ERROR record with Reconciled: false.
func parseCloseOutcome(raw string, stderr io.Writer) (domain.RunOutcome, bool) {
	if raw == "" {
		_, _ = fmt.Fprintln(stderr, "skewdeploy run close: --outcome is required (COMPLETED, FAILED, or CANCELLED)")
		return "", false
	}
	outcome := domain.RunOutcome(raw)
	if outcome == domain.RunOutcomeError {
		_, _ = fmt.Fprintln(stderr, "skewdeploy run close: outcome ERROR is reserved for 'run reconcile'")
		return "", false
	}
	if !outcome.IsValid() {
		_, _ = fmt.Fprintf(stderr, "skewdeploy run close: unknown outcome %q (want COMPLETED, FAILED, or CANCELLED)\n", raw)
		return "", false
	}
	return outcome, true
}

// closeRunManager drains the store on a detached, bounded context, so a
// cancelled command can still shut its durable state down cleanly. Deriving
// from the caller's context with WithoutCancel keeps the values but survives
// its cancellation, which is what a cleanup path needs.
func closeRunManager(ctx context.Context, m *run.Manager) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), runCloseTimeout)
	defer cancel()
	_ = m.CloseStore(cleanupCtx)
}

func encodeRunJSON(w io.Writer, v any, stderr io.Writer) int {
	if err := encodeJSON(w, v); err != nil {
		_, _ = fmt.Fprintf(stderr, "skewdeploy run: encode output: %v\n", err)
		return 2
	}
	return 0
}

func writeRunUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "  skewdeploy run create [--state-root DIR] RUN_ID")
	_, _ = fmt.Fprintln(w, "  skewdeploy run inspect [--state-root DIR] RUN_ID")
	_, _ = fmt.Fprintln(w, "  skewdeploy run close [--state-root DIR] --outcome OUTCOME [--reason TEXT] RUN_ID")
	_, _ = fmt.Fprintln(w, "  skewdeploy run reconcile [--state-root DIR] [--reason TEXT] RUN_ID")
	_, _ = fmt.Fprintln(w, "  skewdeploy run list [--state-root DIR]")
}
