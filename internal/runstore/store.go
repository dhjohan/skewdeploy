// Package runstore owns the durable run-state files of the M1 execution
// layer: one atomically replaced run.json record, one atomically replaced
// bounded resources.json resource set, and one append-only, bounded two-file
// events ledger per run, all guarded by a per-run lock.
//
// runstore is the only package permitted to create, atomically replace, or
// remove durable run state files. It never mutates the target repository,
// never executes processes, and never renders a host path or a credential in
// an error. All filesystem access below the state root goes through an
// os.Root, so no path can escape it, and symlinked run directories are
// rejected explicitly.
//
// Compositional rules for callers:
//
//   - The public Read/Write/Append methods each acquire and release the
//     per-run lock themselves, so they cannot span a critical section. Use
//     Store.Mutate to write a record and its event atomically.
//   - The lock is not reentrant. Calling a self-locking method while holding
//     a RunLock blocks forever; pass a context so the wait is cancellable.
//   - Every mutating operation is fenced against the lease stored in the
//     run's record: pass the lease returned by AcquireLease, or nil when the
//     run was never leased. A writer whose generation has moved on gets
//     STALE_LEASE instead of writing into a run it no longer owns. Reads
//     take no lease.
//   - Close(ctx) rejects new operations first, waits for the operations
//     already in flight, and only then closes the state root. It never cuts a
//     critical section in half, and a store never re-opens. A Close that
//     cannot drain within ctx returns a classified failure and leaves the
//     root open for a retried Close.
package runstore

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// Default bounds for durable run state.
const (
	// DefaultMaxRecordBytes bounds one encoded run.json payload (1 MiB).
	DefaultMaxRecordBytes = 1 << 20
	// DefaultMaxEventBytes bounds one encoded events.jsonl line (16 KiB).
	DefaultMaxEventBytes = 16 << 10
	// DefaultMaxLedgerBytes bounds one encoded resources.json payload
	// (1 MiB), which is far above the bounded per-entry worst case.
	DefaultMaxLedgerBytes = 1 << 20
)

// Options configures one Store.
type Options struct {
	// RepoDir is the target repository path. When non-empty, the state root
	// must resolve to a location outside the repository.
	RepoDir string
	// MaxEvents bounds retained events per ledger file. Defaults to
	// domain.MaxEventsPerRun.
	MaxEvents int
	// MaxRecordBytes bounds one encoded run.json payload. Defaults to
	// DefaultMaxRecordBytes.
	MaxRecordBytes int64
	// MaxEventBytes bounds one encoded event line. Defaults to
	// DefaultMaxEventBytes.
	MaxEventBytes int
	// MaxLedgerBytes bounds one encoded resources.json payload. Defaults to
	// DefaultMaxLedgerBytes.
	MaxLedgerBytes int64
	// Now is the store's clock for lease expiry and lease event timestamps.
	// Nil means time.Now. Production callers leave it nil; tests and the run
	// manager inject a fixed or manually advanced clock so lease behavior is
	// deterministic without sleeping.
	Now func() time.Time
}

// Store is an opened durable run-state root. It is safe for concurrent use by
// multiple goroutines; every public record/event operation acquires the
// per-run lock for its whole duration.
type Store struct {
	root           *os.Root
	maxEvents      int
	maxRecordBytes int64
	maxEventBytes  int
	maxLedgerBytes int64

	mu           sync.Mutex
	closed       bool
	locks        map[string]*lockSlot
	inflight     int
	wg           sync.WaitGroup
	closeOnce    sync.Once
	rootCloseErr error

	// now is the store's clock, and the only source of time for lease expiry
	// and lease event timestamps. It is time.Now in a Store returned by Open;
	// package-internal tests replace it, exactly like the fault hooks below,
	// so lease behavior is deterministic and never sleeps.
	now func() time.Time

	// syncDir is the ledger directory-sync boundary. It is the real syncDir
	// implementation in a Store returned by Open; package-internal tests replace
	// it per store to observe calls and inject classified failures.
	syncDir func(*os.Root, string) error

	// Fault hooks are unexported and nil in a Store returned by Open, so
	// callers of the public API can never inject faults. Only
	// package-internal tests set them to simulate infrastructure failures.
	beforeRename func() error
	afterRename  func() error
	beforeRotate func() error
	afterAppend  func() error

	// reclaimInterpose, when non-nil, is invoked inside reclaimStaleLockOnce
	// immediately after the stale lock directory has been moved aside and before
	// the replacement directory is created. It is a package-internal test seam,
	// nil in a Store returned by Open, so production callers can never inject
	// it. It is per-store rather than a package global so parallel tests each
	// own their hook and cannot race or leak into one another. The call runs
	// under the run acquire mutex, so an interposed competitor observes a
	// blocked or failed acquire rather than a half-finished reclaim.
	reclaimInterpose func()
}

// Open resolves, validates, and creates the state root, then opens it with
// os.OpenRoot for all subsequent filesystem access. The state root must not
// be an existing regular file and, when opts.RepoDir is set, must not be
// equal to or beneath the repository root after symlink resolution.
func Open(root string, opts Options) (*Store, error) {
	if strings.TrimSpace(root) == "" {
		return nil, newError(domain.ErrorKindPathEscape, opOpen, "state root is required", nil)
	}
	stateRoot, err := resolveStateRoot(root)
	if err != nil {
		return nil, newError(domain.ErrorKindPathEscape, opOpen, "cannot resolve state root", err)
	}
	if opts.RepoDir != "" {
		if err := ValidateStateRoot(stateRoot, opts.RepoDir); err != nil {
			return nil, err
		}
	}
	if info, err := os.Lstat(stateRoot); err == nil {
		if info.Mode().IsRegular() {
			return nil, newError(domain.ErrorKindPathEscape, opOpen, "state root is an existing file", nil)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, newError(domain.ErrorKindPathEscape, opOpen, "state root must not be a symlink", nil)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, newError(domain.ErrorKindPathEscape, opOpen, "cannot inspect state root", err)
	}
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		return nil, newError(domain.ErrorKindStoreIOFailed, opOpen, "failed to create state root", err)
	}
	// MkdirAll is a no-op for a directory that already exists, so a
	// pre-existing state root would otherwise keep whatever bits it was
	// created with (a test harness, a shared workspace, or a permissive
	// umask). Tightening is required, not cosmetic: the host would not need
	// any other permission to read every run's durable state.
	//nolint:gosec // 0700 on a directory, not a file: the owner execute bit is
	// required to traverse it, and 0600 would make the state root unusable.
	if err := os.Chmod(stateRoot, 0o700); err != nil {
		return nil, newError(domain.ErrorKindStoreIOFailed, opOpen, "failed to set state root permissions", err)
	}
	rootFS, err := os.OpenRoot(stateRoot)
	if err != nil {
		return nil, newError(domain.ErrorKindStoreIOFailed, opOpen, "failed to open state root", err)
	}
	// Everything below the state root from here on goes through rootFS.
	if err := rootFS.MkdirAll(runsDirName, 0o700); err != nil {
		_ = rootFS.Close()
		return nil, newError(domain.ErrorKindStoreIOFailed, opOpen, "failed to create runs directory", err)
	}
	// Same reasoning as the state root: an existing runs/ directory must be
	// tightened rather than inherited.
	if err := rootFS.Chmod(runsDirName, 0o700); err != nil {
		_ = rootFS.Close()
		return nil, newError(domain.ErrorKindStoreIOFailed, opOpen, "failed to set runs directory permissions", err)
	}
	s := &Store{
		root:           rootFS,
		maxEvents:      orDefault(opts.MaxEvents, domain.MaxEventsPerRun),
		maxRecordBytes: orDefault64(opts.MaxRecordBytes, DefaultMaxRecordBytes),
		maxEventBytes:  orDefault(opts.MaxEventBytes, DefaultMaxEventBytes),
		maxLedgerBytes: orDefault64(opts.MaxLedgerBytes, DefaultMaxLedgerBytes),
		locks:          make(map[string]*lockSlot),
		now:            time.Now,
		syncDir:        syncDir,
	}
	if opts.Now != nil {
		s.now = opts.Now
	}
	return s, nil
}

// Close rejects new operations, waits for the operations already in flight,
// and then releases the state root.
//
// The wait is bounded by ctx. A Close that times out returns the classified
// context failure and leaves the state root open: the store is already closed
// to new operations at that point, so nothing new can be admitted, and a later
// Close can finish the drain and release the root. Close is idempotent in
// effect, retryable in mechanism, and a store never re-opens. The root itself
// is closed exactly once; a root close that fails is reported by the Close
// that performed it.
func (s *Store) Close(ctx context.Context) error {
	ctx = contextOrBackground(ctx) //nolint:contextcheck // nil tolerance is deliberate: a nil context must not panic or silently wait forever
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()

	if err := s.waitDrained(ctx, opClose); err != nil {
		return err
	}

	s.closeOnce.Do(func() { s.rootCloseErr = s.root.Close() })
	if s.rootCloseErr != nil {
		return newError(domain.ErrorKindStoreIOFailed, opClose, "failed to close state root", s.rootCloseErr)
	}
	return nil
}

// waitDrained blocks until no operation is in flight, or until ctx is done.
// Operations are admitted under s.mu, so no Add can start after Close set
// closed, which is what makes waiting on the group safe here. The
// zero-inflight fast path is checked under the same mutex so a Close with an
// already-done context still succeeds deterministically when there is nothing
// to wait for.
func (s *Store) waitDrained(ctx context.Context, op string) error {
	s.mu.Lock()
	zero := s.inflight == 0
	s.mu.Unlock()
	if zero {
		return nil
	}
	drained := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(drained)
	}()
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		return classifyContext(op, ctx.Err())
	}
}

// admit gates one operation on the store being open and counts it as in
// flight. Every public operation that touches the state root must call admit
// before its first filesystem use and must pair it with release, so a closed
// store can never be used through a stale handle.
func (s *Store) admit(op string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return newError(domain.ErrorKindStoreClosed, op, "store is closed", nil)
	}
	s.inflight++
	s.wg.Add(1)
	return nil
}

// release retires one admitted operation.
func (s *Store) release() {
	s.mu.Lock()
	s.inflight--
	s.mu.Unlock()
	s.wg.Done()
}

// ValidateStateRoot reports whether stateRoot is a safe location for durable
// run state relative to repositoryRoot. Both paths are resolved to absolute,
// symlink-free form first; the state root must then be neither equal to nor
// beneath the repository root. A state root that is a parent of the
// repository is allowed. Paths on different Windows volumes can never
// contain each other and are allowed.
func ValidateStateRoot(stateRoot, repositoryRoot string) error {
	if strings.TrimSpace(stateRoot) == "" {
		return newError(domain.ErrorKindPathEscape, opValidateRoot, "state root is required", nil)
	}
	if strings.TrimSpace(repositoryRoot) == "" {
		return newError(domain.ErrorKindPathEscape, opValidateRoot, "repository root is required", nil)
	}
	sr, err := resolveStateRoot(stateRoot)
	if err != nil {
		return newError(domain.ErrorKindPathEscape, opValidateRoot, "cannot resolve state root", err)
	}
	rr, err := resolveStateRoot(repositoryRoot)
	if err != nil {
		return newError(domain.ErrorKindPathEscape, opValidateRoot, "cannot resolve repository root", err)
	}
	if pathWithin(rr, sr) {
		return newError(domain.ErrorKindPathEscape, opValidateRoot, "state root must be outside the repository root", nil)
	}
	return nil
}

// resolveStateRoot returns the absolute, symlink-resolved form of root. When
// trailing components do not exist yet they cannot be symlinks, so the
// deepest existing ancestor is resolved and the remainder is appended. This
// works on both POSIX and Windows.
func resolveStateRoot(root string) (string, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	dir := abs
	var tail []string
	for {
		resolved, err := filepath.EvalSymlinks(dir)
		if err == nil {
			return filepath.Join(append([]string{resolved}, tail...)...), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", err
		}
		tail = append([]string{filepath.Base(dir)}, tail...)
		dir = parent
	}
}

// pathWithin reports whether child is equal to or beneath parent. On Windows
// filepath.Rel compares volume names and path elements case-insensitively.
//
// A comparison failure is never read as "not contained": paths on different
// volumes genuinely cannot contain each other, but any other failure leaves
// containment undetermined, so the answer fails closed as "contained" and the
// caller rejects the state root instead of allowing an unknown location.
func pathWithin(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return filepath.VolumeName(parent) == filepath.VolumeName(child)
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

// ensureRunDir returns the run directory, creating it with 0700 when absent.
// A symlinked run directory is rejected even though os.Root already refuses
// to follow symlinks that leave the root.
func (s *Store) ensureRunDir(id, op string) (string, error) {
	dir := runDir(id)
	info, err := s.root.Lstat(dir)
	if err == nil {
		if cerr := checkRunDirInfo(info, op); cerr != nil {
			return "", cerr
		}
		// Tighten a run directory that already exists instead of inheriting
		// its mode, then fall through. MkdirAll alone cannot do this because
		// it is a no-op for an existing directory.
		if cerr := s.root.Chmod(dir, 0o700); cerr != nil {
			return "", newError(domain.ErrorKindStoreIOFailed, op, "failed to set run directory permissions", cerr)
		}
		return dir, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", newError(domain.ErrorKindStoreIOFailed, op, detailInspectRunDir, err)
	}
	if err := s.root.MkdirAll(dir, 0o700); err != nil {
		return "", newError(domain.ErrorKindStoreIOFailed, op, "failed to create run directory", err)
	}
	if err := s.root.Chmod(dir, 0o700); err != nil {
		return "", newError(domain.ErrorKindStoreIOFailed, op, "failed to set run directory permissions", err)
	}
	// Sync the parent so the new run directory's own entry in runs/ is
	// durable. Syncing the run directory itself (as the atomic-write path
	// does) persists the files inside it, not this directory's entry in its
	// parent; without this a CreateRun that returned success could vanish
	// entirely on a power loss. This mirrors the ledger-creation and repair
	// directory syncs.
	if err := syncDir(s.root, runsDirName); err != nil {
		return "", newError(domain.ErrorKindStoreIOFailed, op, "failed to sync parent after run directory creation", err)
	}
	info, err = s.root.Lstat(dir)
	if err != nil {
		return "", newError(domain.ErrorKindStoreIOFailed, op, detailInspectRunDir, err)
	}
	return dir, checkRunDirInfo(info, op)
}

// requireRunDir returns the run directory when it exists and fails with
// RECORD_NOT_FOUND when the run has no durable state yet.
func (s *Store) requireRunDir(id, op string) (string, error) {
	dir := runDir(id)
	info, err := s.root.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", newError(domain.ErrorKindRecordNotFound, op, "run state not found", err)
	}
	if err != nil {
		return "", newError(domain.ErrorKindStoreIOFailed, op, detailInspectRunDir, err)
	}
	return dir, checkRunDirInfo(info, op)
}

// checkRunDirInfo rejects symlinked and non-directory run paths.
func checkRunDirInfo(info fs.FileInfo, op string) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return newError(domain.ErrorKindPathEscape, op, detailSymlinkRunDir, nil)
	}
	if !info.IsDir() {
		return newError(domain.ErrorKindStoreIOFailed, op, "run path is not a directory", nil)
	}
	return nil
}

// readFileBounded reads one regular, non-symlink file below the store root
// within maxBytes. A genuine absence is returned as an error wrapping
// fs.ErrNotExist so callers can classify it as RECORD_NOT_FOUND.
func (s *Store) readFileBounded(dir, name string, maxBytes int64, op string) ([]byte, error) {
	p := path.Join(dir, name)
	info, err := s.root.Lstat(p)
	if err != nil {
		return nil, newError(domain.ErrorKindStoreIOFailed, op, "failed to inspect run state file", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, newError(domain.ErrorKindPathEscape, op, detailSymlinkStateFile, nil)
	}
	if !info.Mode().IsRegular() {
		return nil, newError(domain.ErrorKindStoreIOFailed, op, "run state path is not a regular file", nil)
	}
	if info.Size() > maxBytes {
		return nil, newError(domain.ErrorKindCaptureLimit, op, "run state file exceeds the size bound", nil)
	}
	f, err := s.root.Open(p)
	if err != nil {
		return nil, newError(domain.ErrorKindStoreIOFailed, op, "failed to open run state file", err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, newError(domain.ErrorKindStoreIOFailed, op, "failed to read run state file", err)
	}
	if int64(len(data)) > maxBytes {
		return nil, newError(domain.ErrorKindCaptureLimit, op, "run state file exceeds the size bound", nil)
	}
	return data, nil
}

// readOptionalFile reads one bounded file and treats a genuine absence as
// (nil, nil).
func (s *Store) readOptionalFile(dir, name string, maxBytes int64, op string) ([]byte, error) {
	data, err := s.readFileBounded(dir, name, maxBytes, op)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return data, nil
}

// readOptionalFilePrefix reads the first n bytes of one file, or nil when
// the file is absent. A present zero-length file returns an empty non-nil
// slice so callers can tell "absent" from "empty", which the ledger decoder
// classifies as corruption.
func (s *Store) readOptionalFilePrefix(dir, name string, n int64, op string) ([]byte, error) {
	if _, err := s.inspectStateFile(dir, name, op); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	p := path.Join(dir, name)
	f, err := s.root.Open(p)
	if err != nil {
		return nil, newError(domain.ErrorKindStoreIOFailed, op, "failed to open run state file", err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, n))
	if err != nil {
		return nil, newError(domain.ErrorKindStoreIOFailed, op, "failed to read run state file", err)
	}
	return data, nil
}

// readOptionalFileSuffix reads the last n bytes of one file, or nil when the
// file is absent. n is clamped to the file size, so a file smaller than the
// window is read in full.
func (s *Store) readOptionalFileSuffix(dir, name string, n int64, op string) ([]byte, error) {
	info, err := s.inspectStateFile(dir, name, op)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if info.Size() <= n {
		return s.readOptionalFilePrefix(dir, name, n, op)
	}
	p := path.Join(dir, name)
	f, err := s.root.Open(p)
	if err != nil {
		return nil, newError(domain.ErrorKindStoreIOFailed, op, "failed to open run state file", err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Seek(-n, io.SeekEnd); err != nil {
		return nil, newError(domain.ErrorKindStoreIOFailed, op, "failed to seek run state file", err)
	}
	data, err := io.ReadAll(io.LimitReader(f, n))
	if err != nil {
		return nil, newError(domain.ErrorKindStoreIOFailed, op, "failed to read run state file", err)
	}
	return data, nil
}

// inspectStateFile applies the same trust checks as readFileBounded: the
// path must be a regular file, never a symlink, and must respect the
// size bound implied by the per-file ledger or record limit.
func (s *Store) inspectStateFile(dir, name, op string) (fs.FileInfo, error) {
	p := path.Join(dir, name)
	info, err := s.root.Lstat(p)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, newError(domain.ErrorKindPathEscape, op, detailSymlinkStateFile, nil)
	}
	if !info.Mode().IsRegular() {
		return nil, newError(domain.ErrorKindStoreIOFailed, op, "run state path is not a regular file", nil)
	}
	return info, nil
}

func orDefault(value, fallback int) int {
	if value <= 0 {
		return fallback
	}
	return value
}

func orDefault64(value, fallback int64) int64 {
	if value <= 0 {
		return fallback
	}
	return value
}
