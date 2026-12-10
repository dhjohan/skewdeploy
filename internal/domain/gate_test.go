package domain

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestGateReportsNeverContainCompatibilityVerdict(t *testing.T) {
	t.Parallel()

	reports := []GateReport{
		NewRunRequiredReport([]string{"db/migrations/001_init.sql"}, false),
		NewSkippedReport(),
		NewErrorReport(ErrorKindNotRepository, "not a git repository"),
		NewCancelledReport(),
	}

	for _, report := range reports {
		encoded, err := json.Marshal(report)
		if err != nil {
			t.Fatalf("marshal report: %v", err)
		}
		text := string(encoded)
		for _, forbidden := range []string{`"PASS"`, `"verdict"`, `"FAIL_FORWARD_SKEW"`, `"FAIL_BACKWARD_SKEW"`} {
			if strings.Contains(text, forbidden) {
				t.Fatalf("report contains forbidden field/value %q: %s", forbidden, text)
			}
		}
		if report.SchemaVersion != GateSchemaVersion {
			t.Fatalf("schema version = %q, want %q", report.SchemaVersion, GateSchemaVersion)
		}
		if report.ChangedSchemaPaths == nil {
			t.Fatalf("ChangedSchemaPaths must be non-nil for stable JSON output")
		}
	}
}

func TestNormalizeRepoPath(t *testing.T) {
	t.Parallel()

	valid := []string{
		"README.md",
		"db/migrations/004_add_users.sql",
		"schema with spaces/migration.sql",
		"migrations/ünïcode.sql",
	}
	for _, path := range valid {
		if _, err := NormalizeRepoPath(path); err != nil {
			t.Fatalf("NormalizeRepoPath(%q) returned error: %v", path, err)
		}
	}

	invalid := []string{
		"",
		"/abs/path.sql",
		`C:\repo\migration.sql`,
		"db/../secret.sql",
		"db//migration.sql",
		"./migration.sql",
		"migration\n.sql",
		"migration\x7f.sql",
		strings.Repeat("a", MaxRepoPathLen+1),
	}
	for _, path := range invalid {
		if _, err := NormalizeRepoPath(path); err == nil {
			t.Fatalf("NormalizeRepoPath(%q) unexpectedly succeeded", path)
		}
	}
}
