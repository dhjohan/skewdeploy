package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/snapshot"
)

// DefaultSnapshotTimeout bounds one M0B snapshot capture.
const DefaultSnapshotTimeout = 5 * time.Minute

// SnapshotDeps is the test seam for the snapshot command.
type SnapshotDeps struct {
	Capture func(ctx context.Context, opts snapshot.Options) (domain.SnapshotReport, error)
	Timeout time.Duration
}

// DefaultSnapshotDeps wires the production snapshot capture.
func DefaultSnapshotDeps() SnapshotDeps {
	return SnapshotDeps{
		Capture: func(ctx context.Context, opts snapshot.Options) (domain.SnapshotReport, error) {
			snap, err := snapshot.Capture(ctx, opts)
			if err != nil {
				return snapshot.ErrorReport(err), err
			}
			return snap.Report(), nil
		},
		Timeout: DefaultSnapshotTimeout,
	}
}

// RunSnapshot executes the M0B snapshot command.
func RunSnapshot(ctx context.Context, args []string, deps SnapshotDeps, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("snapshot", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repo := fs.String("repo", ".", "target repository directory")
	base := fs.String("base", "", "required base ref, for example origin/main or HEAD")
	out := fs.String("out", "", "required existing parent directory outside the target repository")
	format := fs.String("format", "json", "output format (json)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "skewdeploy snapshot: unexpected positional arguments")
		return 2
	}
	if *format != "json" {
		_, _ = fmt.Fprintf(stderr, "skewdeploy snapshot: unsupported format %q\n", *format)
		return 2
	}
	if *base == "" || *out == "" {
		_, _ = fmt.Fprintln(stderr, "skewdeploy snapshot: --base and --out are required")
		return 2
	}

	timeout := deps.Timeout
	if timeout <= 0 {
		timeout = DefaultSnapshotTimeout
	}
	captureCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	report, err := deps.Capture(captureCtx, snapshot.Options{
		RepoDir:   *repo,
		BaseRef:   *base,
		OutParent: *out,
	})
	if encodeErr := encodeSnapshotReport(stdout, report); encodeErr != nil {
		_, _ = fmt.Fprintf(stderr, "skewdeploy snapshot: encode report: %v\n", encodeErr)
		return 2
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "skewdeploy snapshot: %v\n", err)
		return exitCodeForError(err)
	}
	return 0
}

// encodeReport is shared by gate and snapshot JSON output.
func encodeSnapshotReport(w io.Writer, report domain.SnapshotReport) error {
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(true)
	return encoder.Encode(report)
}
