//go:build windows

package runstore

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// lockAcquireMu takes an exclusive, fail-fast byte-range lock on the first
// byte of the mutex file. The range lock is mandatory for handle-based
// unlocking and is released on handle close and process death, so a crashed
// holder can never wedge the run.
func lockAcquireMu(f *os.File) error {
	var overlapped windows.Overlapped
	err := windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0,
		&overlapped,
	)
	if err == nil {
		return nil
	}
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_FAILED) {
		return errAcquireMuContention
	}
	return err
}

// unlockAcquireMu releases the byte-range lock. The descriptor is closed by
// the caller.
func unlockAcquireMu(f *os.File) error {
	var overlapped windows.Overlapped
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &overlapped)
}
