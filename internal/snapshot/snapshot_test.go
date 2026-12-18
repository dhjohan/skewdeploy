package snapshot

import (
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
