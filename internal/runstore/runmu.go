package runstore

import (
	"errors"
	"os"
	"path"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// acquireMuName names the per-run acquire mutex inside a run directory. It is
// a permanent sibling of the durable files, like lock/: it is never removed,
// because the lock it serializes is not held on disk between operations and
// the kernel releases the exclusion on process death regardless of what the
// file contains. It carries no user data and is created with 0600.
const acquireMuName = "acquire.mu"

// errAcquireMuContention marks "another holder owns this run's acquire
// mutex". It is deliberately distinct from errReclaimContended, which marks a
// directory move observed during one reclaim attempt; a contended acquire
// mutex means the whole acquire sequence is in flight elsewhere and never
// implies the directory moved.
var errAcquireMuContention = errors.New("run acquire mutex is held")

// acquireMu is the per-run acquire mutex. Every operation that creates,
// reclaims, replaces, or removes the run lock directory — and every operation
// that then installs the lease the lock protects — holds this mutex for the
// whole critical section. The directory lock remains the durable, crash-safe
// artifact; the mutex closes the check-then-act window the directory protocol
// alone cannot: two reclaimers cannot both validate a stale directory and
// both install a lease, and a fast-path Mkdir can never land on a directory a
// reclaimer is in the middle of replacing.
//
// The mutex is a kernel-held file lock (flock(2) on Unix, LockFileEx on
// Windows), so a crashed holder releases it implicitly. It is per run, so
// unrelated runs never serialize against each other, and it is non-blocking:
// a contended acquire fails fast as STORE_LOCKED, exactly like the directory
// contention it replaces.
type acquireMu struct {
	f *os.File
}

// acquireRunMu tries to take the acquire mutex for run id. It never blocks:
// contention is reported as errAcquireMuContention so the caller can surface
// it as ordinary lock contention. The run directory must already exist and
// have passed the store's validation; the mutex file lives inside it.
func acquireRunMu(root interface {
	OpenFile(name string, flag int, perm os.FileMode) (*os.File, error)
}, id string) (*acquireMu, error) {
	path := path.Join(runsDirName, id, acquireMuName)
	f, err := root.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lockAcquireMu(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &acquireMu{f: f}, nil
}

// release unlocks and closes the mutex. Unlocking an already-released mutex
// is a programming error caught by the second call returning an error; the
// caller still propagates that error rather than swallowing it.
func (m *acquireMu) release() error {
	if m == nil || m.f == nil {
		return nil
	}
	f := m.f
	m.f = nil
	uerr := unlockAcquireMu(f)
	cerr := f.Close()
	if uerr != nil {
		return uerr
	}
	return cerr
}

// acquireRunMuError classifies a failure to acquire the mutex. Contention is
// STORE_LOCKED, matching the contention semantics of the lock directory;
// anything else is an I/O failure.
func acquireRunMuError(op string, err error) error {
	if errors.Is(err, errAcquireMuContention) {
		return newError(domain.ErrorKindStoreLocked, op, "run acquire mutex is held by another process", err)
	}
	return newError(domain.ErrorKindStoreIOFailed, op, "failed to take the run acquire mutex", err)
}
