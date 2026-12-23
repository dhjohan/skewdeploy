package runstore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// resourceKey returns the i-th key of the ledger charset, for tests that need
// many distinct entries.
func resourceKey(i int) string { return fmt.Sprintf("volume:%032d", i) }

// TestAddResourceRecordsEntryBeforeAnyResourceExists is the falsification case
// for the recording-before-creating discipline: the ledger entry is durable
// while nothing else in the world exists, and the run directory holds no
// durable artifact the ledger does not own. A process that dies between the
// ledger write and the resource creation therefore leaves a recoverable leak,
// not an invisible one.
func TestAddResourceRecordsEntryBeforeAnyResourceExists(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	seedRunRecord(t, s)
	lease := acquireTestLease(t, s, testRunID)

	if err := s.AddResource(testBackground, testRunID, lease, testLedgerResource(t)); err != nil {
		t.Fatalf("AddResource = %v, want nil", err)
	}

	set, err := s.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	if len(set) != 1 || set[0].Key != testLedgerResource(t).Key || set[0].VerifiedRemoved {
		t.Fatalf("set = %+v, want one unremoved entry", set)
	}

	entries, err := os.ReadDir(runDirOnDisk(root, testRunID))
	if err != nil {
		t.Fatalf("ReadDir = %v, want nil", err)
	}
	for _, e := range entries {
		switch e.Name() {
		case recordFileName, eventsFileName, resourcesFileName, lockDirName, acquireMuName:
		default:
			t.Fatalf("unexpected durable artifact %q in the run directory; the ledger is the only record of a resource", e.Name())
		}
	}
}

// TestAddResourcePreRenameFailureLeavesPreviousSetByteIdentical is the
// falsification case for atomic replacement of the resource set: a failed
// write leaves the previous set exactly as it was, appends no event, and
// leaves no temp file behind.
func TestAddResourcePreRenameFailureLeavesPreviousSetByteIdentical(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	seedRunRecord(t, s)
	lease := acquireTestLease(t, s, testRunID)
	if err := s.AddResource(testBackground, testRunID, lease, testLedgerResource(t)); err != nil {
		t.Fatalf("seed AddResource = %v, want nil", err)
	}
	before := readRunFile(t, s, resourcesFileName)
	eventsBefore, err := s.ReadEvents(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}

	s.beforeRename = func() error { return errors.New("injected pre-rename failure") }
	next := testLedgerResource(t)
	next.Key = secondResourceKey
	requireKind(t, s.AddResource(testBackground, testRunID, lease, next), domain.ErrorKindStoreIOFailed)

	if after := readRunFile(t, s, resourcesFileName); string(after) != string(before) {
		t.Fatalf("resource set changed under a failed write:\nbefore %s\nafter  %s", before, after)
	}
	eventsAfter, err := s.ReadEvents(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(eventsAfter) != len(eventsBefore) {
		t.Fatalf("events = %+v, want the pre-injection ledger unchanged", eventsAfter)
	}
	requireNoTempFiles(t, runDirOnDisk(root, testRunID))
}

// TestAddResourceAppendsAuditEventInTheSameCriticalSection proves the event
// and the set write cannot diverge: the audit line names the key and kind and
// nothing else, because the ledger entry carries the structured fields.
func TestAddResourceAppendsAuditEventInTheSameCriticalSection(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	seedRunRecord(t, s)
	lease := acquireTestLease(t, s, testRunID)
	res := testLedgerResource(t)
	if err := s.AddResource(testBackground, testRunID, lease, res); err != nil {
		t.Fatalf("AddResource = %v, want nil", err)
	}

	events, err := s.ReadEvents(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	last := events[len(events)-1]
	if last.Type != domain.RunEventResourceAdded {
		t.Fatalf("last event type = %q, want %q", last.Type, domain.RunEventResourceAdded)
	}
	if want := "key=" + res.Key + " kind=" + res.Kind; last.Detail != want {
		t.Fatalf("event detail = %q, want %q", last.Detail, want)
	}
	if !last.Redacted {
		t.Fatal("event detail is not marked redacted")
	}
}

// TestRemoveResourceRequiresVerifiedCleanup is the falsification case for the
// verified-removal rule: the store refuses to mark a removal without the
// caller's proof that the resource itself is gone, so an unverified removal
// can never be persisted as cleaning up.
func TestRemoveResourceRequiresVerifiedCleanup(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	seedRunRecord(t, s)
	lease := acquireTestLease(t, s, testRunID)
	if err := s.AddResource(testBackground, testRunID, lease, testLedgerResource(t)); err != nil {
		t.Fatalf("AddResource = %v, want nil", err)
	}

	requireKind(t, s.RemoveResource(testBackground, testRunID, lease,
		testLedgerResource(t).Key, testTime().Add(time.Minute), false, nil),
		domain.ErrorKindInvalidRecord)

	set, err := s.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	if set[0].RemovedAt != nil || set[0].VerifiedRemoved {
		t.Fatalf("entry = %+v, want it untouched by the rejected removal", set[0])
	}
	events, err := s.ReadEvents(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(events) != 2 {
		t.Fatalf("events = %+v, want no removal event for the rejected write", events)
	}
}

// TestRemoveResourceIsIdempotentAfterCrash proves a retried close after a
// crash succeeds without duplicating history: the durable entry already
// records the removal, so the second attempt is a no-op with no second event.
func TestRemoveResourceIsIdempotentAfterCrash(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	seedRunRecord(t, s)
	lease := acquireTestLease(t, s, testRunID)
	key := testLedgerResource(t).Key
	if err := s.AddResource(testBackground, testRunID, lease, testLedgerResource(t)); err != nil {
		t.Fatalf("AddResource = %v, want nil", err)
	}
	if err := s.RemoveResource(testBackground, testRunID, lease, key, testTime().Add(time.Minute), true, nil); err != nil {
		t.Fatalf("RemoveResource = %v, want nil", err)
	}
	eventsBefore, err := s.ReadEvents(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}

	if err := s.RemoveResource(testBackground, testRunID, lease, key, testTime().Add(2*time.Minute), true, nil); err != nil {
		t.Fatalf("retried RemoveResource = %v, want nil (idempotent)", err)
	}
	set, err := s.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	if !set[0].RemovedAt.Equal(testTime().Add(time.Minute)) {
		t.Fatalf("removedAt = %v, want the first removal's time preserved", set[0].RemovedAt)
	}
	eventsAfter, err := s.ReadEvents(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(eventsAfter) != len(eventsBefore) {
		t.Fatalf("events = %+v, want no duplicate removal event", eventsAfter)
	}
}

// TestRemoveUnknownKeyAndZeroTimeAreRejected pins the two input rejections
// that keep the ledger honest about what it is recording.
func TestRemoveUnknownKeyAndZeroTimeAreRejected(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	seedRunRecord(t, s)
	lease := acquireTestLease(t, s, testRunID)

	requireKind(t, s.RemoveResource(testBackground, testRunID, lease,
		"volume:0123456789abcdef", testTime().Add(time.Minute), true, nil),
		domain.ErrorKindInvalidRecord)
	requireKind(t, s.RemoveResource(testBackground, testRunID, lease,
		testLedgerResource(t).Key, time.Time{}, true, nil),
		domain.ErrorKindInvalidRecord)
	if _, err := s.ReadResources(testBackground, testRunID); err != nil {
		t.Fatalf("ReadResources after rejections = %v, want nil", err)
	}
}

// TestResourceSetBoundIsEnforced is the falsification case for
// domain.MaxResourcesPerRun: the bound set is accepted and the next entry is
// rejected with CAPTURE_LIMIT, leaving the durable set unchanged.
func TestResourceSetBoundIsEnforced(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	seedRunRecord(t, s)
	lease := acquireTestLease(t, s, testRunID)

	for i := 0; i < domain.MaxResourcesPerRun; i++ {
		res := testLedgerResource(t)
		res.Key = resourceKey(i)
		if err := s.AddResource(testBackground, testRunID, lease, res); err != nil {
			t.Fatalf("AddResource(%d) = %v, want nil", i, err)
		}
	}
	before := readRunFile(t, s, resourcesFileName)

	overflow := testLedgerResource(t)
	overflow.Key = resourceKey(domain.MaxResourcesPerRun)
	requireKind(t, s.AddResource(testBackground, testRunID, lease, overflow), domain.ErrorKindCaptureLimit)

	if after := readRunFile(t, s, resourcesFileName); string(after) != string(before) {
		t.Fatal("the rejected entry changed the durable set")
	}
	requireNoTempFiles(t, runDirOnDisk(root, testRunID))
}

// TestDuplicateAndDanglingReferencesAreRejected pins the two set-level rules
// the domain validator adds: a key is added once, and a dependency exists
// before the resource that names it.
func TestDuplicateAndDanglingReferencesAreRejected(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	seedRunRecord(t, s)
	lease := acquireTestLease(t, s, testRunID)

	if err := s.AddResource(testBackground, testRunID, lease, testLedgerResource(t)); err != nil {
		t.Fatalf("first AddResource = %v, want nil", err)
	}
	requireKind(t, s.AddResource(testBackground, testRunID, lease, testLedgerResource(t)),
		domain.ErrorKindInvalidRecord)
	set, err := s.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	if len(set) != 1 {
		t.Fatalf("set = %+v, want the duplicate rejected without overwriting", set)
	}

	dangling := testLedgerResource(t)
	dangling.Key = "snapshot:0123456789abcdef"
	dangling.DependsOn = []string{"index:does-not-exist"}
	requireKind(t, s.AddResource(testBackground, testRunID, lease, dangling), domain.ErrorKindInvalidRecord)
}

// TestResourceWritesOnTerminalRunAreRejected is the falsification case for the
// explicit terminal guard. A terminal record releases its lease, so without
// this guard an unleased caller could still write resources into a finished
// run: the fence would be silent for the nil-on-nil case.
func TestResourceWritesOnTerminalRunAreRejected(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	seedRunRecord(t, s)
	lease := acquireTestLease(t, s, testRunID)
	if err := s.AddResource(testBackground, testRunID, lease, testLedgerResource(t)); err != nil {
		t.Fatalf("AddResource = %v, want nil", err)
	}
	finishRun(t, s, lease)

	res := testLedgerResource(t)
	res.Key = secondResourceKey
	requireKind(t, s.AddResource(testBackground, testRunID, nil, res), domain.ErrorKindTerminalImmutable)
	requireKind(t, s.RemoveResource(testBackground, testRunID, nil,
		testLedgerResource(t).Key, testTime().Add(time.Minute), true, nil),
		domain.ErrorKindTerminalImmutable)
}

// TestResourceWritesRequireTheRunRecord proves the record-first precondition
// and that a resource write never creates a run directory for a run that does
// not exist.
func TestResourceWritesRequireTheRunRecord(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	requireKind(t, s.AddResource(testBackground, testRunID, nil, testLedgerResource(t)),
		domain.ErrorKindRecordNotFound)
	if _, err := os.Stat(filepath.Join(root, runsDirName, testRunID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("run directory exists after a rejected resource write: %v", err)
	}
	requireKind(t, s.RemoveResource(testBackground, testRunID, nil,
		testLedgerResource(t).Key, testTime().Add(time.Minute), true, nil),
		domain.ErrorKindRecordNotFound)
	_, err := s.ReadResources(testBackground, testRunID)
	requireKind(t, err, domain.ErrorKindRecordNotFound)
}

// TestReadResourcesDistinguishesAbsentFromCorrupt is the falsification case
// for fail-closed reading: absence is an empty set, and every flavor of
// present-but-unusable content is INVALID_RECORD rather than "no resources".
func TestReadResourcesDistinguishesAbsentFromCorrupt(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	seedRunRecord(t, s)

	set, err := s.ReadResources(testBackground, testRunID)
	if err != nil || len(set) != 0 {
		t.Fatalf("ReadResources on a run with no ledger = (%+v, %v), want (empty, nil)", set, err)
	}

	cases := map[string][]byte{
		"empty":            {},
		"not-json":         []byte("this is not json\n"),
		"not-an-object":    []byte("[1,2,3]\n"),
		"wrong-schema":     []byte(`{"schemaVersion":"skewdeploy.ledger.v0","resources":[]}` + "\n"),
		"duplicate-json":   []byte(`{"schemaVersion":"skewdeploy.ledger.v1","resources":[],"resources":[]}` + "\n"),
		"bad-entry":        []byte(`{"schemaVersion":"skewdeploy.ledger.v1","resources":[{"key":"../escape","kind":"volume","createdAt":"2026-12-10T12:00:00Z"}]}` + "\n"),
		"trailing-content": []byte(`{"schemaVersion":"skewdeploy.ledger.v1","resources":[]} extra` + "\n"),
	}
	for name, payload := range cases {
		advWriteFixture(t, root, resourcesFileName, payload)
		_, rerr := s.ReadResources(testBackground, testRunID)
		requireKind(t, rerr, domain.ErrorKindInvalidRecord)
		_ = name
	}
}

// TestResourceLedgerSymlinkIsRejectedAndNotFollowed mirrors the record
// symlink guard: a planted link is rejected as a path escape, never read.
func TestResourceLedgerSymlinkIsRejectedAndNotFollowed(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		// See TestAdversarialSymlinkedRunDirTargetingRootRejected: symlink
		// creation is privilege-gated on Windows.
		return
	}

	s, root := newTestStore(t, Options{})
	seedRunRecord(t, s)
	dir := runDirOnDisk(root, testRunID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("MkdirAll = %v, want nil", err)
	}
	target := filepath.Join(root, "elsewhere.json")
	payload := []byte(`{"schemaVersion":"skewdeploy.ledger.v1","resources":[]}` + "\n")
	if err := os.WriteFile(target, payload, 0o600); err != nil {
		t.Fatalf("WriteFile(target) = %v, want nil", err)
	}
	if err := os.Symlink(target, filepath.Join(dir, resourcesFileName)); err != nil {
		t.Fatalf("Symlink = %v, want nil", err)
	}

	_, err := s.ReadResources(testBackground, testRunID)
	requireKind(t, err, domain.ErrorKindPathEscape)
	if info, lerr := os.Lstat(filepath.Join(dir, resourcesFileName)); lerr != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("resources.json must stay a rejected symlink, not be replaced (%v, %v)", lerr, info)
	}
}

// TestTxWriteResourcesBatchesInOneCriticalSection proves the Phase-2 batching
// primitive: a caller reads, extends, and writes the set once inside Mutate,
// and appends its own contiguous events.
func TestTxWriteResourcesBatchesInOneCriticalSection(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	seedRunRecord(t, s)
	lease := acquireTestLease(t, s, testRunID)

	first := testLedgerResource(t)
	second := testLedgerResource(t)
	second.Key = "snapshot:0123456789abcdef"
	second.DependsOn = []string{first.Key}

	err := s.Mutate(testBackground, testRunID, lease, func(tx *RunTx) error {
		set, rerr := tx.ReadResources()
		if rerr != nil {
			return rerr
		}
		if err := tx.WriteResources(append(set, first, second)); err != nil {
			return err
		}
		state, serr := tx.LedgerState()
		if serr != nil {
			return serr
		}
		for i, res := range []domain.LedgerResource{first, second} {
			event := domain.RunEvent{
				Seq:      state.LastSeq + uint64(i) + 1,
				TS:       testTime(),
				Type:     domain.RunEventResourceAdded,
				Detail:   "key=" + res.Key,
				Redacted: true,
			}
			if err := tx.AppendEvent(event); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Mutate = %v, want nil", err)
	}

	set, err := s.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	if len(set) != 2 {
		t.Fatalf("set = %+v, want both entries from one batched write", set)
	}
	events, err := s.ReadEvents(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if events[len(events)-1].Seq != 3 {
		t.Fatalf("last seq = %d, want 3 (contiguous events from one critical section)", events[len(events)-1].Seq)
	}
}

// TestConcurrentAddSameKeyHasOneWinner proves the lock, not luck, serializes
// the read-modify-write: two concurrent adds of one key leave exactly one
// entry and one classified failure.
func TestConcurrentAddSameKeyHasOneWinner(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	seedRunRecord(t, s)
	lease := acquireTestLease(t, s, testRunID)

	var wg sync.WaitGroup
	results := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = s.AddResource(testBackground, testRunID, lease, testLedgerResource(t))
		}(i)
	}
	wg.Wait()

	wins := 0
	for i, err := range results {
		if err == nil {
			wins++
			continue
		}
		var storeErr *Error
		if !errors.As(err, &storeErr) || storeErr.Kind != domain.ErrorKindInvalidRecord {
			t.Fatalf("result[%d] = %v (%T), want nil or INVALID_RECORD", i, err, err)
		}
	}
	if wins != 1 {
		t.Fatalf("winners = %d, want exactly 1", wins)
	}
	set, err := s.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	if len(set) != 1 {
		t.Fatalf("set = %+v, want exactly one entry", set)
	}
}

// TestAddResourceRejectsBornDeadEntry is the falsification case for the
// creation-path rule: an entry is the durable record of a resource that does
// not exist yet, so an entry that arrives already removed, already verified,
// or already carrying a close error is a contradiction and never lands. The
// general validator accepts those entries because the update path must be
// able to write them; the creation path needs the narrower rule.
func TestAddResourceRejectsBornDeadEntry(t *testing.T) {
	t.Parallel()

	removedAt := testTime().Add(time.Minute)
	cases := map[string]domain.LedgerResource{
		"already-removed": {
			Key:             testLedgerResource(t).Key,
			Kind:            testResourceKind,
			CreatedAt:       testTime(),
			RemovedAt:       &removedAt,
			VerifiedRemoved: true,
		},
		"verified-without-time": {
			Key:             testLedgerResource(t).Key,
			Kind:            testResourceKind,
			CreatedAt:       testTime(),
			VerifiedRemoved: true,
		},
		"close-error": {
			Key:       testLedgerResource(t).Key,
			Kind:      testResourceKind,
			CreatedAt: testTime(),
			CloseError: &domain.ReportError{
				Kind:    domain.ErrorKindStoreIOFailed,
				Message: "gone before it existed",
			},
		},
	}
	for name, res := range cases {
		s, root := newTestStore(t, Options{})
		seedRunRecord(t, s)
		lease := acquireTestLease(t, s, testRunID)

		requireKind(t, s.AddResource(testBackground, testRunID, lease, res), domain.ErrorKindInvalidRecord)

		set, err := s.ReadResources(testBackground, testRunID)
		if err != nil {
			t.Fatalf("%s: ReadResources = %v, want nil", name, err)
		}
		if len(set) != 0 {
			t.Fatalf("%s: set = %+v, want the born-dead entry rejected without landing", name, set)
		}
		events, err := s.ReadEvents(testBackground, testRunID)
		if err != nil {
			t.Fatalf("%s: ReadEvents = %v, want nil", name, err)
		}
		for _, e := range events {
			if e.Type == domain.RunEventResourceAdded {
				t.Fatalf("%s: a LEDGER_RESOURCE_ADDED event was appended for a rejected entry", name)
			}
		}
		requireNoTempFiles(t, runDirOnDisk(root, testRunID))
		_ = name
	}
}

// TestResourceSetWriteIsDurableWhenTheEventAppendFails pins the partial-write
// model that Store.Mutate already states: a critical section is not a
// rollback. When the event append fails after the set write landed, the entry
// stays durable with no audit event, and the retry is a classified duplicate
// failure rather than a second entry. That is the accepted model because the
// durable entry, not the event, is the record of the resource.
func TestResourceSetWriteIsDurableWhenTheEventAppendFails(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	seedRunRecord(t, s)
	lease := acquireTestLease(t, s, testRunID)
	// A torn final event line: the set write succeeds and lands before the
	// event chain tries to read the ledger, which is exactly the ordering that
	// makes the partial write durable.
	advWriteFixture(t, root, eventsFileName, []byte("{\"seq\":1,\"ts\":\n"))

	requireKind(t, s.AddResource(testBackground, testRunID, lease, testLedgerResource(t)),
		domain.ErrorKindInvalidRecord)

	set, err := s.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil (the set write is durable)", err)
	}
	if len(set) != 1 {
		t.Fatalf("set = %+v, want the entry the failed append cannot undo", set)
	}
	// No readable event landed: the ledger holds only the torn line, so the
	// read fails closed rather than showing a clean ledger without the event.
	_, rerr := s.ReadEvents(testBackground, testRunID)
	requireKind(t, rerr, domain.ErrorKindInvalidRecord)

	// The retry is a lifecycle defect, not a second entry.
	if err := s.AddResource(testBackground, testRunID, lease, testLedgerResource(t)); err == nil {
		t.Fatal("retried AddResource succeeded, want the duplicate-key rejection")
	}
}

// TestRemoveResourceFencesAnAlreadyRemovedEntry is the falsification case for
// the fence-before-idempotence ordering. A retried removal of a recorded entry
// is an idempotent success for the holder that recorded it, but a stale holder
// must be refused even though nothing would change: the canonical contract is
// that every mutating method is fenced, and returning nil to a generation that
// was fenced out would hand it a success signal for a removal it does not own.
//
// The previous implementation returned the idempotent nil before evaluating
// the fence, which is why this test exists.
func TestRemoveResourceFencesAnAlreadyRemovedEntry(t *testing.T) {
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

	key := testLedgerResource(t).Key
	if err := s.AddResource(testBackground, testRunID, reclaimed, testLedgerResource(t)); err != nil {
		t.Fatalf("AddResource = %v, want nil", err)
	}
	if err := s.RemoveResource(testBackground, testRunID, reclaimed, key, now.Add(time.Minute), true, nil); err != nil {
		t.Fatalf("RemoveResource with the current lease = %v, want nil", err)
	}
	setBefore, err := s.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	if len(setBefore) != 1 || setBefore[0].RemovedAt == nil {
		t.Fatalf("set = %+v, want the entry marked removed", setBefore)
	}
	eventsBefore, err := s.ReadEvents(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}

	// The zombie is refused on the already-removed entry: idempotence belongs
	// to the holder that recorded the removal, not to any lease.
	requireKind(t, s.RemoveResource(testBackground, testRunID, old, key, now.Add(2*time.Minute), true, nil),
		domain.ErrorKindStaleLease)

	setAfter, err := s.ReadResources(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadResources = %v, want nil", err)
	}
	if !reflect.DeepEqual(setAfter, setBefore) {
		t.Fatalf("set changed under a fenced removal:\nbefore %+v\nafter  %+v", setBefore, setAfter)
	}
	eventsAfter, err := s.ReadEvents(testBackground, testRunID)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(eventsAfter) != len(eventsBefore) {
		t.Fatalf("events = %+v, want no event appended for the fenced attempt", eventsAfter)
	}

	// The holder that recorded the removal keeps its idempotent retry.
	if err := s.RemoveResource(testBackground, testRunID, reclaimed, key, now.Add(3*time.Minute), true, nil); err != nil {
		t.Fatalf("retried RemoveResource with the current lease = %v, want nil (idempotent)", err)
	}
}

// TestResourceEventWriteFailureKeepsTheCallerOperationLabel is the
// falsification case for the label contract at the bottom of the event chain:
// the line write itself is the last step of an append, and a failure there
// must carry the operation the caller invoked rather than append-event.
func TestResourceEventWriteFailureKeepsTheCallerOperationLabel(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	seedRunRecord(t, s)
	lease := acquireTestLease(t, s, testRunID)

	s.afterAppend = func() error { return errors.New("injected post-append failure") }
	err := s.AddResource(testBackground, testRunID, lease, testLedgerResource(t))
	if err == nil {
		t.Fatal("AddResource with an injected line-write failure succeeded, want a classified failure")
	}
	var storeErr *Error
	if !errors.As(err, &storeErr) {
		t.Fatalf("err = %T (%v), want *Error", err, err)
	}
	if storeErr.Op != opAddResource {
		t.Fatalf("op = %q, want %q (the line write relabelled the caller's operation)", storeErr.Op, opAddResource)
	}
	if storeErr.Kind != domain.ErrorKindStoreIOFailed {
		t.Fatalf("kind = %q, want %q", storeErr.Kind, domain.ErrorKindStoreIOFailed)
	}
}

// TestAddResourceRejectsMalformedEntryBeforeTheLock pins the cheap rejection:
// a malformed key or kind never reaches the critical section.
func TestAddResourceRejectsMalformedEntryBeforeTheLock(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	seedRunRecord(t, s)

	bad := testLedgerResource(t)
	bad.Kind = "kind with spaces"
	requireKind(t, s.AddResource(testBackground, testRunID, nil, bad), domain.ErrorKindInvalidRecord)

	badEscapes := testLedgerResource(t)
	badEscapes.Key = "../escape"
	requireKind(t, s.AddResource(testBackground, testRunID, nil, badEscapes), domain.ErrorKindInvalidRecord)

	// A malformed entry never reaches durable state: the set is absent, not
	// empty-because-rejected.
	if _, err := os.Stat(filepath.Join(runDirOnDisk(root, testRunID), resourcesFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("resources.json exists after rejected writes: %v", err)
	}
	set, err := s.ReadResources(testBackground, testRunID)
	if err != nil || len(set) != 0 {
		t.Fatalf("ReadResources = (%+v, %v), want (empty, nil)", set, err)
	}
}

// TestResourceLedgerPayloadCarriesSchemaVersion pins the durable shape of the
// set document, so a reader that depends on LedgerSchemaVersion cannot be
// silently starved by a wire-format change.
func TestResourceLedgerPayloadCarriesSchemaVersion(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	seedRunRecord(t, s)
	lease := acquireTestLease(t, s, testRunID)
	if err := s.AddResource(testBackground, testRunID, lease, testLedgerResource(t)); err != nil {
		t.Fatalf("AddResource = %v, want nil", err)
	}

	payload := readRunFile(t, s, resourcesFileName)
	var file resourceLedgerFile
	if err := decodeJSONValue(payload, &file); err != nil {
		t.Fatalf("decodeJSONValue = %v, want nil", err)
	}
	if file.SchemaVersion != domain.LedgerSchemaVersion {
		t.Fatalf("schema version = %q, want %q", file.SchemaVersion, domain.LedgerSchemaVersion)
	}
	if len(file.Resources) != 1 {
		t.Fatalf("resources = %+v, want exactly one", file.Resources)
	}
}
