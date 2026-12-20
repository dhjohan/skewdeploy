package runstore

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// testTTL is the lease lifetime used by the fencing tests; the clock is
// advanced explicitly, never slept on.
const testTTL = time.Hour

// newLeasedStore returns a store with an injected, manually advanced clock,
// plus a pointer to that clock's current instant.
func newClockedStore(t *testing.T) (*Store, string, *time.Time) {
	t.Helper()
	s, root := newTestStore(t, Options{})
	now := testTime()
	s.now = func() time.Time { return now }
	return s, root, &now
}

// plantStaleLockDir simulates a crashed process: its lock directory is still
// on disk and nothing will ever call Unlock.
func plantStaleLockDir(t *testing.T, root, id string) {
	t.Helper()
	if err := os.Mkdir(filepath.Join(runDirOnDisk(root, id), lockDirName), 0o700); err != nil {
		t.Fatalf("Mkdir(lock) = %v, want nil", err)
	}
}

// finishRun writes the terminal record for the shared test run, which is how
// a started run gives up its lease. The run id is the package's testRunID; it
// is not a parameter because every caller finishes that same run.
func finishRun(t *testing.T, s *Store, lease *domain.Lease) {
	t.Helper()
	rec, err := s.ReadRecord(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadRecord = %v, want nil", err)
	}
	rec.Status = domain.RunStatusCompleted
	rec.Terminal = &domain.TerminalRecord{
		Outcome:    domain.RunOutcomeCompleted,
		FinishedAt: rec.UpdatedAt.Add(time.Minute),
	}
	rec.Lease = nil
	rec.UpdatedAt = rec.Terminal.FinishedAt
	if err := s.WriteRecord(testBackground, testRunID, lease, rec); err != nil {
		t.Fatalf("WriteRecord(terminal) = %v, want nil", err)
	}
}

func TestAcquireLeaseCreatesGenerationOneRecordAndEvent(t *testing.T) {
	t.Parallel()

	s, _, now := newClockedStore(t)
	if err := s.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	lease, err := s.AcquireLease(testBackground, testRunID, testHolder, testTTL)
	if err != nil {
		t.Fatalf("AcquireLease = %v, want nil", err)
	}
	if lease.Generation != 1 || lease.Holder != testHolder {
		t.Fatalf("lease = %+v, want generation 1 holder-1", lease)
	}
	if !lease.AcquiredAt.Equal(*now) || !lease.LastHeartbeatAt.Equal(*now) || !lease.ExpiresAt.Equal(now.Add(testTTL)) {
		t.Fatalf("lease timestamps = %+v, want the injected clock's instant", lease)
	}

	rec, err := s.ReadRecord(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadRecord = %v, want nil", err)
	}
	if rec.Lease == nil || rec.Lease.Generation != 1 {
		t.Fatalf("record lease = %+v, want generation 1", rec.Lease)
	}
	events, err := s.ReadEvents(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(events) != 1 || events[0].Type != domain.RunEventLeaseAcquired || events[0].Seq != 1 {
		t.Fatalf("events = %+v, want one LEASE_ACQUIRED at seq 1", events)
	}
}

func TestAcquireLeaseOnMissingRunIsRecordNotFound(t *testing.T) {
	t.Parallel()

	s, _, _ := newClockedStore(t)
	_, err := s.AcquireLease(testBackground, testRunID, testHolder, testTTL)
	requireKind(t, err, domain.ErrorKindRecordNotFound)
}

func TestAcquireLeaseBySecondHolderIsNotOwned(t *testing.T) {
	t.Parallel()

	s, _, _ := newClockedStore(t)
	if err := s.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	if _, err := s.AcquireLease(testBackground, testRunID, testHolder, testTTL); err != nil {
		t.Fatalf("AcquireLease = %v, want nil", err)
	}
	_, err := s.AcquireLease(testBackground, testRunID, "holder-2", testTTL)
	requireKind(t, err, domain.ErrorKindLeaseNotOwned)

	rec, rerr := s.ReadRecord(testBackground, testRunID)
	if rerr != nil {
		t.Fatalf("ReadRecord = %v, want nil", rerr)
	}
	if rec.Lease == nil || rec.Lease.Holder != testHolder || rec.Lease.Generation != 1 {
		t.Fatalf("record lease = %+v, want the original holder's generation 1 lease untouched", rec.Lease)
	}
}

func TestAcquireLeaseSameHolderIsIdempotent(t *testing.T) {
	t.Parallel()

	s, _, _ := newClockedStore(t)
	if err := s.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	first, err := s.AcquireLease(testBackground, testRunID, testHolder, testTTL)
	if err != nil {
		t.Fatalf("AcquireLease = %v, want nil", err)
	}
	second, err := s.AcquireLease(testBackground, testRunID, testHolder, testTTL)
	if err != nil {
		t.Fatalf("repeated AcquireLease = %v, want nil (idempotent retry)", err)
	}
	if *first != *second {
		t.Fatalf("lease changed across an idempotent re-acquire: %+v vs %+v", first, second)
	}
	events, err := s.ReadEvents(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(events) != 1 {
		t.Fatalf("events = %+v, want only the original acquisition event", events)
	}
}

func TestAcquireLeaseOnTerminalRunIsImmutable(t *testing.T) {
	t.Parallel()

	s, _, _ := newClockedStore(t)
	if err := s.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	lease, err := s.AcquireLease(testBackground, testRunID, testHolder, testTTL)
	if err != nil {
		t.Fatalf("AcquireLease = %v, want nil", err)
	}
	finishRun(t, s, lease)

	_, err = s.AcquireLease(testBackground, testRunID, "holder-2", testTTL)
	requireKind(t, err, domain.ErrorKindTerminalImmutable)
}

func TestHeartbeatExtendsExpiryAndAppendsEvent(t *testing.T) {
	t.Parallel()

	s, _, now := newClockedStore(t)
	if err := s.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	lease, err := s.AcquireLease(testBackground, testRunID, testHolder, testTTL)
	if err != nil {
		t.Fatalf("AcquireLease = %v, want nil", err)
	}
	*now = now.Add(10 * time.Minute)
	if err := s.Heartbeat(testBackground, testRunID, lease, testTTL); err != nil {
		t.Fatalf("Heartbeat = %v, want nil", err)
	}

	rec, err := s.ReadRecord(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadRecord = %v, want nil", err)
	}
	if rec.Lease.Generation != 1 {
		t.Fatalf("generation = %d, want 1 (a heartbeat never bumps the fencing token)", rec.Lease.Generation)
	}
	if !rec.Lease.LastHeartbeatAt.Equal(*now) || !rec.Lease.ExpiresAt.Equal(now.Add(testTTL)) {
		t.Fatalf("lease = %+v, want heartbeat and expiry advanced by the injected clock", rec.Lease)
	}
	events, err := s.ReadEvents(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(events) != 2 || events[1].Type != domain.RunEventLeaseHeartbeat || events[1].Seq != 2 {
		t.Fatalf("events = %+v, want LEASE_ACQUIRED then LEASE_HEARTBEAT", events)
	}
}

func TestHeartbeatAfterExpiryIsLeaseExpired(t *testing.T) {
	t.Parallel()

	s, _, now := newClockedStore(t)
	if err := s.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	lease, err := s.AcquireLease(testBackground, testRunID, testHolder, testTTL)
	if err != nil {
		t.Fatalf("AcquireLease = %v, want nil", err)
	}
	*now = now.Add(2 * testTTL)
	requireKind(t, s.Heartbeat(testBackground, testRunID, lease, testTTL), domain.ErrorKindLeaseExpired)
}

func TestLeaseExpiryBoundaryIsExact(t *testing.T) {
	t.Parallel()

	s, _, now := newClockedStore(t)
	if err := s.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	lease, err := s.AcquireLease(testBackground, testRunID, testHolder, testTTL)
	if err != nil {
		t.Fatalf("AcquireLease = %v, want nil", err)
	}
	// One instant before expiry the lease still fences writes in. Appends,
	// not heartbeats, are used here because a heartbeat renews the expiry it
	// would otherwise be measuring.
	*now = lease.ExpiresAt.Add(-time.Nanosecond)
	if err := s.AppendEvent(testBackground, testRunID, lease, testEvent(2)); err != nil {
		t.Fatalf("AppendEvent just before expiry = %v, want nil", err)
	}
	// At the expiry instant itself the lease is gone.
	*now = lease.ExpiresAt
	requireKind(t, s.AppendEvent(testBackground, testRunID, lease, testEvent(3)), domain.ErrorKindLeaseExpired)
}

// TestReclaimExpiredLeaseBumpsGeneration is the crash-recovery path: the old
// holder's lease lapses, a new holder acquires the next generation, and every
// write the zombie still tries is fenced.
func TestReclaimExpiredLeaseBumpsGeneration(t *testing.T) {
	t.Parallel()

	s, _, now := newClockedStore(t)
	if err := s.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	old, err := s.AcquireLease(testBackground, testRunID, testHolder, testTTL)
	if err != nil {
		t.Fatalf("AcquireLease = %v, want nil", err)
	}
	*now = now.Add(2 * testTTL)

	reclaimed, err := s.AcquireLease(testBackground, testRunID, "holder-2", testTTL)
	if err != nil {
		t.Fatalf("AcquireLease after expiry = %v, want nil", err)
	}
	if reclaimed.Generation != old.Generation+1 {
		t.Fatalf("generation = %d, want %d", reclaimed.Generation, old.Generation+1)
	}
	events, err := s.ReadEvents(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(events) != 3 || events[1].Type != domain.RunEventLeaseReclaimed || events[2].Type != domain.RunEventLeaseAcquired {
		t.Fatalf("events = %+v, want ACQUIRED, RECLAIMED, ACQUIRED contiguous", events)
	}
	for i, e := range events {
		if e.Seq != uint64(i+1) {
			t.Fatalf("events[%d].Seq = %d, want %d", i, e.Seq, i+1)
		}
	}

	// The zombie's writes are all fenced, on every mutating path.
	requireKind(t, s.AppendEvent(testBackground, testRunID, old, testEvent(4)), domain.ErrorKindStaleLease)
	requireKind(t, s.Heartbeat(testBackground, testRunID, old, testTTL), domain.ErrorKindStaleLease)
	requireKind(t, s.Mutate(testBackground, testRunID, old, func(tx *RunTx) error {
		return tx.AppendEvent(testEvent(4))
	}), domain.ErrorKindStaleLease)
	_, rerr := s.RepairLedger(testBackground, testRunID, old)
	requireKind(t, rerr, domain.ErrorKindStaleLease)
	requireKind(t, s.ReleaseLease(testBackground, testRunID, old), domain.ErrorKindStaleLease)

	// The new holder can write.
	if err := s.AppendEvent(testBackground, testRunID, reclaimed, testEvent(4)); err != nil {
		t.Fatalf("AppendEvent with the reclaimed lease = %v, want nil", err)
	}
}

// TestStaleLockDirIsReclaimedAfterCrash is the finding itself: a crashed
// process leaves its lock directory behind, and without reclamation the run is
// wedged forever.
func TestStaleLockDirIsReclaimedAfterCrash(t *testing.T) {
	t.Parallel()

	s, root, now := newClockedStore(t)
	if err := s.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	old, err := s.AcquireLease(testBackground, testRunID, testHolder, testTTL)
	if err != nil {
		t.Fatalf("AcquireLease = %v, want nil", err)
	}
	plantStaleLockDir(t, root, testRunID)

	// While the lease is valid the stale directory is genuine contention.
	_, err = s.AcquireLease(testBackground, testRunID, "holder-2", testTTL)
	requireKind(t, err, domain.ErrorKindStoreLocked)

	*now = now.Add(2 * testTTL)
	reclaimed, err := s.AcquireLease(testBackground, testRunID, "holder-2", testTTL)
	if err != nil {
		t.Fatalf("AcquireLease with a stale lock dir and an expired lease = %v, want nil", err)
	}
	if reclaimed.Generation != old.Generation+1 {
		t.Fatalf("generation = %d, want %d", reclaimed.Generation, old.Generation+1)
	}
	// The lock directory is gone after the acquisition completed, so the run
	// is not left locked, and no reclaim-aside directory was left behind.
	entries, err := os.ReadDir(runDirOnDisk(root, testRunID))
	if err != nil {
		t.Fatalf("ReadDir = %v, want nil", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), lockDirName) {
			t.Fatalf("leftover lock artefact %q after reclamation", e.Name())
		}
	}
	// A subsequent acquisition by another live holder is ordinary contention.
	_, err = s.AcquireLease(testBackground, testRunID, "holder-3", testTTL)
	requireKind(t, err, domain.ErrorKindLeaseNotOwned)
}

// openSharedRootStores opens two stores on one shared root, applying the same
// cleanup newTestStore applies: the run tree is removed explicitly before
// TempDir's own RemoveAll walks it, because on Windows a directory whose
// entries were just unlinked can still read as non-empty while the OS unwinds
// the asynchronous unlink.
func openSharedRootStores(t *testing.T) (*Store, *Store, string) {
	t.Helper()
	root := t.TempDir()
	s1, err := Open(root, Options{})
	if err != nil {
		t.Fatalf("Open(s1) = %v, want nil", err)
	}
	s2, err := Open(root, Options{})
	if err != nil {
		t.Fatalf("Open(s2) = %v, want nil", err)
	}
	t.Cleanup(func() {
		_ = s1.Close(testBackground)
		_ = s2.Close(testBackground)
		_ = os.RemoveAll(filepath.Join(root, runsDirName))
	})
	return s1, s2, root
}

func TestReclaimLockDirRaceHasOneWinner(t *testing.T) {
	t.Parallel()

	s1, s2, root := openSharedRootStores(t)

	now := testTime()
	s1.now = func() time.Time { return now }
	s2.now = func() time.Time { return now }
	if err := s1.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	old, err := s1.AcquireLease(testBackground, testRunID, testHolder, testTTL)
	if err != nil {
		t.Fatalf("AcquireLease = %v, want nil", err)
	}
	plantStaleLockDir(t, root, testRunID)
	now = now.Add(2 * testTTL)

	// Both processes find the lease expired and contend for the same stale
	// directory; exactly one may hold it, and the loser must learn that
	// instead of writing into the run.
	lease2, err := s2.AcquireLease(testBackground, testRunID, "holder-2", testTTL)
	if err != nil {
		t.Fatalf("second AcquireLease = %v, want nil", err)
	}
	_, err = s1.AcquireLease(testBackground, testRunID, testHolder, testTTL)
	requireKind(t, err, domain.ErrorKindLeaseNotOwned)
	requireKind(t, s1.AppendEvent(testBackground, testRunID, old, testEvent(99)), domain.ErrorKindStaleLease)
	if lease2.Generation != old.Generation+1 {
		t.Fatalf("generation = %d, want %d", lease2.Generation, old.Generation+1)
	}
}

// TestEveryMutatingMethodIsFenced is the canonical fencing table. When you
// add a mutating store method, add it here: if it is not fenced, this test
// fails. A zombie holding an earlier generation must get STALE_LEASE on every
// mutating path, and no fenced attempt may change durable state.
func TestEveryMutatingMethodIsFenced(t *testing.T) {
	t.Parallel()

	s, _, now := newClockedStore(t)
	if err := s.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	old, err := s.AcquireLease(testBackground, testRunID, testHolder, testTTL)
	if err != nil {
		t.Fatalf("AcquireLease = %v, want nil", err)
	}
	*now = now.Add(2 * testTTL)
	reclaimed, err := s.AcquireLease(testBackground, testRunID, "holder-2", testTTL)
	if err != nil {
		t.Fatalf("AcquireLease after expiry = %v, want nil", err)
	}
	current, err := s.ReadRecord(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadRecord = %v, want nil", err)
	}
	// Seed a resource set with the current lease so the zombie's resource
	// writes have something durable to fail against: a fenced rejection that
	// changed the set would be indistinguishable from a successful write.
	// The seeded entry is also marked removed, so the zombie's remove-resource
	// case exercises the already-removed idempotent path: ownership must be
	// proven before that early return, or the zombie gets a nil success for a
	// removal it does not own. The dedicated case is
	// TestRemoveResourceFencesAnAlreadyRemovedEntry.
	if err := s.AddResource(testBackground, testRunID, reclaimed, testLedgerResource(t)); err != nil {
		t.Fatalf("AddResource with the current lease = %v, want nil", err)
	}
	if err := s.RemoveResource(testBackground, testRunID, reclaimed, testLedgerResource(t).Key,
		now.Add(time.Minute), true, nil); err != nil {
		t.Fatalf("RemoveResource with the current lease = %v, want nil", err)
	}
	seeded, err := s.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}

	calls := map[string]func() error{
		"write-record": func() error {
			return s.WriteRecord(testBackground, testRunID, old, current)
		},
		"append-event": func() error {
			return s.AppendEvent(testBackground, testRunID, old, testEvent(99))
		},
		"tx-write-record": func() error {
			return s.Mutate(testBackground, testRunID, old, func(tx *RunTx) error {
				return tx.WriteRecord(current)
			})
		},
		"tx-append-event": func() error {
			return s.Mutate(testBackground, testRunID, old, func(tx *RunTx) error {
				return tx.AppendEvent(testEvent(99))
			})
		},
		"repair-ledger": func() error {
			_, err := s.RepairLedger(testBackground, testRunID, old)
			return err
		},
		"heartbeat": func() error {
			return s.Heartbeat(testBackground, testRunID, old, testTTL)
		},
		"release-lease": func() error {
			return s.ReleaseLease(testBackground, testRunID, old)
		},
		"add-resource": func() error {
			return s.AddResource(testBackground, testRunID, old, domain.LedgerResource{
				Key:       secondResourceKey,
				Kind:      testResourceKind,
				CreatedAt: testTime(),
			})
		},
		"remove-resource": func() error {
			return s.RemoveResource(testBackground, testRunID, old,
				"volume:0123456789abcdef", testTime().Add(time.Minute), true, nil)
		},
	}
	for name, call := range calls {
		requireKind(t, call(), domain.ErrorKindStaleLease)
		_ = name
	}

	// Nothing the zombie tried landed: the record is still the reclaimed
	// lease, the resource set is still the one the current holder seeded,
	// and the ledger holds only the two acquisitions, the reclaim, the
	// seeded resource events, and nothing the zombie attempted.
	after, err := s.ReadRecord(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadRecord = %v, want nil", err)
	}
	if !reflect.DeepEqual(after, current) {
		t.Fatalf("record changed under a fenced write:\nbefore %+v\nafter  %+v", current, after)
	}
	afterSet, err := s.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	if !reflect.DeepEqual(afterSet, seeded) {
		t.Fatalf("resource set changed under a fenced write:\nbefore %+v\nafter  %+v", seeded, afterSet)
	}
	events, err := s.ReadEvents(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(events) != 5 {
		t.Fatalf("events = %+v, want only ACQUIRED, RECLAIMED, ACQUIRED, LEDGER_RESOURCE_ADDED, LEDGER_RESOURCE_REMOVED", events)
	}

	// The fence is not a blanket refusal: the current holder still writes.
	// The ledger carries the two acquisitions, the reclaim, and the seeded
	// resource events, so the next sequence is 6.
	if err := s.AppendEvent(testBackground, testRunID, reclaimed, testEvent(6)); err != nil {
		t.Fatalf("AppendEvent with the current lease = %v, want nil", err)
	}
}

func TestAppendWithNilLeaseOnLeasedRunIsNotOwned(t *testing.T) {
	t.Parallel()

	s, _, _ := newClockedStore(t)
	if err := s.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	if _, err := s.AcquireLease(testBackground, testRunID, testHolder, testTTL); err != nil {
		t.Fatalf("AcquireLease = %v, want nil", err)
	}
	requireKind(t, s.AppendEvent(testBackground, testRunID, nil, testEvent(2)), domain.ErrorKindLeaseNotOwned)
	events, err := s.ReadEvents(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(events) != 1 {
		t.Fatalf("events = %+v, want only the acquisition event after the fenced append", events)
	}
}

func TestWriteRecordCannotInstallLowerOrTransferLease(t *testing.T) {
	t.Parallel()

	s, _, _ := newClockedStore(t)
	if err := s.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	// Installing a lease by writing a crafted record bypasses the acquire
	// path's generation discipline and is rejected.
	requireKind(t, s.WriteRecord(testBackground, testRunID, nil, runningRecord(testRecord(t, testRunID))), domain.ErrorKindInvalidLease)

	if _, err := s.AcquireLease(testBackground, testRunID, testHolder, testTTL); err != nil {
		t.Fatalf("AcquireLease = %v, want nil", err)
	}
	// Move to generation 2 so a lower generation is still a valid lease
	// shape; generation 0 would be rejected by domain validation first.
	s2now := testTime().Add(2 * testTTL)
	s.now = func() time.Time { return s2now }
	lease, err := s.AcquireLease(testBackground, testRunID, testHolder, testTTL)
	if err != nil {
		t.Fatalf("AcquireLease after expiry = %v, want nil", err)
	}
	if lease.Generation != 2 {
		t.Fatalf("generation = %d, want 2", lease.Generation)
	}
	rec, err := s.ReadRecord(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadRecord = %v, want nil", err)
	}

	lower := rec
	lowerLease := *rec.Lease
	lowerLease.Generation = rec.Lease.Generation - 1
	lower.Lease = &lowerLease
	requireKind(t, s.WriteRecord(testBackground, testRunID, lease, lower), domain.ErrorKindStaleLease)

	higher := rec
	higherLease := *rec.Lease
	higherLease.Generation = rec.Lease.Generation + 1
	higher.Lease = &higherLease
	requireKind(t, s.WriteRecord(testBackground, testRunID, lease, higher), domain.ErrorKindInvalidLease)

	transferred := rec
	transferredLease := *rec.Lease
	transferredLease.Holder = "holder-2"
	transferred.Lease = &transferredLease
	requireKind(t, s.WriteRecord(testBackground, testRunID, lease, transferred), domain.ErrorKindLeaseNotOwned)

	// Refreshing the lease it already holds is the permitted write.
	if err := s.WriteRecord(testBackground, testRunID, lease, rec); err != nil {
		t.Fatalf("WriteRecord with the current lease = %v, want nil", err)
	}
}

func TestReleaseLeaseOnCreatedRunClearsLease(t *testing.T) {
	t.Parallel()

	s, _, _ := newClockedStore(t)
	if err := s.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	lease, err := s.AcquireLease(testBackground, testRunID, testHolder, testTTL)
	if err != nil {
		t.Fatalf("AcquireLease = %v, want nil", err)
	}
	if err := s.ReleaseLease(testBackground, testRunID, lease); err != nil {
		t.Fatalf("ReleaseLease = %v, want nil", err)
	}
	rec, err := s.ReadRecord(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadRecord = %v, want nil", err)
	}
	if rec.Lease != nil {
		t.Fatalf("lease = %+v, want cleared", rec.Lease)
	}
	// A released lease is stale, so the old holder cannot keep writing and
	// cannot release twice.
	requireKind(t, s.AppendEvent(testBackground, testRunID, lease, testEvent(2)), domain.ErrorKindStaleLease)
	requireKind(t, s.ReleaseLease(testBackground, testRunID, lease), domain.ErrorKindStaleLease)
}

func TestReleaseLeaseOnStartedRunPointsAtTerminalWrite(t *testing.T) {
	t.Parallel()

	s, _, _ := newClockedStore(t)
	if err := s.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	lease := acquireTestLease(t, s, testRunID)
	rec, err := s.ReadRecord(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadRecord = %v, want nil", err)
	}
	rec = runningRecord(rec)
	if err := s.WriteRecord(testBackground, testRunID, lease, rec); err != nil {
		t.Fatalf("WriteRecord(RUNNING) = %v, want nil", err)
	}
	requireKind(t, s.ReleaseLease(testBackground, testRunID, lease), domain.ErrorKindInvalidRecord)

	// The terminal write is the release, and it is fenced too.
	finishRun(t, s, lease)
	final, err := s.ReadRecord(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadRecord = %v, want nil", err)
	}
	if final.Lease != nil || final.Status != domain.RunStatusCompleted {
		t.Fatalf("record = %+v, want a terminal record with no lease", final)
	}
	requireKind(t, s.AppendEvent(testBackground, testRunID, lease, testEvent(3)), domain.ErrorKindTerminalImmutable)
}

// TestLeaseOperationsWithoutLeaseAreNotOwned pins that renewing or releasing
// on an unleased run is a classified failure, not a nil dereference and not a
// silent no-op write.
func TestLeaseOperationsWithoutLeaseAreNotOwned(t *testing.T) {
	t.Parallel()

	s, _, _ := newClockedStore(t)
	if err := s.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	requireKind(t, s.Heartbeat(testBackground, testRunID, nil, testTTL), domain.ErrorKindLeaseNotOwned)
	requireKind(t, s.ReleaseLease(testBackground, testRunID, nil), domain.ErrorKindLeaseNotOwned)

	// A lease that names a generation the record never had is stale, not owned.
	ghost := &domain.Lease{
		Holder:          testHolder,
		AcquiredAt:      testTime(),
		LastHeartbeatAt: testTime(),
		ExpiresAt:       testTime().Add(testTTL),
		Generation:      1,
	}
	requireKind(t, s.Heartbeat(testBackground, testRunID, ghost, testTTL), domain.ErrorKindStaleLease)
}

func TestLeaseValidationFlowsFromDomain(t *testing.T) {
	t.Parallel()

	s, _, _ := newClockedStore(t)
	if err := s.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	_, err := s.AcquireLease(testBackground, testRunID, "BAD HOLDER!", testTTL)
	requireKind(t, err, domain.ErrorKindInvalidLease)
	_, err = s.AcquireLease(testBackground, testRunID, testHolder, 0)
	requireKind(t, err, domain.ErrorKindInvalidLease)
	requireKind(t, s.Heartbeat(testBackground, testRunID, nil, 0), domain.ErrorKindInvalidLease)
}

// TestStaleLockDirDoesNotWedgeReads pins the read-side half of the crash
// contract: a crashed run must stay inspectable, while a live writer still
// excludes readers exactly as before.
func TestStaleLockDirDoesNotWedgeReads(t *testing.T) {
	t.Parallel()

	s, root, now := newClockedStore(t)
	if err := s.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	if _, err := s.AcquireLease(testBackground, testRunID, testHolder, testTTL); err != nil {
		t.Fatalf("AcquireLease = %v, want nil", err)
	}
	plantStaleLockDir(t, root, testRunID)

	// A live lease means a live writer: reads still fail locked.
	_, err := s.ReadRecord(testBackground, testRunID)
	requireKind(t, err, domain.ErrorKindStoreLocked)
	_, err = s.ReadEvents(testBackground, testRunID)
	requireKind(t, err, domain.ErrorKindStoreLocked)

	*now = now.Add(2 * testTTL)
	rec, err := s.ReadRecord(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadRecord with a stale lock dir = %v, want nil (crashed runs stay inspectable)", err)
	}
	if rec.Lease == nil || rec.Lease.Generation != 1 {
		t.Fatalf("record lease = %+v, want the dead holder's generation 1 lease", rec.Lease)
	}
	events, err := s.ReadEvents(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadEvents with a stale lock dir = %v, want nil", err)
	}
	if len(events) != 1 {
		t.Fatalf("events = %+v, want the dead holder's acquisition event", events)
	}
	// The bypass did not steal anything: the stale directory is still there
	// for AcquireLease to reclaim.
	if _, serr := os.Stat(filepath.Join(runDirOnDisk(root, testRunID), lockDirName)); serr != nil {
		t.Fatalf("stale lock dir was removed by a read: %v", serr)
	}
}
