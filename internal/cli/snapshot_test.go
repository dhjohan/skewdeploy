package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/snapshot"
)

func TestRunSnapshotValidatesFlagsAndEmitsJSON(t *testing.T) {
	t.Parallel()

	var got snapshot.Options
	deps := SnapshotDeps{
		Timeout: time.Minute,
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
