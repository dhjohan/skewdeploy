// Package cli contains the thin stateless command surface. It owns argument
// parsing, exit codes, and output rendering; it does not own domain rules.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/dhjohan/skewdeploy/internal/diffgate"
	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/source"
)

// DefaultGateTimeout bounds one Tier 0 gate evaluation.
const DefaultGateTimeout = 5 * time.Second

// GateEvaluator is the test seam for the CLI. The production implementation is
// a diffgate.Evaluator backed by a read-only Git client.
type GateEvaluator interface {
	Evaluate(ctx context.Context, repoDir string) (domain.GateReport, error)
}

// GateDeps carries injectable collaborators for tests.
type GateDeps struct {
	NewEvaluator func(repoDir string) GateEvaluator
	Timeout      time.Duration
}

// DefaultGateDeps wires the production read-only Git evaluator.
func DefaultGateDeps() GateDeps {
	return GateDeps{
		NewEvaluator: func(string) GateEvaluator {
			return diffgate.NewEvaluator(source.NewGitClient())
		},
		Timeout: DefaultGateTimeout,
	}
}

// Main is the process entrypoint. It returns an exit code instead of calling
// os.Exit so tests can exercise it.
func Main(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	signalCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	if len(args) == 0 {
		writeUsage(stderr)
		return 2
	}
	switch args[0] {
	case "gate":
		return RunGate(signalCtx, args[1:], DefaultGateDeps(), stdout, stderr)
	case "snapshot":
		return RunSnapshot(signalCtx, args[1:], DefaultSnapshotDeps(), stdout, stderr)
	case "run":
		if len(args) < 2 {
			writeRunUsage(stderr)
			return 2
		}
		return RunRun(signalCtx, args[1], args[2:], DefaultRunDeps(), stdout, stderr)
	case "help", "-h", "--help":
		writeUsage(stdout)
		return 0
	default:
		_, _ = fmt.Fprintf(stderr, "skewdeploy: unknown command %q\n", args[0])
		writeUsage(stderr)
		return 2
	}
}

// RunGate executes the Tier 0 diff gate command.
func RunGate(ctx context.Context, args []string, deps GateDeps, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("gate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repo := fs.String("repo", ".", "target repository directory")
	format := fs.String("format", "json", "output format (json)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "skewdeploy gate: unexpected positional arguments")
		return 2
	}
	if *format != "json" {
		_, _ = fmt.Fprintf(stderr, "skewdeploy gate: unsupported format %q\n", *format)
		return 2
	}

	timeout := deps.Timeout
	if timeout <= 0 {
		timeout = DefaultGateTimeout
	}
	evalCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	evaluator := deps.NewEvaluator(*repo)
	report, err := evaluator.Evaluate(evalCtx, *repo)
	if encodeErr := encodeReport(stdout, report); encodeErr != nil {
		_, _ = fmt.Fprintf(stderr, "skewdeploy gate: encode report: %v\n", encodeErr)
		return 2
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "skewdeploy gate: %v\n", err)
		return exitCodeForError(err)
	}
	return 0
}

func encodeReport(w io.Writer, report domain.GateReport) error {
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(true)
	return encoder.Encode(report)
}

func exitCodeForError(err error) int {
	if errors.Is(err, context.Canceled) {
		return 130
	}
	return 2
}

func writeUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "usage:")
	_, _ = fmt.Fprintln(w, "  skewdeploy gate [--repo DIR] [--format json]")
	_, _ = fmt.Fprintln(w, "  skewdeploy snapshot --repo DIR --base REF --out PARENT [--format json]")
	writeRunUsage(w)
}
