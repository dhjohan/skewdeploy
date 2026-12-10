package snapshot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/source"
)

// materializeTree writes one committed or synthetic tree into dest. env is nil
// for the original repository or the isolated snapshot environment for a
// synthetic tree.
func materializeTree(ctx context.Context, repo, tree string, env map[string]string, dest string, limits captureLimits, excluded map[string]struct{}, fileCount *int) error {
	listing, err := source.RunGit(ctx, source.Request{
		Dir:       repo,
		Args:      []string{"ls-tree", "-r", "-z", "--full-tree", tree},
		Env:       env,
		MaxOutput: source.DefaultMaxOutput,
	})
	if err != nil {
		return wrapSourceError(opGitLsTree, err)
	}
	entries, err := parseLsTree(listing.Stdout)
	if err != nil {
		return err
	}

	total := 0
	for _, entry := range entries {
		if isCredentialPath(entry.Path) {
			excluded[entry.Path] = struct{}{}
			continue
		}
		switch entry.Mode {
		case "160000":
			return &Error{Kind: domain.ErrorKindUnsupportedRepository, Op: opSnapshotMaterialize, Detail: "gitlinks/submodules are unsupported: " + entry.Path}
		case "120000":
			return &Error{Kind: domain.ErrorKindUnsupportedFileType, Op: opSnapshotMaterialize, Detail: "symlinks are unsupported: " + entry.Path}
		case "100644", "100755":
		default:
			return &Error{Kind: domain.ErrorKindUnsupportedFileType, Op: opSnapshotMaterialize, Detail: "unsupported mode " + entry.Mode + ": " + entry.Path}
		}
		if entry.Type != "blob" {
			return &Error{Kind: domain.ErrorKindMalformedOutput, Op: opGitLsTree, Detail: "non-blob tree entry: " + entry.Path}
		}
		if *fileCount >= limits.maxFiles {
			return &Error{Kind: domain.ErrorKindCaptureLimit, Op: opSnapshotMaterialize, Detail: "file count limit exceeded"}
		}
		content, err := catBlob(ctx, repo, env, entry.OID, limits)
		if err != nil {
			return err
		}
		total += len(content)
		if total > limits.maxTotalBytes {
			return &Error{Kind: domain.ErrorKindCaptureLimit, Op: opSnapshotMaterialize, Detail: "total byte limit exceeded"}
		}
		if err := writeFileSecure(dest, entry.Path, content, entry.Mode == "100755"); err != nil {
			return err
		}
		*fileCount++
	}
	return nil
}

func catBlob(ctx context.Context, repo string, env map[string]string, oid string, limits captureLimits) ([]byte, error) {
	result, err := source.RunGit(ctx, source.Request{
		Dir:       repo,
		Args:      []string{"cat-file", "blob", oid},
		Env:       env,
		MaxOutput: limits.maxFileBytes + 1,
	})
	if err != nil {
		var sourceErr *source.Error
		if errors.As(err, &sourceErr) && sourceErr.Kind == domain.ErrorKindOutputLimit {
			return nil, &Error{Kind: domain.ErrorKindCaptureLimit, Op: opGitCatFile, Detail: "blob exceeds per-file capture limit"}
		}
		return nil, wrapSourceError(opGitCatFile, err)
	}
	if len(result.Stdout) > limits.maxFileBytes {
		return nil, &Error{Kind: domain.ErrorKindCaptureLimit, Op: opGitCatFile, Detail: "blob exceeds per-file capture limit"}
	}
	return result.Stdout, nil
}

// stageDirtyTree builds the synthetic HEAD tree in the isolated object/index
// environment without running repository filters and without mutating the
// source repository.
func stageDirtyTree(ctx context.Context, repo string, env map[string]string, limits captureLimits, excluded map[string]struct{}) (string, error) {
	stageResult, err := source.RunGit(ctx, source.Request{
		Dir:  repo,
		Args: []string{"ls-files", "--stage", "-z"},
	})
	if err != nil {
		return "", wrapSourceError(opGitLsFiles, err)
	}
	modes, err := parseLsFilesStage(stageResult.Stdout)
	if err != nil {
		return "", err
	}

	candidateResult, err := source.RunGit(ctx, source.Request{
		Dir:  repo,
		Args: []string{"ls-files", "--cached", "--others", "--exclude-standard", "-z"},
	})
	if err != nil {
		return "", wrapSourceError(opGitLsFiles, err)
	}
	candidates, err := parseLsFilesPaths(candidateResult.Stdout)
	if err != nil {
		return "", err
	}
	sort.Strings(candidates)

	var indexInfo bytes.Buffer
	total := 0
	seen := map[string]struct{}{}
	for _, path := range candidates {
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		if isCredentialPath(path) {
			excluded[path] = struct{}{}
			continue
		}
		if _, err := os.Lstat(filepath.Join(repo, filepath.FromSlash(path))); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return "", &Error{Kind: domain.ErrorKindMalformedOutput, Op: opSnapshotRead, Detail: "failed to stat candidate", Err: err}
		}
		content, before, after, err := readWorktreeFile(repo, path, int64(limits.maxFileBytes))
		if err != nil {
			return "", err
		}
		if before.ModTime() != after.ModTime() || before.Size() != after.Size() || before.Mode() != after.Mode() {
			return "", &Error{Kind: domain.ErrorKindSourceChangedDuringCapture, Op: opSnapshotRead, Detail: "worktree file changed during capture: " + path}
		}
		total += len(content)
		if total > limits.maxTotalBytes {
			return "", &Error{Kind: domain.ErrorKindCaptureLimit, Op: opSnapshotCapture, Detail: "total byte limit exceeded"}
		}
		hash, err := hashContent(ctx, repo, env, content)
		if err != nil {
			return "", err
		}
		mode := modes[path]
		if mode == "" || mode == "120000" || mode == "160000" {
			mode = regularMode(before)
		}
		fmt.Fprintf(&indexInfo, "%s %s\t%s\x00", mode, hash, path)
	}

	if _, err := source.RunGit(ctx, source.Request{
		Dir:       repo,
		Args:      []string{"update-index", "-z", "--index-info"},
		Env:       env,
		Stdin:     indexInfo.Bytes(),
		MaxOutput: 1024,
	}); err != nil {
		return "", &Error{Kind: domain.ErrorKindObjectCaptureFailed, Op: opGitUpdateIndex, Detail: "failed to stage isolated index", Err: err}
	}

	treeResult, err := source.RunGit(ctx, source.Request{
		Dir:       repo,
		Args:      []string{"write-tree"},
		Env:       env,
		MaxOutput: 1024,
	})
	if err != nil {
		return "", &Error{Kind: domain.ErrorKindObjectCaptureFailed, Op: opGitWriteTree, Detail: "failed to write synthetic HEAD tree", Err: err}
	}
	headTree := strings.TrimSpace(string(treeResult.Stdout))
	if !isHexHash(headTree) {
		return "", &Error{Kind: domain.ErrorKindMalformedOutput, Op: opGitWriteTree, Detail: "invalid synthetic tree hash"}
	}
	return headTree, nil
}

func hashContent(ctx context.Context, repo string, env map[string]string, content []byte) (string, error) {
	result, err := source.RunGit(ctx, source.Request{
		Dir:       repo,
		Args:      []string{"hash-object", "-w", "--no-filters", "--stdin"},
		Env:       env,
		Stdin:     content,
		MaxOutput: 256,
	})
	if err != nil {
		return "", &Error{Kind: domain.ErrorKindObjectCaptureFailed, Op: opGitHashObject, Detail: "failed to hash worktree content", Err: err}
	}
	hash := strings.TrimSpace(string(result.Stdout))
	if !isHexHash(hash) {
		return "", &Error{Kind: domain.ErrorKindMalformedOutput, Op: opGitHashObject, Detail: "invalid object hash"}
	}
	return hash, nil
}

func regularMode(info os.FileInfo) string {
	if info.Mode().Perm()&0o111 != 0 {
		return "100755"
	}
	return "100644"
}
