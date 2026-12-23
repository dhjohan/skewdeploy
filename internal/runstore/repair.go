package runstore

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"path"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// LedgerRepair reports what one RepairLedger call did. The zero value means
// the ledger was already healthy and no byte was written.
type LedgerRepair struct {
	// RunID is the run the repair operated on.
	RunID string
	// TruncatedBytes is the number of tail bytes dropped, which is 0 when no
	// incomplete final line was present. A ledger whose only line was torn
	// reports its whole content as truncated and RemovedActive as true.
	TruncatedBytes int64
	// RemovedActive reports that the active ledger file was removed rather
	// than rewritten. A present-but-empty active ledger is a torn creation,
	// and a single torn line leaves no valid content to retain.
	RemovedActive bool
	// LastSeq is the last retained sequence number across both ledger files
	// after the repair, or 0 when no event is retained. It is the caller's
	// resume point: the next append must carry LastSeq+1.
	LastSeq uint64
}

// RepairLedger recovers a run whose event ledger ends in an incomplete final
// line, which is the durable shape left by a crash between the append's write
// and its sync. The whole repair runs while the per-run lock is held, and it
// requires the run's record, so it can never bring a run into existence.
//
// The repair is deterministic and idempotent. It drops at most the one
// incomplete final line: the retained prefix is validated with exactly the
// code ReadEvents uses, so a successful repair produces a state ReadEvents
// accepts, and a corrupt interior line, a tampered newline-terminated tail,
// or a corrupt rotated-out file is a classified failure with no byte changed.
// Reads themselves never repair, so an unrepaired crash still fails closed.
//
// The repair is not a run event: no event is appended, because recovery is
// infrastructure and appending would silently shift the retained sequence.
// The commit is the same atomic temp-write, sync, rename, and directory-sync
// sequence the record path uses, so a crash during repair leaves either the
// pre-repair or the post-repair state, both of which are valid inputs to a
// re-run.
// Repair is fenced like every other write: the caller must hold the run's
// current lease, or no lease when the run was never leased, so recovery after
// a crash is AcquireLease first and RepairLedger second.
func (s *Store) RepairLedger(ctx context.Context, runID string, lease *domain.Lease) (LedgerRepair, error) {
	ctx = contextOrBackground(ctx) //nolint:contextcheck // nil tolerance is deliberate: a nil context must not panic or silently wait forever
	if err := s.admit(opRepairLedger); err != nil {
		return LedgerRepair{}, err
	}
	defer s.release()
	id, err := validateRunID(opRepairLedger, runID)
	if err != nil {
		return LedgerRepair{}, err
	}
	lock, err := s.withLock(ctx, id, opRepairLedger, false, leaseHolderOf(lease), false)
	if err != nil {
		return LedgerRepair{}, err
	}
	report, rerr := s.repairLedgerLocked(id, lease)
	uerr := lock.Unlock()
	if rerr != nil {
		return LedgerRepair{}, rerr
	}
	return report, uerr
}

// repairLedgerLocked performs the repair while the per-run lock is held.
func (s *Store) repairLedgerLocked(id string, lease *domain.Lease) (LedgerRepair, error) {
	if _, err := s.requireRunDirAndRecord(id, opRepairLedger); err != nil {
		return LedgerRepair{}, err
	}
	rec, err := s.readRecordLocked(id, opRepairLedger)
	if err != nil {
		return LedgerRepair{}, err
	}
	if err := fencedWriteGuard(rec.Lease, lease, s.now(), opRepairLedger); err != nil {
		return LedgerRepair{}, err
	}
	dir := runDir(id)
	maxFile := s.ledgerFileMaxBytes()
	previous, err := s.readOptionalFile(dir, eventsPreviousFileName, maxFile, opRepairLedger)
	if err != nil {
		return LedgerRepair{}, err
	}
	active, err := s.readOptionalFile(dir, eventsFileName, maxFile, opRepairLedger)
	if err != nil {
		return LedgerRepair{}, err
	}
	report := LedgerRepair{RunID: id}

	// A torn tail can only ever be in the active file. Rotation happens
	// before an append, and the append path refuses to proceed while the tail
	// is torn, so a rotation can never carry a torn tail into the previous
	// file; a corrupt previous file is therefore always fatal.
	if active == nil {
		events, derr := s.decodeRunLedgers(previous, nil, opRepairLedger)
		if derr != nil {
			return LedgerRepair{}, derr
		}
		report.LastSeq = lastSeqOf(events)
		return report, nil
	}
	if len(active) == 0 {
		if err := s.removeTornLedger(dir); err != nil {
			return LedgerRepair{}, err
		}
		report.RemovedActive = true
		events, derr := s.decodeRunLedgers(previous, nil, opRepairLedger)
		if derr != nil {
			return LedgerRepair{}, derr
		}
		report.LastSeq = lastSeqOf(events)
		return report, nil
	}

	prefix := active
	if active[len(active)-1] != '\n' {
		// The only repairable damage: drop the bytes after the last complete
		// newline. Everything before it is retained, so at most one line is
		// ever removed.
		prefix = active[:bytes.LastIndexByte(active, '\n')+1]
	}
	retained := prefix
	if len(retained) == 0 {
		// No complete line survived. An empty active file is corruption to
		// the read path, so validate the repaired state as an absent file.
		retained = nil
	}
	events, derr := s.decodeRunLedgers(previous, retained, opRepairLedger)
	if derr != nil {
		return LedgerRepair{}, derr
	}
	if len(prefix) == len(active) {
		// Already healthy: no write at all, which is what makes a repeated
		// repair a no-op down to the byte.
		report.LastSeq = lastSeqOf(events)
		return report, nil
	}

	if len(prefix) == 0 {
		if err := s.removeTornLedger(dir); err != nil {
			return LedgerRepair{}, err
		}
		report.RemovedActive = true
	} else if err := s.writeFileAtomic(dir, eventsFileName, prefix, opRepairLedger); err != nil {
		return LedgerRepair{}, err
	}
	report.TruncatedBytes = int64(len(active) - len(prefix))
	report.LastSeq = lastSeqOf(events)
	return report, nil
}

// removeTornLedger removes the active ledger file and syncs the directory.
// Removal, not truncation to zero, is the repaired state because a present
// zero-length ledger is itself classified as corruption.
func (s *Store) removeTornLedger(dir string) error {
	if err := s.root.Remove(path.Join(dir, eventsFileName)); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return newError(domain.ErrorKindStoreIOFailed, opRepairLedger, "failed to remove torn event ledger", err)
	}
	if err := syncDir(s.root, dir); err != nil {
		return newError(domain.ErrorKindStoreIOFailed, opRepairLedger, "failed to sync directory after ledger repair", err)
	}
	return nil
}

// lastSeqOf returns the last retained sequence number, or 0 for no events.
func lastSeqOf(events []domain.RunEvent) uint64 {
	if len(events) == 0 {
		return 0
	}
	return events[len(events)-1].Seq
}
