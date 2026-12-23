package runstore

import (
	"context"
	"errors"
	"io/fs"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// resourceLedgerFile is the durable per-run resource set: one whole-set
// document that is atomically replaced, never appended to. A set is written
// whole because LedgerResource is updated in place (RemovedAt, VerifiedRemoved,
// CloseError are all fields of the entry), so an append-only file would force
// a merge on every read; and because the set is bounded by
// domain.MaxResourcesPerRun, the whole-set document stays small and has none
// of the torn-tail class the events ledger required a repair for.
type resourceLedgerFile struct {
	SchemaVersion string                  `json:"schemaVersion"`
	Resources     []domain.LedgerResource `json:"resources"`
}

// AddResource records one resource under its stable key before the resource
// exists, and appends the LEDGER_RESOURCE_ADDED audit event in the same
// critical section. Recording before creating is the ordering discipline of
// ADR-9: if the process dies between the two, recovery finds a ledger entry
// with no resource behind it, which is a leak the shutdown path can close,
// rather than a resource with no ledger entry, which leaks invisibly.
//
// The write is fenced: lease must be the lease currently stored in the run's
// record, so a zombie holding an earlier generation gets STALE_LEASE and
// cannot add to a run it no longer owns. A terminal run rejects the write
// with TERMINAL_IMMUTABLE, and a run with no durable record rejects it with
// RECORD_NOT_FOUND. A key that already exists in the set is INVALID_RECORD:
// adding is how a resource comes into existence, so a duplicate key is a
// lifecycle defect and never a silent overwrite.
func (s *Store) AddResource(ctx context.Context, runID string, lease *domain.Lease, res domain.LedgerResource) error {
	ctx = contextOrBackground(ctx) //nolint:contextcheck // nil tolerance is deliberate: a nil context must not panic or silently wait forever
	if err := s.admit(opAddResource); err != nil {
		return err
	}
	defer s.release()
	id, err := validateRunID(opAddResource, runID)
	if err != nil {
		return err
	}
	// Validate the entry before taking the lock: a malformed key or kind is a
	// caller defect, and failing it before the critical section keeps the
	// set-level rules the single place that decides set membership.
	// ValidateNewLedgerResource rather than the general validator: an entry
	// being added is the durable record of a resource that does not exist yet,
	// so an entry that arrives already marked removed is born dead and is
	// rejected here. The general contract still accepts removed entries
	// because the update path must be able to write them.
	if err := domain.ValidateNewLedgerResource(res); err != nil {
		return newError(kindOfRunError(err), opAddResource, "invalid ledger entry", err)
	}
	// create=false: a resource write never creates the run directory. The run
	// must already exist, because recording a resource before its run exists
	// would be the one ordering the ledger exists to prevent.
	lock, err := s.withLock(ctx, id, opAddResource, false, leaseHolderOf(lease), false)
	if err != nil {
		return err
	}
	aerr := s.addResourceLocked(id, lease, res, opAddResource)
	uerr := lock.Unlock()
	if aerr != nil {
		return aerr
	}
	return uerr
}

// addResourceLocked appends one entry to the durable set and the matching
// audit event while the per-run lock is held. op is the caller's operation so
// every failure is labelled with what the caller invoked.
func (s *Store) addResourceLocked(id string, lease *domain.Lease, res domain.LedgerResource, op string) error {
	dir, err := s.requireRunDirAndRecord(id, op)
	if err != nil {
		return err
	}
	// The record assertion, the terminal check, and the lease fence all live in
	// writeResourceSetLocked and run exactly once per write, after the set read:
	// a zombie that cannot pass the fence changes nothing, so evaluating the
	// fence earlier would only decode the record twice for the same decision.
	set, err := readResourcesLocked(s, dir, op)
	if err != nil {
		return err
	}
	set = append(set, res)
	if err := writeResourceSetLocked(s, id, dir, op, lease, set); err != nil {
		return err
	}
	return s.appendResourceEventLocked(id, op, lease, domain.RunEventResourceAdded,
		"key="+res.Key+" kind="+res.Kind)
}

// RemoveResource marks one ledger entry removed after verified cleanup. The
// verification flag is the caller's proof that the resource itself is gone;
// the store refuses to mark a removal without it, so an unverified removal
// can never be persisted as cleaning up. The closeErr, when non-nil, is
// recorded on the entry as the reason the cleanup was imperfect: a shutdown
// records what it could not verify instead of dropping the resource.
//
// closeErr is untrusted runtime text: the store bounds its message
// (MaxEventDetailLen) but never sanitizes it, because the store has no
// redaction seam and ReportError carries no redaction flag. The caller MUST
// pass an already-redacted error — the same contract Manager.Finish's reason
// follows — because durable state is copied into reports and issues. An
// error that has not been through redact is a caller defect.
//
// Marking a removal is idempotent: an entry that is already removed is a
// no-op with no second audit event, because the durable entry already records
// the removal and a retried close after a crash must not duplicate history.
// Removing a key the set does not contain is INVALID_RECORD, never a silent
// success.
func (s *Store) RemoveResource(ctx context.Context, runID string, lease *domain.Lease, key string,
	removedAt time.Time, verified bool, closeErr *domain.ReportError) error {
	ctx = contextOrBackground(ctx) //nolint:contextcheck // nil tolerance is deliberate: a nil context must not panic or silently wait forever
	if err := s.admit(opRemoveResource); err != nil {
		return err
	}
	defer s.release()
	id, err := validateRunID(opRemoveResource, runID)
	if err != nil {
		return err
	}
	if !verified {
		return newError(domain.ErrorKindInvalidRecord, opRemoveResource,
			"removing a ledger entry requires verified cleanup", nil)
	}
	if removedAt.IsZero() {
		return newError(domain.ErrorKindInvalidRecord, opRemoveResource,
			"removing a ledger entry requires the removal time", nil)
	}
	// create=false, for the same reason as AddResource: a removal can never
	// bring a run directory into existence.
	lock, err := s.withLock(ctx, id, opRemoveResource, false, leaseHolderOf(lease), false)
	if err != nil {
		return err
	}
	rerr := s.removeResourceLocked(id, lease, key, removedAt, closeErr, opRemoveResource)
	uerr := lock.Unlock()
	if rerr != nil {
		return rerr
	}
	return uerr
}

// removeResourceLocked marks one entry removed and appends the audit event
// while the per-run lock is held.
func (s *Store) removeResourceLocked(id string, lease *domain.Lease, key string,
	removedAt time.Time, closeErr *domain.ReportError, op string) error {
	dir, err := s.requireRunDirAndRecord(id, op)
	if err != nil {
		return err
	}
	// Ownership is proven before the already-removed early return, not only
	// inside the write path. A retried removal of a recorded entry is an
	// idempotent success for the holder that recorded it, but a stale holder
	// must still be refused: returning nil here for a zombie would hand a
	// generation that was fenced out a success signal for a removal it does
	// not own. writeResourceSetLocked re-checks both rules on the path that
	// mutates, where the check is on the only path that writes.
	if err := s.assertLedgerWritable(id, lease, op); err != nil {
		return err
	}
	set, err := readResourcesLocked(s, dir, op)
	if err != nil {
		return err
	}
	found := false
	for i := range set {
		if set[i].Key != key {
			continue
		}
		if set[i].RemovedAt != nil {
			// Already recorded: the removal is durable, so a retried close
			// after a crash must succeed without duplicating the event.
			return nil
		}
		removed := removedAt.UTC()
		set[i].RemovedAt = &removed
		set[i].VerifiedRemoved = true
		set[i].CloseError = closeErr
		found = true
		break
	}
	if !found {
		return newError(domain.ErrorKindInvalidRecord, op,
			"ledger entry not found in the resource set", nil)
	}
	if err := writeResourceSetLocked(s, id, dir, op, lease, set); err != nil {
		return err
	}
	return s.appendResourceEventLocked(id, op, lease, domain.RunEventResourceRemove,
		"key="+key+" verified=true")
}

// ReadResources reads the durable resource set. A run that has no
// resources.json has an empty set, because recording zero resources is a
// legitimate state; a resources.json that is present but unusable is
// corruption and fails closed with INVALID_RECORD, so a damaged file can
// never read as "the run has no resources".
func (s *Store) ReadResources(ctx context.Context, runID string) ([]domain.LedgerResource, error) {
	ctx = contextOrBackground(ctx) //nolint:contextcheck // nil tolerance is deliberate: a nil context must not panic or silently wait forever
	if err := s.admit(opReadResources); err != nil {
		return nil, err
	}
	defer s.release()
	id, err := validateRunID(opReadResources, runID)
	if err != nil {
		return nil, err
	}
	lock, err := s.readLock(ctx, id, opReadResources)
	if err != nil {
		return nil, err
	}
	dir, derr := s.requireRunDirAndRecord(id, opReadResources)
	if derr != nil {
		// The lock is released on the error path too: leaking it here would
		// wedge every later operation on the run in this store (the
		// in-process token is never returned) and leave the cross-process
		// directory on disk, which is exactly the damaged-state recovery
		// scenario this read exists for.
		if lock != nil {
			if uerr := lock.Unlock(); uerr != nil {
				return nil, errors.Join(derr, uerr)
			}
		}
		return nil, derr
	}
	set, rerr := readResourcesLocked(s, dir, opReadResources)
	var uerr error
	if lock != nil {
		uerr = lock.Unlock()
	}
	if rerr != nil {
		return nil, rerr
	}
	return set, uerr
}

// assertLedgerWritable checks the two guards that are not the lease fence:
// the run must not be terminal, and the presented lease must be the one the
// record currently stores. A terminal run releases its lease when it writes
// the terminal record, which would otherwise leave the fence silent for an
// unleased caller, so the terminal check is explicit here rather than
// implied by fencing.
func (s *Store) assertLedgerWritable(id string, lease *domain.Lease, op string) error {
	rec, err := s.readRecordLocked(id, op)
	if err != nil {
		return err
	}
	if rec.Status.IsTerminal() {
		return newError(domain.ErrorKindTerminalImmutable, op,
			"a terminal run cannot record resources", nil)
	}
	return fencedWriteGuard(rec.Lease, lease, s.now(), op)
}

// readResourcesLocked decodes the durable resource set. The store-relative
// directory is passed so both the public read and the transaction halves use
// one decode path with one classification behaviour.
//
// Existence is decided by a bounded stat, not by the read: a genuinely absent
// ledger is an empty set, while a present zero-length file is corruption. The
// two are deliberately not collapsed, because a zero-length durable file is
// the same failure mode as a truncated one.
func readResourcesLocked(s *Store, dir, op string) ([]domain.LedgerResource, error) {
	if _, err := s.inspectStateFile(dir, resourcesFileName, op); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	data, err := s.readFileBounded(dir, resourcesFileName, s.maxLedgerBytes, op)
	if err != nil {
		return nil, err
	}
	var file resourceLedgerFile
	if derr := decodeJSONValue(data, &file); derr != nil {
		return nil, newError(domain.ErrorKindInvalidRecord, op, "resource ledger is corrupt", derr)
	}
	if file.SchemaVersion != domain.LedgerSchemaVersion {
		return nil, newError(domain.ErrorKindInvalidRecord, op,
			"unexpected resource ledger schema version", nil)
	}
	if err := domain.ValidateLedgerResourceSet(file.Resources); err != nil {
		return nil, newError(kindOfRunError(err), op, "resource ledger fails validation", err)
	}
	return file.Resources, nil
}

// writeResourceSetLocked validates and atomically replaces the durable
// resource set while the per-run lock is held. The whole document is
// validated before it is encoded, and the encoded payload is bounded, so an
// out-of-bounds set leaves the previous file byte-identical.
func writeResourceSetLocked(s *Store, id, dir, op string, lease *domain.Lease,
	set []domain.LedgerResource) error {
	if err := s.assertLedgerWritable(id, lease, op); err != nil {
		return err
	}
	if err := domain.ValidateLedgerResourceSet(set); err != nil {
		return newError(kindOfRunError(err), op, "invalid resource set", err)
	}
	payload, err := encodeJSONLine(resourceLedgerFile{
		SchemaVersion: domain.LedgerSchemaVersion,
		Resources:     set,
	})
	if err != nil {
		return newError(domain.ErrorKindStoreIOFailed, op, "failed to encode resource ledger", err)
	}
	if int64(len(payload)) > s.maxLedgerBytes {
		return newError(domain.ErrorKindCaptureLimit, op, "encoded resource ledger exceeds the size bound", nil)
	}
	return s.writeFileAtomic(dir, resourcesFileName, payload, op)
}

// appendResourceEventLocked appends one ledger audit event through the same
// locked append path the public AppendEvent uses, so sequence contiguity,
// rotation, and the fence check are identical on this path. op is threaded all
// the way down: every failure the event chain can produce — the ledger state
// read, the line parse, the fence against the durable lease — surfaces under
// the operation the caller invoked, never as append-event.
func (s *Store) appendResourceEventLocked(id, op string, lease *domain.Lease,
	typ domain.RunEventType, detail string) error {
	state, err := s.ledgerState(runDir(id), op)
	if err != nil {
		return err
	}
	event := domain.RunEvent{
		Seq:      state.LastSeq + 1,
		TS:       s.now().UTC(),
		Type:     typ,
		Detail:   detail,
		Redacted: true,
	}
	if err := validateEventForAppend(event, state.LastSeq); err != nil {
		return newError(domain.ErrorKindInvalidRecord, op, "invalid resource event", err)
	}
	return s.appendLocked(id, lease, event, op)
}

// ReadResources reads the durable resource set while the transaction lock is
// held. It is the locked half of Store.ReadResources.
func (tx *RunTx) ReadResources() ([]domain.LedgerResource, error) {
	return readResourcesLocked(tx.store, tx.dir, opReadResources)
}

// WriteResources atomically replaces the durable resource set while the
// transaction lock is held, under the transaction's lease. It is the locked
// half of the public resource writes: a caller composing several resource
// changes inside one Mutate validates and writes the whole set once, and
// appends its own events in the order the caller chose.
//
// This is the update primitive, so it does not enforce the creation
// discipline: writing an entry that is already marked removed is legitimate
// here, because removal marking is an update. The creation rule — an entry
// being added is the record of a resource that does not exist yet — belongs to
// AddResource, which rejects born-dead entries.
func (tx *RunTx) WriteResources(set []domain.LedgerResource) error {
	return writeResourceSetLocked(tx.store, tx.runID, tx.dir, opWriteResources, tx.lease, set)
}
