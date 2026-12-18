package snapshot

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/source"
)

func TestIsCredentialPath(t *testing.T) {
	t.Parallel()

	credential := []string{
		".env",
		".env.local",
		"config/.env.production",
		"certs/server.pem",
		"keys/id_rsa",
		"tls/KEY.key",
		"secrets/app.p12",
	}
	for _, path := range credential {
		if !isCredentialPath(path) {
			t.Fatalf("isCredentialPath(%q) = false, want true", path)
		}
	}

	allowed := []string{
		"README.md",
		"db/migrations/001_init.sql",
		"config/env.example",
		"keys/README",
	}
	for _, path := range allowed {
		if isCredentialPath(path) {
			t.Fatalf("isCredentialPath(%q) = true, want false", path)
		}
	}
}

func TestParseLsTree(t *testing.T) {
	t.Parallel()

	data := []byte("100644 blob 1111111111111111111111111111111111111111\tREADME.md\x00" +
		"100755 blob 2222222222222222222222222222222222222222\tdb/run.sh\x00" +
		"160000 commit 3333333333333333333333333333333333333333\tsub\x00")
	entries, err := parseLsTree(data)
	if err != nil {
		t.Fatalf("parseLsTree: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3", len(entries))
	}
	if entries[0].Path != "README.md" || entries[1].Mode != "100755" || entries[2].Type != "commit" {
		t.Fatalf("entries = %+v", entries)
	}

	_, err = parseLsTree([]byte("100644 blob 1111\t../escape\x00"))
	var snapshotErr *Error
	if !errors.As(err, &snapshotErr) {
		t.Fatalf("path escape error type = %T, want *Error", err)
	}
	if snapshotErr.Kind != domain.ErrorKindPathEscape {
		t.Fatalf("Kind = %q, want PATH_ESCAPE", snapshotErr.Kind)
	}
}

func TestParseLsFilesStage(t *testing.T) {
	t.Parallel()

	data := []byte("100644 1111111111111111111111111111111111111111 0\tREADME.md\x00" +
		"100755 2222222222222222222222222222222222222222 0\tdb/run.sh\x00")
	modes, err := parseLsFilesStage(data)
	if err != nil {
		t.Fatalf("parseLsFilesStage: %v", err)
	}
	if modes["README.md"] != "100644" || modes["db/run.sh"] != "100755" {
		t.Fatalf("modes = %+v", modes)
	}
}

func TestErrorReportClassifiesSnapshotError(t *testing.T) {
	t.Parallel()

	err := &Error{Kind: domain.ErrorKindInvalidBase, Op: opSnapshot, Detail: "bad base"}
	report := ErrorReport(err)
	if report.SchemaVersion != domain.SnapshotSchemaVersion || report.Error == nil || report.Error.Kind != domain.ErrorKindInvalidBase {
		t.Fatalf("report = %+v", report)
	}
}

func TestErrorRedactsAndBoundsPublicDiagnostics(t *testing.T) {
	t.Parallel()

	marker := "snapshot-test-credential"
	rawCause := errors.New("raw cause")
	err := &Error{
		Kind:   domain.ErrorKindUnsupportedFileType,
		Op:     "snapshot materialize",
		Detail: "unsupported path db/migrations/password=" + marker + ".sql",
		Err:    rawCause,
	}
	rendered := err.Error()
	if strings.Contains(rendered, marker) {
		t.Fatalf("Error() leaked credential-shaped repository text: %q", rendered)
	}
	report := ErrorReport(err)
	if report.Error == nil || strings.Contains(report.Error.Message, marker) || !strings.Contains(report.Error.Message, "[REDACTED]") {
		t.Fatalf("public report did not redact the diagnostic: %+v", report.Error)
	}
	if !errors.Is(err, rawCause) {
		t.Fatal("Unwrap no longer exposes the raw cause")
	}

	token := "ghp_" + strings.Repeat("a", 20)
	sourceReport := ErrorReport(&source.Error{
		Kind:   domain.ErrorKindCommandFailed,
		Op:     "git status",
		Detail: "git rejected " + token,
	})
	if sourceReport.Error == nil || strings.Contains(sourceReport.Error.Message, token) || !strings.Contains(sourceReport.Error.Message, "[REDACTED]") {
		t.Fatalf("source-backed report did not redact the token: %+v", sourceReport.Error)
	}

	long := (&Error{Kind: domain.ErrorKindCommandFailed, Op: opSnapshot, Detail: strings.Repeat("x", 2000)}).Error()
	if len(long) > 512 {
		t.Fatalf("rendered diagnostic has %d bytes, want at most 512", len(long))
	}
	ordinary := (&Error{Kind: domain.ErrorKindInvalidBase, Op: opSnapshot, Detail: "bad base"}).Error()
	if ordinary != "snapshot: bad base" {
		t.Fatalf("ordinary diagnostic = %q", ordinary)
	}
}

func requireSnapshotErrorKind(t *testing.T, err error, want domain.ErrorKind) string {
	t.Helper()
	var snapshotErr *Error
	if !errors.As(err, &snapshotErr) {
		t.Fatalf("error type = %T, want *snapshot.Error: %v", err, err)
	}
	if snapshotErr.Kind != want {
		t.Fatalf("Kind = %q, want %q: %v", snapshotErr.Kind, want, err)
	}
	return snapshotErr.Op
}

func TestClassifyResolveErrorPreservesInfrastructure(t *testing.T) {
	t.Parallel()

	kinds := []domain.ErrorKind{
		domain.ErrorKindCancelled,
		domain.ErrorKindTimeout,
		domain.ErrorKindGitUnavailable,
		domain.ErrorKindOutputLimit,
		domain.ErrorKindNotRepository,
		domain.ErrorKindUnsupportedRepository,
		domain.ErrorKindMalformedOutput,
		domain.ErrorKindCommandFailed,
	}
	for _, kind := range kinds {
		for _, ref := range []string{headRef, baseRef} {
			t.Run(string(kind)+"/"+ref, func(t *testing.T) {
				t.Parallel()
				sourceErr := &source.Error{Kind: kind, Op: opGitRevParse, Detail: "infrastructure failure"}
				got := classifyResolveError(ref, sourceErr)
				want := kind
				if kind == domain.ErrorKindOutputLimit {
					want = domain.ErrorKindCaptureLimit
				}
				op := requireSnapshotErrorKind(t, got, want)
				if op != opGitRevParse {
					t.Fatalf("Op = %q, want %q", op, opGitRevParse)
				}
				if !errors.Is(got, sourceErr) {
					t.Fatal("classified error no longer wraps the source failure")
				}
			})
		}
	}

	for _, tc := range []struct {
		name string
		err  error
		want domain.ErrorKind
	}{
		{name: "direct cancellation", err: context.Canceled, want: domain.ErrorKindCancelled},
		{name: "direct deadline", err: context.DeadlineExceeded, want: domain.ErrorKindTimeout},
		{name: "existing snapshot failure", err: &Error{Kind: domain.ErrorKindMalformedOutput, Op: opGitRevParse, Detail: "invalid commit hash"}, want: domain.ErrorKindMalformedOutput},
		{name: "non-source failure", err: errors.New("invalid input"), want: domain.ErrorKindInvalidBase},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := classifyResolveError(baseRef, tc.err)
			requireSnapshotErrorKind(t, got, tc.want)
			if !errors.Is(got, tc.err) {
				t.Fatal("classified error no longer wraps the input failure")
			}
		})
	}
}

func TestClassifyResolveErrorRequiresResolutionEvidence(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		ref    string
		detail string
		want   domain.ErrorKind
	}{
		{name: "unborn HEAD", ref: headRef, detail: "git command failed with exit code 128: fatal: Needed a single revision", want: domain.ErrorKindEmptyRepository},
		{name: "unknown HEAD revision", ref: headRef, detail: "fatal: ambiguous argument 'HEAD^{commit}': unknown revision or path not in the working tree", want: domain.ErrorKindEmptyRepository},
		{name: "unknown base", ref: baseRef, detail: "git command failed with exit code 128: fatal: Needed a single revision", want: domain.ErrorKindBaseNotFound},
		{name: "ambiguous base revision", ref: baseRef, detail: "fatal: ambiguous argument 'base^{commit}': unknown revision", want: domain.ErrorKindBaseNotFound},
		{name: "unrelated HEAD command failure", ref: headRef, detail: "git command failed with exit code 1: daemon unavailable", want: domain.ErrorKindCommandFailed},
		{name: "unrelated base command failure", ref: baseRef, detail: "git command failed with exit code 1: daemon unavailable", want: domain.ErrorKindCommandFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sourceErr := &source.Error{Kind: domain.ErrorKindCommandFailed, Op: opGitRevParse, Detail: tc.detail}
			got := classifyResolveError(tc.ref, sourceErr)
			requireSnapshotErrorKind(t, got, tc.want)
			if !errors.Is(got, sourceErr) {
				t.Fatal("classified error no longer wraps the source failure")
			}
		})
	}
}

func TestWrapSourceErrorPreservesSnapshotError(t *testing.T) {
	t.Parallel()

	original := &Error{Kind: domain.ErrorKindMalformedOutput, Op: opGitRevParse, Detail: "invalid commit hash"}
	got := wrapSourceError(opGitRevParse, original)
	if !errors.Is(got, original) {
		t.Fatalf("wrapSourceError replaced an existing snapshot error: %T %v", got, got)
	}
}

func TestIsWithin(t *testing.T) {
	t.Parallel()

	inside, err := isWithin(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatalf("isWithin: %v", err)
	}
	if inside {
		t.Fatalf("distinct temp dirs reported as within")
	}
}
