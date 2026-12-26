//go:build !windows

package runstore

import (
	"errors"
	"os"
	"syscall"
)

// lockAcquireMu takes an exclusive, non-blocking flock on the mutex file.
// flock is associated with the open file description, so the kernel
// releases it automatically when the last descriptor for the file is
// closed, including on process death; a crashed holder can never wedge the
// run the way a leaked POSIX record lock held on a shared description would.
func lockAcquireMu(f *os.File) error {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return nil
	}
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return errAcquireMuContention
	}
	return err
}

// unlockAcquireMu drops the flock. The descriptor is closed by the caller.
func unlockAcquireMu(f *os.File) error {
	// Closing the descriptor would drop the lock as well; the explicit
	// LOCK_UN makes the release point deterministic instead of relying on
	// garbage-collection timing of the *os.File.
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}
