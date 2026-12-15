package runstore

import (
	"context"
	"slices"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// ListRuns returns the sorted ids of all runs that have a durable directory
// below runs/. It is read-only: it takes no lease, creates nothing, and reads
// no run state. It fails closed rather than listing around damage — an entry
// that is not a valid run directory (a symlink, a regular file, or a name that
// is not a valid run id) is a classified error, never silently skipped,
// because a listing that drops entries would misreport the durable state. An
// empty store returns an empty list, not an error.
func (s *Store) ListRuns(ctx context.Context) ([]string, error) {
	ctx = contextOrBackground(ctx) //nolint:contextcheck // nil tolerance is deliberate: a nil context must not panic or silently wait forever
	if err := s.admit(opListRuns); err != nil {
		return nil, err
	}
	defer s.release()
	if err := ctx.Err(); err != nil {
		return nil, classifyContext(opListRuns, err)
	}
	// The runs directory is created by Open and never removed, so an open
	// failure here is external damage to the state root, not a missing store.
	dir, err := s.root.Open(runsDirName)
	if err != nil {
		return nil, newError(domain.ErrorKindStoreIOFailed, opListRuns, "failed to read the runs directory", err)
	}
	defer func() { _ = dir.Close() }()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return nil, newError(domain.ErrorKindStoreIOFailed, opListRuns, "failed to read the runs directory", err)
	}
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		id, err := validateRunID(opListRuns, entry.Name())
		if err != nil {
			return nil, err
		}
		// DirEntry.Info reports the entry itself (lstat semantics), so a
		// symlinked run directory is rejected by checkRunDirInfo exactly as
		// on every other path below the root.
		info, err := entry.Info()
		if err != nil {
			return nil, newError(domain.ErrorKindStoreIOFailed, opListRuns, detailInspectRunDir, err)
		}
		if err := checkRunDirInfo(info, opListRuns); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, nil
}
