package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/snapshot"
)

func TestRunSnapshotValidatesFlagsAndEmitsJSON(t *testing.T) {
	t.Parallel()

	var got snapshot.Options
	deps := SnapshotDeps{
		Capture: func(_ context.Context, opts snapshot.Options) (domain.SnapshotReport, error) {
			got = opts
			return domain.SnapshotReport{
				SchemaVersion: domain.SnapshotSchemaVersion,
				SnapshotID:    "test-snapshot",
				BaseRef:       opts.BaseRef,
				HeadTree:      "1111111111111111111111111111111111111111",
			}, nil
		},
	}

	var stdout, stderr bytes.Buffer
	if code := RunSnapshot(context.Background(), []string{flagRepo, argRepo, flagBase, argHead}, deps, &stdout, &stderr); code != 2 {
		t.Fatalf("missing out exit = %d, want 2", code)
	}

	stdout.Reset()
	stderr.Reset()
	code := RunSnapshot(context.Background(), []string{flagRepo, argRepo, flagBase, argHead, flagOut, argOut}, deps, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit = %d, want 0; stderr=%s", code, stderr.String())
	}
	if got.RepoDir != argRepo || got.BaseRef != argHead || got.OutParent != argOut {
		t.Fatalf("opts = %+v", got)
	}
	var report domain.SnapshotReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("decode stdout: %v\n%s", err, stdout.String())
	}
	if report.SchemaVersion != domain.SnapshotSchemaVersion || report.SnapshotID != "test-snapshot" {
		t.Fatalf("report = %+v", report)
	}
	if strings.Contains(stdout.String(), `"PASS"`) || strings.Contains(stdout.String(), `"verdict"`) {
		t.Fatalf("snapshot stdout contains verdict surface: %s", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := RunSnapshot(context.Background(), []string{flagBase, argHead, flagOut, argOut, "--format", "yaml"}, deps, &stdout, &stderr); code != 2 {
		t.Fatalf("bad format exit = %d, want 2", code)
	}
}

func TestRunSnapshotRedactsFailureOutput(t *testing.T) {
	t.Parallel()

	marker := "cli-snapshot-test-credential"
	snapshotErr := &snapshot.Error{
		Kind:   domain.ErrorKindCommandFailed,
		Op:     "git rev-parse",
		Detail: "postgres://user:" + marker + "@example.invalid/db",
	}
	deps := SnapshotDeps{
		Capture: func(_ context.Context, _ snapshot.Options) (domain.SnapshotReport, error) {
			return snapshot.ErrorReport(snapshotErr), snapshotErr
		},
	}
	var stdout, stderr bytes.Buffer
	args := []string{flagRepo, argRepo, flagBase, argHead, flagOut, argOut}
	if code := RunSnapshot(context.Background(), args, deps, &stdout, &stderr); code != 2 {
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
