// Package snapshot materializes isolated base and dirty HEAD trees for later
// skewdeploy tiers. It never mutates the source repository and never emits a
// compatibility verdict.
//
// All Git execution is delegated to internal/source.RunGit with fixed argument
// arrays. This package must not execute processes directly.
package snapshot

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/redact"
	"github.com/dhjohan/skewdeploy/internal/source"
)

// Fixed capture bounds for the M0B deliverable. They are not public options:
// production capture always uses them, and package tests inject smaller
// limits through capture.
const (
	defaultMaxFiles      = 10000
	defaultMaxFileBytes  = 16 << 20  // 16 MiB per file
	defaultMaxTotalBytes = 256 << 20 // 256 MiB per tree
)

// Options configures one snapshot capture.
type Options struct {
	RepoDir   string
	BaseRef   string
	OutParent string
}

// Error is the snapshot failure taxonomy with one wrapped cause.
type Error struct {
	Kind   domain.ErrorKind
	Op     string
	Detail string
	Err    error
}

// Error renders a bounded, control-stripped, credential-redacted message. The
// wrapped cause remains available through Unwrap but is never rendered here.
func (e *Error) Error() string {
	if e.Detail != "" {
		return redact.RedactString(e.Op + ": " + e.Detail)
	}
	return redact.RedactString(e.Op)
}

// Unwrap exposes the single underlying cause.
func (e *Error) Unwrap() error {
	return e.Err
}

// Snapshot is a successful capture. The caller owns Close.
type Snapshot struct {
	root   string
	report domain.SnapshotReport
}

// Report returns the public, path-free snapshot metadata.
func (s *Snapshot) Report() domain.SnapshotReport {
	return s.report
}

// Close removes only the snapshot-created root directory.
func (s *Snapshot) Close() error {
	if s == nil || s.root == "" {
		return nil
	}
	root := s.root
	s.root = ""
	if err := os.RemoveAll(root); err != nil {
		return &Error{Kind: domain.ErrorKindCleanupFailed, Op: "snapshot close", Detail: "failed to remove snapshot root", Err: err}
	}
	return nil
}

// ErrorReport converts a capture error into the public error report shape.
func ErrorReport(err error) domain.SnapshotReport {
	report := domain.SnapshotReport{
		SchemaVersion: domain.SnapshotSchemaVersion,
	}
	var snapshotErr *Error
	if errors.As(err, &snapshotErr) {
		report.Error = &domain.ReportError{Kind: snapshotErr.Kind, Message: snapshotErr.Error()}
		return report
	}
	var sourceErr *source.Error
	if errors.As(err, &sourceErr) {
		report.Error = &domain.ReportError{Kind: sourceErr.Kind, Message: sourceErr.Error()}
		return report
	}
	if errors.Is(err, context.Canceled) {
		report.Error = &domain.ReportError{Kind: domain.ErrorKindCancelled, Message: "capture cancelled"}
		return report
	}
	if errors.Is(err, context.DeadlineExceeded) {
		report.Error = &domain.ReportError{Kind: domain.ErrorKindTimeout, Message: "capture deadline exceeded"}
		return report
	}
	report.Error = &domain.ReportError{Kind: domain.ErrorKindCommandFailed, Message: "capture failed"}
	return report
}

// Capture materializes the merge-base tree and the current dirty tree. On
// success the caller owns Snapshot.Close. On failure the created root is
// removed before returning.
func Capture(ctx context.Context, opts Options) (*Snapshot, error) {
	return capture(ctx, opts, captureLimits{
		maxFiles:      defaultMaxFiles,
		maxFileBytes:  defaultMaxFileBytes,
		maxTotalBytes: defaultMaxTotalBytes,
	})
}

// capture is Capture with injectable limits, used only by package tests to
// prove limit enforcement without creating oversized fixtures.
func capture(ctx context.Context, opts Options, limits captureLimits) (snap *Snapshot, err error) {
	if opts.RepoDir == "" {
		return nil, &Error{Kind: domain.ErrorKindMalformedOutput, Op: opSnapshot, Detail: "repo is required"}
	}
	if opts.BaseRef == "" {
		return nil, &Error{Kind: domain.ErrorKindInvalidBase, Op: opSnapshot, Detail: "base is required"}
	}
	if opts.OutParent == "" {
		return nil, &Error{Kind: domain.ErrorKindMalformedOutput, Op: opSnapshot, Detail: "out parent is required"}
	}

	repo, err := filepath.Abs(opts.RepoDir)
	if err != nil {
		return nil, &Error{Kind: domain.ErrorKindMalformedOutput, Op: opSnapshot, Detail: "invalid repo path", Err: err}
	}
	outParent, err := filepath.Abs(opts.OutParent)
	if err != nil {
		return nil, &Error{Kind: domain.ErrorKindMalformedOutput, Op: opSnapshot, Detail: "invalid out parent", Err: err}
	}
	if inside, err := isWithin(repo, outParent); err != nil {
		return nil, &Error{Kind: domain.ErrorKindPathEscape, Op: opSnapshot, Detail: "cannot determine out parent location", Err: err}
	} else if inside || repo == outParent {
		return nil, &Error{Kind: domain.ErrorKindPathEscape, Op: opSnapshot, Detail: "out parent must be outside the target repository"}
	}
	if info, err := os.Stat(outParent); err != nil || !info.IsDir() {
		return nil, &Error{Kind: domain.ErrorKindMalformedOutput, Op: opSnapshot, Detail: "out parent must be an existing directory"}
	}

	headCommit, err := resolveCommit(ctx, repo, "HEAD")
	if err != nil {
		return nil, classifyResolveError("HEAD", err)
	}
	baseCommit, err := resolveCommit(ctx, repo, opts.BaseRef)
	if err != nil {
		return nil, classifyResolveError(opts.BaseRef, err)
	}
	mergeBase, err := mergeBase(ctx, repo, opts.BaseRef, "HEAD")
	if err != nil {
		return nil, err
	}

	commonDir, indexPath, err := resolveGitPaths(ctx, repo)
	if err != nil {
		return nil, err
	}
	objectDir := filepath.Join(commonDir, "objects")

	root, err := os.MkdirTemp(outParent, "skewdeploy-")
	if err != nil {
		return nil, &Error{Kind: domain.ErrorKindManifestWriteFailed, Op: opSnapshot, Detail: "failed to create snapshot root", Err: err}
	}
	snap = &Snapshot{root: root}
	// snapshot is a local alias for the cleanup defer below. The closure must
	// not use the named snap return directly: the error returns set the named
	// snap to nil, and the cleanup still has to run against the directory that
	// was created. The error return is named so a cleanup failure is joined
	// into the value the function returns — with an unnamed return the join had
	// no effect and a failed snapshot-root removal was silently dropped.
	snapshot := snap
	committed := false
	defer func() {
		if !committed {
			if closeErr := snapshot.Close(); closeErr != nil {
				err = errors.Join(err, closeErr)
			}
		}
	}()

	for _, dir := range []string{"objects", "wt-base", "wt-head"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o750); err != nil {
			return nil, &Error{Kind: domain.ErrorKindManifestWriteFailed, Op: opSnapshot, Detail: "failed to create snapshot directories", Err: err}
		}
	}

	before, err := captureRepoState(ctx, repo, indexPath)
	if err != nil {
		return nil, err
	}

	isolatedEnv := map[string]string{
		"GIT_OBJECT_DIRECTORY":             filepath.Join(root, "objects"),
		"GIT_ALTERNATE_OBJECT_DIRECTORIES": objectDir,
		"GIT_INDEX_FILE":                   filepath.Join(root, "index"),
	}

	excluded := map[string]struct{}{}
	var baseFiles, headFiles int

	if err := materializeTree(ctx, repo, mergeBase, nil, filepath.Join(root, "wt-base"), limits, excluded, &baseFiles); err != nil {
		return nil, err
	}

	headTree, err := stageDirtyTree(ctx, repo, isolatedEnv, limits, excluded)
	if err != nil {
		return nil, err
	}
	if err := materializeTree(ctx, repo, headTree, isolatedEnv, filepath.Join(root, "wt-head"), limits, excluded, &headFiles); err != nil {
		return nil, err
	}

	after, err := captureRepoState(ctx, repo, indexPath)
	if err != nil {
		return nil, err
	}
	if before != after {
		return nil, &Error{Kind: domain.ErrorKindSourceChangedDuringCapture, Op: opSnapshot, Detail: "repository changed during capture"}
	}

	report := domain.SnapshotReport{
		SchemaVersion:   domain.SnapshotSchemaVersion,
		SnapshotID:      filepath.Base(root),
		BaseRef:         redact.RedactString(opts.BaseRef),
		BaseCommit:      baseCommit,
		HeadCommit:      headCommit,
		MergeBaseCommit: mergeBase,
		HeadTree:        headTree,
		BaseFiles:       baseFiles,
		HeadFiles:       headFiles,
		ExcludedFiles:   len(excluded),
	}
	if err := writeManifest(root, report); err != nil {
		return nil, err
	}

	snap.report = report
	committed = true
	return snap, nil
}

func classifyResolveError(ref string, err error) error {
	var snapshotErr *Error
	if errors.As(err, &snapshotErr) {
		return err
	}
	var sourceErr *source.Error
	if !errors.As(err, &sourceErr) {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return wrapSourceError(opGitRevParse, err)
		}
		return &Error{Kind: domain.ErrorKindInvalidBase, Op: opGitRevParse, Detail: "base ref could not be resolved: " + ref, Err: err}
	}
	if sourceErr.Kind != domain.ErrorKindCommandFailed || !isRevisionResolutionFailure(sourceErr.Detail) {
		return wrapSourceError(opGitRevParse, err)
	}
	if ref == "HEAD" {
		return &Error{Kind: domain.ErrorKindEmptyRepository, Op: opGitRevParse, Detail: "repository has no HEAD commit", Err: err}
	}
	return &Error{Kind: domain.ErrorKindBaseNotFound, Op: opGitRevParse, Detail: "base ref could not be resolved: " + ref, Err: err}
}

// isRevisionResolutionFailure recognizes only diagnostics that demonstrate a
// ref could not be resolved. Other command failures remain infrastructure
// failures instead of being relabelled as an empty repository or missing base.
func isRevisionResolutionFailure(detail string) bool {
	lower := strings.ToLower(detail)
	return strings.Contains(lower, "needed a single revision") ||
		strings.Contains(lower, "unknown revision") ||
		strings.Contains(lower, "ambiguous argument") ||
		strings.Contains(lower, "bad revision")
}

func resolveCommit(ctx context.Context, repo, ref string) (string, error) {
	result, err := source.RunGit(ctx, source.Request{
		Dir:  repo,
		Args: []string{"rev-parse", "--verify", ref + "^{commit}"},
	})
	if err != nil {
		return "", err
	}
	commit := strings.TrimSpace(string(result.Stdout))
	if !isHexHash(commit) {
		return "", &Error{Kind: domain.ErrorKindMalformedOutput, Op: opGitRevParse, Detail: "invalid commit hash"}
	}
	return commit, nil
}

func mergeBase(ctx context.Context, repo, baseRef, headRef string) (string, error) {
	result, err := source.RunGit(ctx, source.Request{
		Dir:  repo,
		Args: []string{"merge-base", baseRef + "^{commit}", headRef + "^{commit}"},
	})
	if err != nil {
		var sourceErr *source.Error
		if errors.As(err, &sourceErr) && sourceErr.Kind == domain.ErrorKindCommandFailed {
			return "", &Error{Kind: domain.ErrorKindInvalidBase, Op: opGitMergeBase, Detail: "no merge base between base and HEAD", Err: err}
		}
		return "", wrapSourceError(opGitMergeBase, err)
	}
	base := strings.TrimSpace(string(result.Stdout))
	if !isHexHash(base) {
		return "", &Error{Kind: domain.ErrorKindMalformedOutput, Op: opGitMergeBase, Detail: "invalid merge-base hash"}
	}
	return base, nil
}

func resolveGitPaths(ctx context.Context, repo string) (commonDir, indexPath string, err error) {
	result, err := source.RunGit(ctx, source.Request{
		Dir:  repo,
		Args: []string{"rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir", "--git-path", "index"},
	})
	if err != nil {
		return "", "", wrapSourceError(opGitRevParse, err)
	}
	lines := strings.Split(strings.TrimRight(string(result.Stdout), "\n"), "\n")
	if len(lines) != 3 || lines[0] == "" || lines[1] == "" || lines[2] == "" {
		return "", "", &Error{Kind: domain.ErrorKindMalformedOutput, Op: opGitRevParse, Detail: "expected git-dir, common-dir, and index paths"}
	}
	return lines[1], lines[2], nil
}

type repoState struct {
	head        string
	indexHash   string
	objectCount string
}

func captureRepoState(ctx context.Context, repo, indexPath string) (repoState, error) {
	head, err := resolveCommit(ctx, repo, "HEAD")
	if err != nil {
		return repoState{}, wrapSourceError(opGitRevParse, err)
	}
	index, err := source.RunGit(ctx, source.Request{
		Dir:  repo,
		Args: []string{"hash-object", "--no-filters", "--", indexPath},
	})
	if err != nil {
		return repoState{}, wrapSourceError(opGitHashObject, err)
	}
	counts, err := source.RunGit(ctx, source.Request{
		Dir:  repo,
		Args: []string{"count-objects", "-v"},
	})
	if err != nil {
		return repoState{}, wrapSourceError(opGitCountObjects, err)
	}
	return repoState{head: head, indexHash: strings.TrimSpace(string(index.Stdout)), objectCount: string(counts.Stdout)}, nil
}

func writeManifest(root string, report domain.SnapshotReport) error {
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return &Error{Kind: domain.ErrorKindManifestWriteFailed, Op: "snapshot manifest", Detail: "failed to encode manifest", Err: err}
	}
	if err := os.WriteFile(filepath.Join(root, "manifest.json"), append(data, '\n'), 0o600); err != nil {
		return &Error{Kind: domain.ErrorKindManifestWriteFailed, Op: "snapshot manifest", Detail: "failed to write manifest", Err: err}
	}
	return nil
}

func isHexHash(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, r := range s {
		isDigit := r >= '0' && r <= '9'
		isLowerHex := r >= 'a' && r <= 'f'
		isUpperHex := r >= 'A' && r <= 'F'
		if !isDigit && !isLowerHex && !isUpperHex {
			return false
		}
	}
	return true
}

func isWithin(parent, child string) (bool, error) {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false, err
	}
	if rel == "." {
		return true, nil
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false, nil
	}
	return true, nil
}

func wrapSourceError(op string, err error) error {
	var snapshotErr *Error
	if errors.As(err, &snapshotErr) {
		return err
	}
	var sourceErr *source.Error
	if errors.As(err, &sourceErr) {
		if sourceErr.Kind == domain.ErrorKindOutputLimit {
			return &Error{Kind: domain.ErrorKindCaptureLimit, Op: op, Detail: "bounded capture limit exceeded", Err: err}
		}
		return &Error{Kind: sourceErr.Kind, Op: op, Detail: sourceErr.Error(), Err: err}
	}
	if errors.Is(err, context.Canceled) {
		return &Error{Kind: domain.ErrorKindCancelled, Op: op, Detail: "capture cancelled", Err: err}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &Error{Kind: domain.ErrorKindTimeout, Op: op, Detail: "capture deadline exceeded", Err: err}
	}
	return &Error{Kind: domain.ErrorKindCommandFailed, Op: op, Detail: "git command failed", Err: err}
}
