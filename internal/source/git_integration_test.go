package source

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

const fixtureMigration = "db/migrations/001_init.sql"

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git executable is required for this integration fixture")
	}
}

func runGitFixture(t *testing.T, dir string, args ...string) string {
	t.Helper()
	fullArgs := make([]string, 0, len(args)+3)
	fullArgs = append(fullArgs, "--no-optional-locks", "-C", dir)
	fullArgs = append(fullArgs, args...)
	cmd := exec.CommandContext(context.Background(), "git")
	cmd.Args = append(cmd.Args, fullArgs...)
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"HOME="+t.TempDir(),
		"GIT_AUTHOR_NAME=Skewdeploy Test",
		"GIT_AUTHOR_EMAIL=skewdeploy-test@example.invalid",
		"GIT_COMMITTER_NAME=Skewdeploy Test",
		"GIT_COMMITTER_EMAIL=skewdeploy-test@example.invalid",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func initRepo(t *testing.T) string {
	t.Helper()
	requireGit(t)
	dir := t.TempDir()
	runGitFixture(t, dir, "init", "-q", "-b", "main")
	writeFixtureFile(t, dir, "README.md", "# fixture\n")
	writeFixtureFile(t, dir, ".gitignore", "ignored.sql\n")
	runGitFixture(t, dir, "add", ".")
	runGitFixture(t, dir, "-c", "user.name=Skewdeploy Test", "-c", "user.email=skewdeploy-test@example.invalid", "commit", "-qm", "init")
	return dir
}

func writeFixtureFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func commitFixtureAll(t *testing.T, dir, message string) {
	t.Helper()
	runGitFixture(t, dir, "add", ".")
	runGitFixture(t, dir, "-c", "user.name=Skewdeploy Test", "-c", "user.email=skewdeploy-test@example.invalid", "commit", "-qm", message)
}

func splitNUL(s string) []string {
	parts := strings.Split(strings.TrimRight(s, "\x00"), "\x00")
	if len(parts) == 1 && parts[0] == "" {
		return nil
	}
	return parts
}

func snapshotRepoState(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString(runGitFixture(t, dir, "rev-parse", "--verify", "HEAD"))
	b.WriteString(runGitFixture(t, dir, "for-each-ref", "--format=%(refname) %(objectname)"))
	b.WriteString(runGitFixture(t, dir, "worktree", "list", "--porcelain"))
	b.WriteString(runGitFixture(t, dir, "hash-object", "--no-filters", "--", ".git/index"))
	b.WriteString(runGitFixture(t, dir, "ls-files", "-s", "-z"))
	untracked := splitNUL(runGitFixture(t, dir, "ls-files", "--others", "--exclude-standard", "-z"))
	for _, path := range untracked {
		b.WriteString(path)
		b.WriteString(": ")
		b.WriteString(runGitFixture(t, dir, "hash-object", "--no-filters", "--", path))
	}
	return b.String()
}

// TestGitClientRepoRootFromSubdirectoryIsRepoRoot is the falsification for the
// containment fix: the work-tree root must be the same whether the probe starts
// at the repository or at a nested subdirectory, and it must not be the start
// directory itself. The pre-fix containment check used the process working
// directory, so running from a subdirectory misplaced the boundary.
func TestGitClientRepoRootFromSubdirectoryIsRepoRoot(t *testing.T) {
	requireGit(t)
	repo := initRepo(t)
	sub := filepath.Join(repo, "deep", "nested")
	if err := os.MkdirAll(sub, 0o750); err != nil {
		t.Fatalf("MkdirAll(sub) = %v, want nil", err)
	}

	client := NewGitClient()
	fromRoot, err := client.RepoRoot(context.Background(), repo)
	if err != nil {
		t.Fatalf("RepoRoot(repo) = %v, want nil", err)
	}
	fromSub, err := client.RepoRoot(context.Background(), sub)
	if err != nil {
		t.Fatalf("RepoRoot(sub) = %v, want nil", err)
	}

	// The root is identical no matter which subdirectory the probe starts from.
	if filepath.Clean(fromRoot) != filepath.Clean(fromSub) {
		t.Fatalf("RepoRoot differs by start directory: root=%q sub=%q", fromRoot, fromSub)
	}
	// The boundary is the repository, not the directory the process was started
	// in (the pre-fix behaviour used the working directory itself).
	if filepath.Clean(fromSub) == filepath.Clean(sub) {
		t.Fatalf("RepoRoot(sub) = %q, want the repository root, not the subdirectory", fromSub)
	}
	// And it is a proper ancestor of the subdirectory.
	rel, rerr := filepath.Rel(fromSub, sub)
	if rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		t.Fatalf("RepoRoot(sub) = %q is not an ancestor of %q (rel=%q err=%v)", fromSub, sub, rel, rerr)
	}
}

func TestGitClientIntegrationFixturesDoNotMutateRepository(t *testing.T) {
	requireGit(t)

	cases := []struct {
		name  string
		setup func(t *testing.T, dir string)
		want  []string
	}{
		{
			name:  "clean repository",
			setup: func(t *testing.T, dir string) {},
			want:  nil,
		},
		{
			name: "documentation-only change",
			setup: func(t *testing.T, dir string) {
				writeFixtureFile(t, dir, "README.md", "# changed\n")
			},
			want: []string{"README.md"},
		},
		{
			name: "untracked migration",
			setup: func(t *testing.T, dir string) {
				writeFixtureFile(t, dir, fixtureMigration, "CREATE TABLE t(id int);\n")
			},
			want: []string{fixtureMigration},
		},
		{
			name: "modified tracked migration",
			setup: func(t *testing.T, dir string) {
				writeFixtureFile(t, dir, fixtureMigration, "CREATE TABLE t(id int);\n")
				commitFixtureAll(t, dir, "add migration")
				writeFixtureFile(t, dir, fixtureMigration, "CREATE TABLE t(id bigint);\n")
			},
			want: []string{fixtureMigration},
		},
		{
			name: "deleted migration",
			setup: func(t *testing.T, dir string) {
				writeFixtureFile(t, dir, fixtureMigration, "CREATE TABLE t(id int);\n")
				commitFixtureAll(t, dir, "add migration")
				if err := os.Remove(filepath.Join(dir, "db", "migrations", "001_init.sql")); err != nil {
					t.Fatalf("remove migration: %v", err)
				}
			},
			want: []string{fixtureMigration},
		},
		{
			name: "renamed migration keeps both sides",
			setup: func(t *testing.T, dir string) {
				writeFixtureFile(t, dir, fixtureMigration, "CREATE TABLE t(id int);\n")
				commitFixtureAll(t, dir, "add migration")
				runGitFixture(t, dir, "mv", fixtureMigration, "db/migrations/002_renamed.sql")
			},
			want: []string{"db/migrations/002_renamed.sql", fixtureMigration},
		},
		{
			name: "ignored sql is not evaluated",
			setup: func(t *testing.T, dir string) {
				writeFixtureFile(t, dir, "ignored.sql", "SELECT 1;\n")
			},
			want: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := initRepo(t)
			tc.setup(t, dir)

			before := snapshotRepoState(t, dir)
			result, err := NewGitClient().Status(context.Background(), dir)
			if err != nil {
				t.Fatalf("Status returned error: %v", err)
			}
			after := snapshotRepoState(t, dir)

			if before != after {
				t.Fatalf("repository state changed during read-only status\nbefore:\n%s\nafter:\n%s", before, after)
			}
			got := strings.Join(result.Paths, "\n")
			want := strings.Join(tc.want, "\n")
			if got != want {
				t.Fatalf("Paths = %q, want %q", got, want)
			}
		})
	}
}

func TestGitClientIntegrationUnsupportedAndNotRepository(t *testing.T) {
	requireGit(t)

	submoduleDir := initRepo(t)
	writeFixtureFile(t, submoduleDir, ".gitmodules", "[submodule \"x\"]\n\tpath = x\n")
	runGitFixture(t, submoduleDir, "add", ".gitmodules")
	_, err := NewGitClient().Status(context.Background(), submoduleDir)
	var sourceErr *Error
	if !errors.As(err, &sourceErr) || sourceErr.Kind != domain.ErrorKindUnsupportedRepository {
		t.Fatalf("submodule error = %v, want %q", err, domain.ErrorKindUnsupportedRepository)
	}

	// A real bare repository is the falsification for the classification fix:
	// with --show-toplevel in the probe, git failed the whole command with
	// exit 128 and a bare repo was misclassified as a generic command failure.
	// The two boolean flags answer "true/false" with exit 0, so the intended
	// UNSUPPORTED_REPOSITORY kind is what a bare repo must get.
	bareDir := t.TempDir()
	runGitFixture(t, bareDir, "init", "--bare", "-q")
	_, err = NewGitClient().Status(context.Background(), bareDir)
	if !errors.As(err, &sourceErr) || sourceErr.Kind != domain.ErrorKindUnsupportedRepository {
		t.Fatalf("bare repo error = %v, want %q", err, domain.ErrorKindUnsupportedRepository)
	}

	notRepo := t.TempDir()
	_, err = NewGitClient().Status(context.Background(), notRepo)
	if !errors.As(err, &sourceErr) || sourceErr.Kind != domain.ErrorKindNotRepository {
		t.Fatalf("non-repo error = %v, want %q", err, domain.ErrorKindNotRepository)
	}
}
