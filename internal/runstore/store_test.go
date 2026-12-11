package runstore

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// goosWindows is the runtime.GOOS value for Windows, where POSIX mode bits do
// not apply and unprivileged symlink creation is not guaranteed.
const goosWindows = "windows"

func TestValidateStateRootTable(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatalf("MkdirAll(repo) = %v, want nil", err)
	}
	state := filepath.Join(base, "state")

	cases := []struct {
		name        string
		stateRoot   string
		repoRoot    string
		wantErrKind domain.ErrorKind
	}{
		{"same directory rejected", repo, repo, domain.ErrorKindPathEscape},
		{"beneath repo rejected", filepath.Join(repo, "state"), repo, domain.ErrorKindPathEscape},
		{"deeply beneath repo rejected", filepath.Join(repo, "a", "b", "c"), repo, domain.ErrorKindPathEscape},
		{"state root is .git rejected", filepath.Join(repo, ".git"), repo, domain.ErrorKindPathEscape},
		{"outside sibling allowed", state, repo, ""},
		{"parent of repo allowed", base, repo, ""},
		{"grandparent of repo allowed", filepath.Dir(base), repo, ""},
		{"empty state root rejected", "", repo, domain.ErrorKindPathEscape},
		{"empty repo root rejected", state, "", domain.ErrorKindPathEscape},
		{"whitespace state root rejected", "   ", repo, domain.ErrorKindPathEscape},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateStateRoot(tc.stateRoot, tc.repoRoot)
			if tc.wantErrKind == "" {
				if err != nil {
					t.Fatalf("ValidateStateRoot(%q, %q) = %v, want nil", tc.stateRoot, tc.repoRoot, err)
				}
				return
			}
			requireKind(t, err, tc.wantErrKind)
		})
	}
}

func TestValidateStateRootRejectsSymlinkResolvedBeneathRepo(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == goosWindows {
		// Creating a symlink on Windows requires the SeCreateSymbolicLink
		// privilege, which CI runners do not always grant, so this
		// environment-specific subtest is skipped there. The lexical
		// beneath-repo cases in TestValidateStateRootTable cover the rule on
		// every platform.
		t.Skip("symlink creation on Windows requires privileges not guaranteed in CI")
	}

	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatalf("MkdirAll(repo) = %v, want nil", err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(repo, link); err != nil {
		t.Fatalf("Symlink = %v, want nil", err)
	}
	// The state root only looks outside the repo lexically; after symlink
	// resolution it is beneath the repo and must be rejected.
	requireKind(t, ValidateStateRoot(filepath.Join(link, "state"), repo), domain.ErrorKindPathEscape)

	// Control: a symlink that resolves outside the repo is allowed.
	other := filepath.Join(base, "other")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatalf("MkdirAll(other) = %v, want nil", err)
	}
	link2 := filepath.Join(base, "link2")
	if err := os.Symlink(other, link2); err != nil {
		t.Fatalf("Symlink = %v, want nil", err)
	}
	if err := ValidateStateRoot(filepath.Join(link2, "state"), repo); err != nil {
		t.Fatalf("ValidateStateRoot via outside symlink = %v, want nil", err)
	}
}

func TestOpenRejectsExistingRegularFile(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	file := filepath.Join(base, "state")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile = %v, want nil", err)
	}
	_, err := Open(file, Options{})
	requireKind(t, err, domain.ErrorKindPathEscape)
}

func TestOpenRejectsStateRootInsideRepo(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatalf("MkdirAll(repo) = %v, want nil", err)
	}
	_, err := Open(filepath.Join(repo, "state"), Options{RepoDir: repo})
	requireKind(t, err, domain.ErrorKindPathEscape)

	// A state root outside the repo with RepoDir set opens fine.
	s, err := Open(filepath.Join(base, "state"), Options{RepoDir: repo})
	if err != nil {
		t.Fatalf("Open(outside) = %v, want nil", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}
}

func TestOpenRejectsEmptyRoot(t *testing.T) {
	t.Parallel()
	_, err := Open("", Options{})
	requireKind(t, err, domain.ErrorKindPathEscape)
}

func TestOpenCreatesRootAndRunsDir(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	root := filepath.Join(base, "deep", "state")
	s, err := Open(root, Options{})
	if err != nil {
		t.Fatalf("Open = %v, want nil", err)
	}
	defer func() { _ = s.Close() }()
	for _, rel := range []string{".", "runs"} {
		info, err := os.Stat(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("Stat(%q) = %v, want nil", rel, err)
		}
		if !info.IsDir() {
			t.Fatalf("%q is not a directory", rel)
		}
	}
}

func TestSymlinkedRunDirRejected(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == goosWindows {
		// Symlink creation needs privileges not guaranteed on Windows CI; see
		// TestValidateStateRootRejectsSymlinkResolvedBeneathRepo.
		t.Skip("symlink creation on Windows requires privileges not guaranteed in CI")
	}

	s, root := newTestStore(t, Options{})
	id := testRunID
	target := filepath.Join(root, "elsewhere")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatalf("MkdirAll = %v, want nil", err)
	}
	if err := os.Symlink(target, runDirOnDisk(root, id)); err != nil {
		t.Fatalf("Symlink = %v, want nil", err)
	}

	_, err := s.ReadRecord(id)
	requireKind(t, err, domain.ErrorKindPathEscape)

	err = s.WriteRecord(id, testRecord(t, id))
	requireKind(t, err, domain.ErrorKindPathEscape)

	err = s.AppendEvent(id, testEvent(1))
	requireKind(t, err, domain.ErrorKindPathEscape)

	_, err = s.ReadEvents(id)
	requireKind(t, err, domain.ErrorKindPathEscape)
}

func TestPermissions(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	id := testRunID
	if err := s.WriteRecord(id, testRecord(t, id)); err != nil {
		t.Fatalf("WriteRecord = %v, want nil", err)
	}
	if err := s.AppendEvent(id, testEvent(1)); err != nil {
		t.Fatalf("AppendEvent = %v, want nil", err)
	}
	lock, err := s.WithLock(context.Background(), id)
	if err != nil {
		t.Fatalf("WithLock = %v, want nil", err)
	}

	if runtime.GOOS == goosWindows {
		// Windows ACLs do not map to POSIX mode bits, so on Windows only the
		// success of the calls above is asserted.
		if err := lock.Unlock(); err != nil {
			t.Fatalf("Unlock = %v, want nil", err)
		}
		return
	}

	want := []struct {
		path string
		mode os.FileMode
	}{
		{root, 0o700},
		{filepath.Join(root, "runs"), 0o700},
		{runDirOnDisk(root, id), 0o700},
		{filepath.Join(runDirOnDisk(root, id), recordFileName), 0o600},
		{filepath.Join(runDirOnDisk(root, id), eventsFileName), 0o600},
		{filepath.Join(runDirOnDisk(root, id), lockDirName), 0o700},
	}
	for _, w := range want {
		info, err := os.Stat(w.path)
		if err != nil {
			t.Fatalf("Stat(%q) = %v, want nil", w.path, err)
		}
		if info.Mode().Perm() != w.mode {
			t.Fatalf("mode of %q = %o, want %o", w.path, info.Mode().Perm(), w.mode)
		}
	}
	if err := lock.Unlock(); err != nil {
		t.Fatalf("Unlock = %v, want nil", err)
	}
}
