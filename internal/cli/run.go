package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/run"
)

// RunCloseTimeout bounds the store drain at the end of a run command, so a
// shutdown can never hang the CLI.
const RunCloseTimeout = 5 * time.Second

// The run subcommands.
const (
	subCreate  = "create"
	subInspect = "inspect"
)

// RunDeps carries injectable collaborators for the run command surface. The
// CLI owns parsing, exit codes, and rendering; the manager owns lifecycle.
type RunDeps struct {
	// NewManager opens a manager on the given state root.
	NewManager func(stateRoot string) (*run.Manager, error)
}

// DefaultRunDeps wires the production manager factory. The working directory
// is the containment root, so a state root inside the target repository is
// rejected rather than silently writing durable state into it.
func DefaultRunDeps() RunDeps {
	return RunDeps{
		NewManager: func(stateRoot string) (*run.Manager, error) {
			wd, err := os.Getwd()
			if err != nil {
				return nil, err
			}
			return run.OpenManager(stateRoot, run.Options{RepoDir: wd})
		},
	}
}

// DefaultStateRoot returns the default durable run-state root: the OS user
// cache directory, which is outside any target repository.
func DefaultStateRoot() string {
	cache, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(cache, "skewdeploy", "state")
}

// RunRun executes the run subcommands: create and inspect. The subcommand is
// an explicit parameter and args are the arguments after it, so this function
// never slices the command line itself.
func RunRun(ctx context.Context, sub string, args []string, deps RunDeps, stdout, stderr io.Writer) int {
	if sub != subCreate && sub != subInspect {
		_, _ = fmt.Fprintf(stderr, "skewdeploy run: unknown subcommand %q\n", sub)
		writeRunUsage(stderr)
		return 2
	}

	fs := flag.NewFlagSet("run "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	stateRoot := fs.String("state-root", DefaultStateRoot(), "durable run-state root (outside the repository)")
	// Flags precede the run id, the Go flag convention: the package stops
	// parsing at the first positional argument, and peeling a leading id off by
	// hand is how "exactly one run id is required" claims started.
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		_, _ = fmt.Fprintf(stderr, "skewdeploy run %s: exactly one run id is required\n", sub)
		return 2
	}
	runID := fs.Arg(0)
	if *stateRoot == "" {
		_, _ = fmt.Fprintln(stderr, "skewdeploy run: a state root is required (use --state-root)")
		return 2
	}

	manager, err := deps.NewManager(*stateRoot)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "skewdeploy run %s: %v\n", sub, err)
		return exitCodeForError(err)
	}
	defer closeRunManager(ctx, manager)

	switch sub {
	case "create":
		rec, err := manager.Create(ctx, runID)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "skewdeploy run create: %v\n", err)
			return exitCodeForError(err)
		}
		return encodeRunJSON(stdout, domain.NewRunReport(rec), stderr)
	case "inspect":
		inspection, err := manager.Inspect(ctx, runID)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "skewdeploy run inspect: %v\n", err)
			return exitCodeForError(err)
		}
		return encodeRunJSON(stdout, inspection, stderr)
	default:
		return 2 // unreachable: sub was validated above
	}
}

// closeRunManager drains the store on a detached, bounded context, so a
// cancelled command can still shut its durable state down cleanly. Deriving
// from the caller's context with WithoutCancel keeps the values but survives
// its cancellation, which is what a cleanup path needs.
func closeRunManager(ctx context.Context, m *run.Manager) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), RunCloseTimeout)
	defer cancel()
	_ = m.CloseStore(cleanupCtx)
}

func encodeRunJSON(w io.Writer, v any, stderr io.Writer) int {
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(true)
	if err := encoder.Encode(v); err != nil {
		_, _ = fmt.Fprintf(stderr, "skewdeploy run: encode output: %v\n", err)
		return 2
	}
	return 0
}

func writeRunUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "  skewdeploy run create [--state-root DIR] RUN_ID")
	_, _ = fmt.Fprintln(w, "  skewdeploy run inspect [--state-root DIR] RUN_ID")
}
