package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/run"
)

// This file is M1's command-boundary path-escape gate: every run subcommand
// must reject a run id that could escape the state root, and the state root
// must stay outside the working-directory repository, before anything is
// written anywhere.

// escapeRunIDs are run ids that must be rejected as INVALID_RUN_ID, never
// used as paths.
var escapeRunIDs = []string{"../escape", "/abs/escape", "run-0001/../../escape"}

// TestRunSubcommandsRejectEscapeRunIDs runs every run-id-taking subcommand
// with escape-shaped ids: classified rejection, empty stdout, and nothing
// created outside the state root.
func TestRunSubcommandsRejectEscapeRunIDs(t *testing.T) {
	for _, sub := range []string{subCreate, subInspect, subClose, subReconcile} {
		for _, id := range escapeRunIDs {
			root := t.TempDir()
			guardRunStateCleanup(t, root)
			args := []string{flagStateRoot, root}
			if sub == subClose {
				args = append(args, flagOutcome, "COMPLETED")
			}
			args = append(args, id)

			var out, errOut bytes.Buffer
			code := RunRun(testBackground, sub, args, runTestDeps(t), &out, &errOut)
			if code == 0 {
				t.Fatalf("%s %q: exit = 0, want a classified rejection", sub, id)
			}
			if out.Len() != 0 {
				t.Fatalf("%s %q: stdout = %q, want empty on rejection", sub, id, out.String())
			}
			if errOut.Len() == 0 {
				t.Fatalf("%s %q: stderr is empty, want the classified error", sub, id)
			}
			// The run directory join is runs/<id>; with "../escape" the
			// unvalidated join would land a sibling of the state root.
			if _, err := os.Lstat(filepath.Join(filepath.Dir(root), "escape")); !os.IsNotExist(err) {
				t.Fatalf("%s %q: an entry escaped the state root next to it (err=%v)", sub, id, err)
			}
			// Nothing at all may be created below the state root.
			entries, err := os.ReadDir(filepath.Join(root, runsDirName))
			if err != nil && !os.IsNotExist(err) {
				t.Fatalf("%s %q: ReadDir(runs) = %v", sub, id, err)
			}
			if err == nil && len(entries) != 0 {
				t.Fatalf("%s %q: runs/ contains %v after a rejected id", sub, id, entries)
			}
		}
	}
}

// TestRunRejectsStateRootInsideWorkingRepo: with the production deps the
// repository root containing the working directory is the containment root, so
// a state root inside the repository is rejected with PATH_ESCAPE before
// anything is created. The subdirectory case — starting inside the repository so
// the boundary must resolve to the repository root rather than the working
// directory — is pinned by TestGitClientRepoRootFromSubdirectoryIsRepoRoot in
// internal/source, which the containment root is discovered through.
func TestRunRejectsStateRootInsideWorkingRepo(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd = %v", err)
	}
	stateRoot := filepath.Join(wd, "skewdeploy-cli-escape-test-state")
	// The rejection happens before any directory is created; the deferred
	// removal is only a safety net and asserts nothing.
	defer func() { _ = os.RemoveAll(stateRoot) }()

	for _, sub := range []string{subCreate, subList} {
		args := []string{flagStateRoot, stateRoot}
		if sub == subCreate {
			args = append(args, testRunID)
		}
		var out, errOut bytes.Buffer
		code := RunRun(testBackground, sub, args, DefaultRunDeps(), &out, &errOut)
		if code == 0 {
			t.Fatalf("%s with in-repo state root: exit = 0, want PATH_ESCAPE", sub)
		}
		if out.Len() != 0 {
			t.Fatalf("%s: stdout = %q, want empty on rejection", sub, out.String())
		}
		if !strings.Contains(errOut.String(), "outside the repository") {
			t.Fatalf("%s: stderr = %q, want the containment explanation", sub, errOut.String())
		}
		if _, err := os.Lstat(stateRoot); !os.IsNotExist(err) {
			t.Fatalf("%s: the in-repo state root was created despite the rejection (err=%v)", sub, err)
		}
	}
}

// TestRunStateRootContainmentFollowsSymlinks: a state root that only looks
// outside the repository lexically but resolves beneath it through a symlink
// is rejected; one that genuinely resolves outside is allowed (control).
func TestRunStateRootContainmentFollowsSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		// Creating a symlink on Windows needs SeCreateSymbolicLinkPrivilege,
		// which CI runners do not always grant; the lexical beneath-repo
		// case in TestRunRejectsStateRootInsideWorkingRepo covers the rule
		// on every platform.
		return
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
	deps := RunDeps{NewManager: func(stateRoot string, verify func(context.Context, domain.LedgerResource) error) (*run.Manager, error) {
		return run.OpenManager(stateRoot, run.Options{RepoDir: repo, CloseVerifier: verify})
	}}

	// Beneath-repo after resolution: rejected, nothing created.
	inside := filepath.Join(link, "state")
	var out, errOut bytes.Buffer
	code := RunRun(testBackground, subCreate, []string{flagStateRoot, inside, testRunID}, deps, &out, &errOut)
	if code == 0 {
		t.Fatal("create via symlinked state root beneath the repo: exit = 0, want PATH_ESCAPE")
	}
	if !strings.Contains(errOut.String(), "outside the repository") {
		t.Fatalf("stderr = %q, want the containment explanation", errOut.String())
	}
	if _, err := os.Lstat(filepath.Join(repo, "state")); !os.IsNotExist(err) {
		t.Fatalf("resolved state root beneath the repo was created (err=%v)", err)
	}

	// Control: a symlink that resolves outside the repo is allowed.
	other := filepath.Join(base, "other")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatalf("MkdirAll(other) = %v, want nil", err)
	}
	link2 := filepath.Join(base, "link2")
	if err := os.Symlink(other, link2); err != nil {
		t.Fatalf("Symlink = %v, want nil", err)
	}
	guardRunStateCleanup(t, filepath.Join(other, "state"))
	out.Reset()
	errOut.Reset()
	code = RunRun(testBackground, subCreate, []string{flagStateRoot, filepath.Join(link2, "state"), testRunID}, deps, &out, &errOut)
	if code != 0 {
		t.Fatalf("create via outside-resolving symlink: exit = %d, want 0 (stderr=%s)", code, errOut.String())
	}
}
