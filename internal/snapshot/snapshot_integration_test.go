package snapshot

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

func requireGitExecutable(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git executable is required for this integration fixture")
	}
}

func runSnapshotGit(t *testing.T, dir string, args ...string) string {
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

func runSnapshotGitExpectFail(t *testing.T, dir string, args ...string) string {
	t.Helper()
	fullArgs := make([]string, 0, len(args)+3)
	fullArgs = append(fullArgs, "--no-optional-locks", "-C", dir)
	fullArgs = append(fullArgs, args...)
	cmd := exec.CommandContext(context.Background(), "git")
	cmd.Args = append(cmd.Args, fullArgs...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "HOME="+t.TempDir())
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("git %s unexpectedly succeeded: %s", strings.Join(args, " "), out)
	}
	return string(out)
}

func writeSnapshotFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func initSnapshotRepo(t *testing.T) string {
	t.Helper()
	return initSnapshotRepoWithEnv(t, true)
}

func initCleanSnapshotRepo(t *testing.T) string {
	t.Helper()
	return initSnapshotRepoWithEnv(t, false)
}

func initSnapshotRepoWithEnv(t *testing.T, includeEnv bool) string {
	t.Helper()
	requireGitExecutable(t)
	dir := t.TempDir()
	runSnapshotGit(t, dir, "init", "-q", "-b", "main")
	writeSnapshotFile(t, dir, "README.md", "# fixture\n")
	writeSnapshotFile(t, dir, ".gitignore", "ignored.sql\n")
	writeSnapshotFile(t, dir, "db/migrations/001_init.sql", "CREATE TABLE base(id int);\n")
	runSnapshotGit(t, dir, "add", ".")
	if includeEnv {
		writeSnapshotFile(t, dir, ".env", "placeholder\n")
		runSnapshotGit(t, dir, "add", "-f", ".env")
	}
	runSnapshotGit(t, dir, "-c", "user.name=Skewdeploy Test", "-c", "user.email=skewdeploy-test@example.invalid", "commit", "-qm", "init")
	return dir
}

func snapshotRepoState(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString(runSnapshotGit(t, dir, "rev-parse", "--verify", headRef))
	b.WriteString(runSnapshotGit(t, dir, "hash-object", "--no-filters", "--", ".git/index"))
	b.WriteString(runSnapshotGit(t, dir, "count-objects", "-v"))
	b.WriteString(runSnapshotGit(t, dir, "status", "--porcelain=v2", "--untracked-files=all", "-z"))
	return b.String()
}

func readSnapshotFile(t *testing.T, root, rel string) string {
	t.Helper()
	opened, err := os.OpenRoot(root)
	if err != nil {
		t.Fatalf("open snapshot root: %v", err)
	}
	defer func() {
		_ = opened.Close()
	}()
	data, err := opened.ReadFile(filepath.ToSlash(rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(data)
}

func TestCaptureDirtySnapshotIsIsolated(t *testing.T) {
	requireGitExecutable(t)
	repo := initSnapshotRepo(t)

	writeSnapshotFile(t, repo, "README.md", "# changed\n")
	writeSnapshotFile(t, repo, "db/migrations/001_init.sql", "CREATE TABLE base(id bigint);\n")
	writeSnapshotFile(t, repo, "db/migrations/002_new.sql", "CREATE TABLE extra(id int);\n")
	writeSnapshotFile(t, repo, ".env.local", "placeholder\n")
	writeSnapshotFile(t, repo, "ignored.sql", "SELECT 1;\n")

	before := snapshotRepoState(t, repo)
	out := t.TempDir()
	snap, err := Capture(context.Background(), Options{RepoDir: repo, BaseRef: headRef, OutParent: out})
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	report := snap.Report()
	root := filepath.Join(out, report.SnapshotID)

	baseTree := strings.TrimSpace(runSnapshotGit(t, repo, "rev-parse", "HEAD^{tree}"))
	if report.HeadTree == baseTree {
		t.Fatalf("dirty capture headTree equals committed tree: %s", report.HeadTree)
	}
	if report.BaseFiles != 3 {
		t.Fatalf("BaseFiles = %d, want 3 (credential excluded)", report.BaseFiles)
	}
	if report.HeadFiles != 4 {
		t.Fatalf("HeadFiles = %d, want 4", report.HeadFiles)
	}
	if report.ExcludedFiles != 2 {
		t.Fatalf("ExcludedFiles = %d, want 2", report.ExcludedFiles)
	}

	if got := readSnapshotFile(t, root, "wt-base/README.md"); got != "# fixture\n" {
		t.Fatalf("wt-base README = %q", got)
	}
	if got := readSnapshotFile(t, root, "wt-head/README.md"); got != "# changed\n" {
		t.Fatalf("wt-head README = %q", got)
	}
	if got := readSnapshotFile(t, root, "wt-head/db/migrations/001_init.sql"); got != "CREATE TABLE base(id bigint);\n" {
		t.Fatalf("wt-head migration = %q", got)
	}
	if got := readSnapshotFile(t, root, "wt-head/db/migrations/002_new.sql"); got != "CREATE TABLE extra(id int);\n" {
		t.Fatalf("wt-head new migration = %q", got)
	}
	for _, forbidden := range []string{"wt-base/.env", "wt-head/.env", "wt-head/.env.local", "wt-head/ignored.sql"} {
		if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(forbidden))); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("forbidden snapshot file exists: %s (err=%v)", forbidden, err)
		}
	}

	manifestRoot, err := os.OpenRoot(root)
	if err != nil {
		t.Fatalf("open snapshot root for manifest: %v", err)
	}
	manifest, err := manifestRoot.ReadFile("manifest.json")
	_ = manifestRoot.Close()
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	if strings.Contains(string(manifest), out) {
		t.Fatalf("manifest contains host output path")
	}

	if after := snapshotRepoState(t, repo); before != after {
		t.Fatalf("original repository state changed\nbefore:\n%s\nafter:\n%s", before, after)
	}
	runSnapshotGitExpectFail(t, repo, "cat-file", "-e", report.HeadTree)

	if err := snap.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("snapshot root still exists after Close: %v", err)
	}
}

func TestCaptureCleanSnapshotMatchesHeadTree(t *testing.T) {
	requireGitExecutable(t)
	repo := initCleanSnapshotRepo(t)
	out := t.TempDir()
	snap, err := Capture(context.Background(), Options{RepoDir: repo, BaseRef: headRef, OutParent: out})
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	defer func() {
		if err := snap.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()
	report := snap.Report()
	headTree := strings.TrimSpace(runSnapshotGit(t, repo, "rev-parse", "HEAD^{tree}"))
	if report.HeadTree != headTree {
		t.Fatalf("HeadTree = %s, want %s", report.HeadTree, headTree)
	}
	if report.BaseFiles != report.HeadFiles {
		t.Fatalf("BaseFiles=%d HeadFiles=%d", report.BaseFiles, report.HeadFiles)
	}
}

func TestCaptureRedactsCredentialShapedBaseRefInPublicArtifacts(t *testing.T) {
	requireGitExecutable(t)
	repo := initSnapshotRepo(t)
	marker := "snapshot-ref-test-credential"
	baseRef := "password=" + marker
	runSnapshotGit(t, repo, "branch", baseRef, headRef)

	out := t.TempDir()
	snap, err := Capture(context.Background(), Options{RepoDir: repo, BaseRef: baseRef, OutParent: out})
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	defer func() {
		if err := snap.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	report := snap.Report()
	if strings.Contains(report.BaseRef, marker) || !strings.Contains(report.BaseRef, "[REDACTED]") {
		t.Fatalf("public BaseRef = %q, want redacted value", report.BaseRef)
	}
	root := filepath.Join(out, report.SnapshotID)
	manifest := readSnapshotFile(t, root, "manifest.json")
	if strings.Contains(manifest, marker) {
		t.Fatalf("manifest leaked credential-shaped base ref: %s", manifest)
	}
	if !strings.Contains(manifest, "[REDACTED]") {
		t.Fatalf("manifest does not contain the redaction placeholder: %s", manifest)
	}
}

func TestCaptureRejectsInvalidBaseAndInsideRepoOut(t *testing.T) {
	requireGitExecutable(t)
	repo := initSnapshotRepo(t)
	out := t.TempDir()

	_, err := Capture(context.Background(), Options{RepoDir: repo, BaseRef: "does-not-exist", OutParent: out})
	var snapErr *Error
	if !errors.As(err, &snapErr) || snapErr.Kind != domain.ErrorKindBaseNotFound {
		t.Fatalf("invalid base err = %v, want BASE_NOT_FOUND", err)
	}
	if entries, _ := os.ReadDir(out); len(entries) != 0 {
		t.Fatalf("invalid base left snapshot output: %v", entries)
	}

	_, err = Capture(context.Background(), Options{RepoDir: repo, BaseRef: headRef, OutParent: repo})
	if !errors.As(err, &snapErr) || snapErr.Kind != domain.ErrorKindPathEscape {
		t.Fatalf("inside-repo out err = %v, want PATH_ESCAPE", err)
	}
}

func TestCaptureClassifiesUnbornHEAD(t *testing.T) {
	requireGitExecutable(t)
	repo := t.TempDir()
	runSnapshotGit(t, repo, "init", "-q", "-b", "main")

	_, err := Capture(context.Background(), Options{RepoDir: repo, BaseRef: headRef, OutParent: t.TempDir()})
	requireSnapshotErrorKind(t, err, domain.ErrorKindEmptyRepository)
}

func TestSnapshotOperationsPreserveDeadline(t *testing.T) {
	requireGitExecutable(t)
	repo := initSnapshotRepo(t)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	_, err := Capture(ctx, Options{RepoDir: repo, BaseRef: headRef, OutParent: t.TempDir()})
	requireSnapshotErrorKind(t, err, domain.ErrorKindTimeout)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Capture error = %v, want wrapped deadline", err)
	}

	_, err = mergeBase(ctx, repo, headRef, headRef)
	requireSnapshotErrorKind(t, err, domain.ErrorKindTimeout)

	_, _, err = resolveGitPaths(ctx, repo)
	requireSnapshotErrorKind(t, err, domain.ErrorKindTimeout)

	_, err = captureRepoState(ctx, repo, filepath.Join(repo, ".git", "index"))
	requireSnapshotErrorKind(t, err, domain.ErrorKindTimeout)
}

func TestSnapshotOperationsPreserveMissingGit(t *testing.T) {
	requireGitExecutable(t)
	repo := initSnapshotRepo(t)
	t.Setenv("PATH", t.TempDir())

	_, err := Capture(context.Background(), Options{RepoDir: repo, BaseRef: headRef, OutParent: t.TempDir()})
	requireSnapshotErrorKind(t, err, domain.ErrorKindGitUnavailable)

	_, err = mergeBase(context.Background(), repo, headRef, headRef)
	requireSnapshotErrorKind(t, err, domain.ErrorKindGitUnavailable)

	_, _, err = resolveGitPaths(context.Background(), repo)
	requireSnapshotErrorKind(t, err, domain.ErrorKindGitUnavailable)

	_, err = captureRepoState(context.Background(), repo, filepath.Join(repo, ".git", "index"))
	requireSnapshotErrorKind(t, err, domain.ErrorKindGitUnavailable)
}

func TestCaptureRepoStatePreservesIndexCommandFailure(t *testing.T) {
	requireGitExecutable(t)
	repo := initSnapshotRepo(t)
	missingIndex := filepath.Join(repo, "missing-index")

	_, err := captureRepoState(context.Background(), repo, missingIndex)
	requireSnapshotErrorKind(t, err, domain.ErrorKindCommandFailed)
}

func TestCaptureLimitCleansUpRoot(t *testing.T) {
	requireGitExecutable(t)
	repo := initSnapshotRepo(t)
	writeSnapshotFile(t, repo, "big.sql", strings.Repeat("x", 64))
	runSnapshotGit(t, repo, "add", "big.sql")
	runSnapshotGit(t, repo, "-c", "user.name=Skewdeploy Test", "-c", "user.email=skewdeploy-test@example.invalid", "commit", "-qm", "big")

	out := t.TempDir()
	_, err := capture(context.Background(), Options{
		RepoDir:   repo,
		BaseRef:   headRef,
		OutParent: out,
	}, captureLimits{
		maxFiles:      defaultMaxFiles,
		maxFileBytes:  16,
		maxTotalBytes: 16,
	})
	var snapErr *Error
	if !errors.As(err, &snapErr) || snapErr.Kind != domain.ErrorKindCaptureLimit {
		t.Fatalf("limit err = %v, want CAPTURE_LIMIT", err)
	}
	if entries, _ := os.ReadDir(out); len(entries) != 0 {
		t.Fatalf("failed capture left snapshot root: %v", entries)
	}
}
