package diffgate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/source"
)

const spacedMigration = "db/migrations/001 add users.sql"

func requireGateGit(t *testing.T) {
	t.Helper()
	_, err := source.RunGit(context.Background(), source.Request{
		Dir:  t.TempDir(),
		Args: []string{"--version"},
	})
	if err == nil {
		return
	}
	var sourceErr *source.Error
	if errors.As(err, &sourceErr) && sourceErr.Kind == domain.ErrorKindGitUnavailable {
		t.Skip("git executable is required for this integration fixture")
	}
	t.Fatalf("check git executable: %v", err)
}

func runGateGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	_, err := source.RunGit(context.Background(), source.Request{
		Dir:  dir,
		Args: args,
		Env: map[string]string{
			"GIT_CONFIG_NOSYSTEM": "1",
			"GIT_CONFIG_GLOBAL":   os.DevNull,
			"HOME":                dir,
			"GIT_AUTHOR_NAME":     "Skewdeploy Test",
			"GIT_AUTHOR_EMAIL":    "skewdeploy-test@example.invalid",
			"GIT_COMMITTER_NAME":  "Skewdeploy Test",
			"GIT_COMMITTER_EMAIL": "skewdeploy-test@example.invalid",
		},
	})
	if err != nil {
		t.Fatalf("git %s failed: %v", strings.Join(args, " "), err)
	}
}

func writeGateFixture(t *testing.T, dir, repoPath, content string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(repoPath))
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("create fixture directory: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
}

func commitGateFixture(t *testing.T, dir, repoPath string) {
	t.Helper()
	runGateGit(t, dir, "add", "--", repoPath)
	runGateGit(t, dir, "commit", "-qm", "add fixture")
}

func initGateRepo(t *testing.T) string {
	t.Helper()
	requireGateGit(t)
	dir := t.TempDir()
	runGateGit(t, dir, "init", "-q", "-b", "main")
	writeGateFixture(t, dir, "README.md", "# fixture\n")
	commitGateFixture(t, dir, "README.md")
	return dir
}

func TestEvaluateWithGitRequiresRunForSpacedSchemaPaths(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, dir string)
		want  []string
	}{
		{
			name: "untracked schema path",
			setup: func(t *testing.T, dir string) {
				writeGateFixture(t, dir, spacedMigration, "CREATE TABLE users(id bigint);\n")
			},
			want: []string{spacedMigration},
		},
		{
			name: "modified tracked schema path",
			setup: func(t *testing.T, dir string) {
				writeGateFixture(t, dir, spacedMigration, "CREATE TABLE users(id bigint);\n")
				commitGateFixture(t, dir, spacedMigration)
				writeGateFixture(t, dir, spacedMigration, "CREATE TABLE users(id bigint, name text);\n")
			},
			want: []string{spacedMigration},
		},
		{
			name: "renamed schema path",
			setup: func(t *testing.T, dir string) {
				writeGateFixture(t, dir, spacedMigration, "CREATE TABLE users(id bigint);\n")
				commitGateFixture(t, dir, spacedMigration)
				const renamed = "db/migrations/002 add users.sql"
				runGateGit(t, dir, "mv", "--", spacedMigration, renamed)
			},
			want: []string{spacedMigration, "db/migrations/002 add users.sql"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := initGateRepo(t)
			tc.setup(t, dir)

			report, err := NewEvaluator(source.NewGitClient()).Evaluate(context.Background(), dir)
			if err != nil {
				t.Fatalf("Evaluate returned error: %v", err)
			}
			if report.Status != domain.GateStatusRunRequired {
				t.Fatalf("Status = %q, want %q; report = %+v", report.Status, domain.GateStatusRunRequired, report)
			}
			if strings.Join(report.ChangedSchemaPaths, "\n") != strings.Join(tc.want, "\n") {
				t.Fatalf("ChangedSchemaPaths = %q, want %q", report.ChangedSchemaPaths, tc.want)
			}
		})
	}
}
