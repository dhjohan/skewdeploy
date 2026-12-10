package snapshot

import (
	"errors"
	"io"
	"os"
	"path"
	"strings"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

type captureLimits struct {
	maxFiles      int
	maxFileBytes  int
	maxTotalBytes int
}

// writeFileSecure writes one materialized file inside destRoot through an
// os.Root, which prevents path escape beyond the snapshot root.
func writeFileSecure(destRoot, repoPath string, content []byte, executable bool) error {
	if _, err := domain.NormalizeRepoPath(repoPath); err != nil {
		return &Error{Kind: domain.ErrorKindPathEscape, Op: opSnapshotWrite, Detail: "materialized path is unsafe", Err: err}
	}
	root, err := os.OpenRoot(destRoot)
	if err != nil {
		return &Error{Kind: domain.ErrorKindManifestWriteFailed, Op: opSnapshotWrite, Detail: "failed to open snapshot root", Err: err}
	}
	defer func() {
		_ = root.Close()
	}()
	if dir := path.Dir(repoPath); dir != "." {
		if err := root.MkdirAll(dir, 0o750); err != nil {
			return &Error{Kind: domain.ErrorKindManifestWriteFailed, Op: opSnapshotWrite, Detail: "failed to create snapshot directory", Err: err}
		}
	}
	if _, err := root.Lstat(repoPath); err == nil {
		return &Error{Kind: domain.ErrorKindMalformedOutput, Op: opSnapshotWrite, Detail: "duplicate materialized path: " + repoPath}
	} else if !errors.Is(err, os.ErrNotExist) {
		return &Error{Kind: domain.ErrorKindManifestWriteFailed, Op: opSnapshotWrite, Detail: "failed to inspect snapshot path", Err: err}
	}
	mode := os.FileMode(0o600)
	if executable {
		mode = 0o700
	}
	if err := root.WriteFile(repoPath, content, mode); err != nil {
		if strings.HasPrefix(err.Error(), "file exists") {
			return &Error{Kind: domain.ErrorKindMalformedOutput, Op: opSnapshotWrite, Detail: "duplicate materialized path: " + repoPath, Err: err}
		}
		return &Error{Kind: domain.ErrorKindManifestWriteFailed, Op: opSnapshotWrite, Detail: "failed to write snapshot file", Err: err}
	}
	return nil
}

// readWorktreeFile reads one regular file within the per-file byte bound. It
// opens the file through an os.Root rooted at the repository and rejects
// symlinks and non-regular files before reading content.
func readWorktreeFile(repoRoot, repoPath string, maxBytes int64) ([]byte, os.FileInfo, os.FileInfo, error) {
	if _, err := domain.NormalizeRepoPath(repoPath); err != nil {
		return nil, nil, nil, &Error{Kind: domain.ErrorKindPathEscape, Op: opSnapshotRead, Detail: "worktree path is unsafe", Err: err}
	}
	root, err := os.OpenRoot(repoRoot)
	if err != nil {
		return nil, nil, nil, &Error{Kind: domain.ErrorKindMalformedOutput, Op: opSnapshotRead, Detail: "failed to open repository root", Err: err}
	}
	defer func() {
		_ = root.Close()
	}()

	before, err := root.Lstat(repoPath)
	if err != nil {
		return nil, nil, nil, &Error{Kind: domain.ErrorKindMalformedOutput, Op: opSnapshotRead, Detail: "failed to stat worktree file", Err: err}
	}
	if before.Mode()&os.ModeSymlink != 0 {
		return nil, before, before, &Error{Kind: domain.ErrorKindUnsupportedFileType, Op: opSnapshotRead, Detail: "symlinks are unsupported: " + repoPath}
	}
	if !before.Mode().IsRegular() {
		return nil, before, before, &Error{Kind: domain.ErrorKindUnsupportedFileType, Op: opSnapshotRead, Detail: "non-regular file is unsupported: " + repoPath}
	}
	if before.Size() > maxBytes {
		return nil, before, before, &Error{Kind: domain.ErrorKindCaptureLimit, Op: opSnapshotRead, Detail: "file exceeds per-file capture limit: " + repoPath}
	}
	file, err := root.Open(repoPath)
	if err != nil {
		return nil, before, before, &Error{Kind: domain.ErrorKindMalformedOutput, Op: opSnapshotRead, Detail: "failed to open worktree file", Err: err}
	}
	defer func() {
		_ = file.Close()
	}()
	content, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return nil, before, before, &Error{Kind: domain.ErrorKindMalformedOutput, Op: opSnapshotRead, Detail: "failed to read worktree file", Err: err}
	}
	if int64(len(content)) > maxBytes {
		return nil, before, before, &Error{Kind: domain.ErrorKindCaptureLimit, Op: opSnapshotRead, Detail: "file exceeds per-file capture limit: " + repoPath}
	}
	after, err := root.Lstat(repoPath)
	if err != nil {
		return nil, before, before, &Error{Kind: domain.ErrorKindSourceChangedDuringCapture, Op: opSnapshotRead, Detail: "worktree file changed during read: " + repoPath, Err: err}
	}
	return content, before, after, nil
}
