package diffgate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/source"
)

const (
	fixtureREADME     = "README.md"
	fixtureMigrationB = "db/migrations/002_b.sql"
)

type fakeStatusReader struct {
	result source.StatusResult
	err    error
}

func (f fakeStatusReader) Status(ctx context.Context, _ string) (source.StatusResult, error) {
	if err := ctx.Err(); err != nil {
		return source.StatusResult{}, err
	}
	return f.result, f.err
}

func TestIsSchemaPath(t *testing.T) {
	t.Parallel()

	schema := []string{
		"migrations/001_init.sql",
		"db/migrations/004_add_users.sql",
		"database/migrations/nested/005.sql",
		"schema/types.sql",
		"sql/migrations/006.sql",
	}
	for _, path := range schema {
		if !IsSchemaPath(path) {
			t.Fatalf("IsSchemaPath(%q) = false, want true", path)
		}
	}

	notSchema := []string{
		fixtureREADME,
		"migrations/README.md",
		"src/query.sql",
		"db/migrations/004_add_users.sql.bak",
		"docs/schema/example.sql",
		"migrations/001_init.SQL",
		"db/migrations",
		"db/../migrations/001_init.sql",
	}
	for _, path := range notSchema {
		if IsSchemaPath(path) {
			t.Fatalf("IsSchemaPath(%q) = true, want false", path)
		}
	}
}

func TestEvaluateRunRequiredAndSkipped(t *testing.T) {
	t.Parallel()

	runEvaluator := NewEvaluator(fakeStatusReader{result: source.StatusResult{Paths: []string{
		fixtureREADME,
		fixtureMigrationB,
		"db/migrations/001_a.sql",
		fixtureMigrationB,
	}}})
	report, err := runEvaluator.Evaluate(context.Background(), ".")
	if err != nil {
		t.Fatalf("Evaluate returned error: %v", err)
	}
	if report.Status != domain.GateStatusRunRequired {
		t.Fatalf("Status = %q, want %q", report.Status, domain.GateStatusRunRequired)
	}
	want := []string{"db/migrations/001_a.sql", fixtureMigrationB}
	if strings.Join(report.ChangedSchemaPaths, "\n") != strings.Join(want, "\n") {
		t.Fatalf("ChangedSchemaPaths = %q, want %q", report.ChangedSchemaPaths, want)
	}
	if report.Truncated {
		t.Fatalf("Truncated = true, want false")
	}

	skipEvaluator := NewEvaluator(fakeStatusReader{result: source.StatusResult{Paths: []string{fixtureREADME, "src/app.go"}}})
	report, err = skipEvaluator.Evaluate(context.Background(), ".")
	if err != nil {
		t.Fatalf("Evaluate returned error: %v", err)
	}
	if report.Status != domain.GateStatusSkippedNoSchemaTouch {
		t.Fatalf("Status = %q, want %q", report.Status, domain.GateStatusSkippedNoSchemaTouch)
	}
	if len(report.ChangedSchemaPaths) != 0 || report.ChangedSchemaPaths == nil {
		t.Fatalf("ChangedSchemaPaths = %#v, want empty non-nil slice", report.ChangedSchemaPaths)
	}

	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	if strings.Contains(string(encoded), `"PASS"`) || strings.Contains(string(encoded), `"verdict"`) {
		t.Fatalf("report contains forbidden verdict surface: %s", encoded)
	}
}

func TestEvaluateTruncatesAndClassifiesErrors(t *testing.T) {
	t.Parallel()

	truncating := NewEvaluator(fakeStatusReader{result: source.StatusResult{
		Paths: []string{"migrations/a.sql", "migrations/b.sql", "migrations/c.sql"},
	}})
	truncating.maxPaths = 2
	report, err := truncating.Evaluate(context.Background(), ".")
	if err != nil {
		t.Fatalf("Evaluate returned error: %v", err)
	}
	if report.Status != domain.GateStatusRunRequired || !report.Truncated || len(report.ChangedSchemaPaths) != 2 {
		t.Fatalf("report = %+v, want RUN_REQUIRED with 2 truncated paths", report)
	}

	sourceErr := &source.Error{Kind: domain.ErrorKindNotRepository, Op: "git status", Detail: "not a Git work tree"}
	evaluator := NewEvaluator(fakeStatusReader{err: sourceErr})
	report, err = evaluator.Evaluate(context.Background(), ".")
	if err == nil {
		t.Fatalf("Evaluate succeeded with source error")
	}
	if report.Status != domain.GateStatusError || report.Error == nil || report.Error.Kind != domain.ErrorKindNotRepository {
		t.Fatalf("report = %+v, want ERROR/NOT_GIT_REPOSITORY", report)
	}

	badPath := NewEvaluator(fakeStatusReader{result: source.StatusResult{Paths: []string{"../escape.sql"}}})
	report, err = badPath.Evaluate(context.Background(), ".")
	if err == nil || report.Status != domain.GateStatusError || report.Error == nil || report.Error.Kind != domain.ErrorKindMalformedOutput {
		t.Fatalf("bad path report = %+v err=%v, want ERROR/MALFORMED_OUTPUT", report, err)
	}

	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	report, err = NewEvaluator(fakeStatusReader{}).Evaluate(expired, ".")
	if !errors.Is(err, context.DeadlineExceeded) || report.Status != domain.GateStatusError || report.Error == nil || report.Error.Kind != domain.ErrorKindTimeout {
		t.Fatalf("expired report = %+v err=%v, want ERROR/TIMEOUT", report, err)
	}
}

func TestEvaluateRedactsSourceFailure(t *testing.T) {
	t.Parallel()

	marker := "diffgate-test-credential"
	sourceErr := &source.Error{
		Kind:   domain.ErrorKindCommandFailed,
		Op:     "git status",
		Detail: "git failed: password=" + marker,
	}
	report, err := NewEvaluator(fakeStatusReader{err: sourceErr}).Evaluate(context.Background(), ".")
	if err == nil {
		t.Fatal("Evaluate succeeded with a source error")
	}
	if report.Error == nil || strings.Contains(report.Error.Message, marker) || !strings.Contains(report.Error.Message, "[REDACTED]") {
		t.Fatalf("gate error report did not redact the diagnostic: %+v", report.Error)
	}
	if strings.Contains(err.Error(), marker) {
		t.Fatalf("returned error leaked the diagnostic: %q", err)
	}
}

func TestEvaluateFindsSchemaPathAfterManyNonSchemaPaths(t *testing.T) {
	t.Parallel()

	paths := make([]string, 0, 1026)
	for i := 0; i < 1025; i++ {
		paths = append(paths, fmt.Sprintf("src/file-%04d.go", i))
	}
	paths = append(paths, fixtureMigrationB)

	report, err := NewEvaluator(fakeStatusReader{result: source.StatusResult{Paths: paths}}).
		Evaluate(context.Background(), ".")
	if err != nil {
		t.Fatalf("Evaluate returned error: %v", err)
	}
	if report.Status != domain.GateStatusRunRequired {
		t.Fatalf("Status = %q, want %q; a truncated source list must not hide the migration", report.Status, domain.GateStatusRunRequired)
	}
	if len(report.ChangedSchemaPaths) != 1 || report.ChangedSchemaPaths[0] != fixtureMigrationB {
		t.Fatalf("ChangedSchemaPaths = %v, want [%s]", report.ChangedSchemaPaths, fixtureMigrationB)
	}
	if report.Truncated {
		t.Fatalf("Truncated = true, want false for one retained schema path")
	}
}
