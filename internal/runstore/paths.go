package runstore

import (
	"crypto/rand"
	"encoding/hex"
	"path"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// Internal durable-state names below the state root. Run identifiers are
// validated single path segments, so joining them can never escape runs/.
// All paths passed to os.Root methods use forward slashes, which both POSIX
// and Windows accept inside an os.Root.
const (
	runsDirName            = "runs"
	recordFileName         = "run.json"
	resourcesFileName      = "resources.json"
	eventsFileName         = "events.jsonl"
	eventsPreviousFileName = "events.previous.jsonl"
	lockDirName            = "lock"
	// lockOwnerFileName holds the random ownership token inside a lock
	// directory. Only the handle whose token matches may remove the
	// directory, so a stale or reclaimed lock can never delete a live
	// holder's lock.
	lockOwnerFileName = "owner"
	tempFilePrefix    = ".skewdeploy-"
	tempFileSuffix    = ".tmp"
)

// validateRunID validates one run identifier for use as a directory name and
// returns the normalized identifier.
func validateRunID(op, runID string) (string, error) {
	id, err := domain.NormalizeRunID(runID)
	if err != nil {
		return "", newError(domain.ErrorKindInvalidRunID, op, "invalid run id", err)
	}
	return id, nil
}

// runDir returns the root-relative path of one run directory.
func runDir(runID string) string { return path.Join(runsDirName, runID) }

// lockDirPath returns the root-relative path of the cross-process lock.
func lockDirPath(runID string) string { return path.Join(runsDirName, runID, lockDirName) }

// reclaimedLockPath returns a unique path to move a stale lock directory
// aside to during lease reclamation. Moving it aside is what lets one
// reclaimer prove it removed the original: a contender that loses the rename
// race sees the source path gone and must win the subsequent Mkdir instead.
func reclaimedLockPath(runID string) (string, error) {
	token, err := randomToken()
	if err != nil {
		return "", err
	}
	return path.Join(runDir(runID), lockDirName+".reclaim-"+token), nil
}

// tempFileName returns a fresh, unpredictable temp file name for one atomic
// write attempt inside a run directory. The caller creates it with
// O_CREATE|O_EXCL so the name can never collide with an existing file.
func tempFileName() (string, error) {
	token, err := randomToken()
	if err != nil {
		return "", err
	}
	return tempFilePrefix + token + tempFileSuffix, nil
}

// randomToken returns one unpredictable 32-character hex token. It backs both
// atomic-write temp names and lock-directory ownership tokens.
func randomToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
