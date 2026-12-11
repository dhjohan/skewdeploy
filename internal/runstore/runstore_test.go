package runstore_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/runstore"
)

// externalBackground is the ambient context for the external API smoke test.
var externalBackground = context.Background()

// TestPublicAPISmoke exercises the public API from outside the package, the
// way the M1 run layer will consume it.
func TestPublicAPISmoke(t *testing.T) {
	root := t.TempDir()
	repo := t.TempDir()

	s, err := runstore.Open(root, runstore.Options{RepoDir: repo})
	if err != nil {
		t.Fatalf("Open = %v, want nil", err)
	}
	// Same Windows-specific cleanup newTestStore applies: a directory whose
	// entries were just unlinked can still read as non-empty while the OS
	// unwinds the asynchronous unlink, so remove the run tree here rather
	// than leaving it to TempDir's own RemoveAll. LIFO cleanup order puts
	// this before TempDir's removal.
	t.Cleanup(func() {
		_ = os.RemoveAll(filepath.Join(root, "runs"))
	})

	id := "run-0002-efgh"
	rec, err := domain.NewRunRecord(id, time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("NewRunRecord = %v, want nil", err)
	}
	if err := s.WriteRecord(externalBackground, id, nil, rec); err != nil {
		t.Fatalf("WriteRecord = %v, want nil", err)
	}
	got, err := s.ReadRecord(externalBackground, id)
	if err != nil {
		t.Fatalf("ReadRecord = %v, want nil", err)
	}
	if got.RunID != id || got.Status != domain.RunStatusCreated {
		t.Fatalf("ReadRecord = %+v, want CREATED %q", got, id)
	}

	event := domain.RunEvent{
		Seq:      1,
		TS:       time.Date(2026, 12, 10, 12, 1, 0, 0, time.UTC),
		Type:     domain.RunEventCreated,
		Detail:   "created",
		Redacted: true,
	}
	if err := s.AppendEvent(externalBackground, id, nil, event); err != nil {
		t.Fatalf("AppendEvent = %v, want nil", err)
	}
	events, err := s.ReadEvents(externalBackground, id)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(events) != 1 || events[0].Seq != 1 {
		t.Fatalf("events = %+v, want [seq 1]", events)
	}

	lock, err := s.WithLock(context.Background(), id)
	if err != nil {
		t.Fatalf("WithLock = %v, want nil", err)
	}
	if lock.RunID() != id {
		t.Fatalf("RunID() = %q, want %q", lock.RunID(), id)
	}
	if err := lock.Unlock(); err != nil {
		t.Fatalf("Unlock = %v, want nil", err)
	}

	// Repair is part of the external surface too: a healthy ledger is a
	// no-op that reports the retained sequence as the resume point.
	repair, err := s.RepairLedger(externalBackground, id, nil)
	if err != nil {
		t.Fatalf("RepairLedger = %v, want nil", err)
	}
	if repair.LastSeq != 1 || repair.TruncatedBytes != 0 || repair.RemovedActive {
		t.Fatalf("repair = %+v, want a no-op retaining seq 1", repair)
	}

	// The lease lifecycle is external surface too: acquire, renew, release.
	lease, err := s.AcquireLease(externalBackground, id, "holder-1", time.Hour)
	if err != nil {
		t.Fatalf("AcquireLease = %v, want nil", err)
	}
	if lease.Generation != 1 || lease.Holder != "holder-1" {
		t.Fatalf("lease = %+v, want generation 1 holder-1", lease)
	}
	if err := s.Heartbeat(externalBackground, id, lease, time.Hour); err != nil {
		t.Fatalf("Heartbeat = %v, want nil", err)
	}
	if err := s.ReleaseLease(externalBackground, id, lease); err != nil {
		t.Fatalf("ReleaseLease = %v, want nil", err)
	}

	// Public errors are classified and never contain the state root.
	_, err = s.ReadRecord(externalBackground, "run-9999-zzzz")
	var storeErr *runstore.Error
	if !errors.As(err, &storeErr) {
		t.Fatalf("ReadRecord error type = %T, want *runstore.Error", err)
	}
	if storeErr.Kind != domain.ErrorKindRecordNotFound {
		t.Fatalf("kind = %q, want RECORD_NOT_FOUND", storeErr.Kind)
	}
	if strings.Contains(err.Error(), root) {
		t.Fatalf("error message leaks the state root: %q", err.Error())
	}

	if err := runstore.ValidateStateRoot(root, root); err == nil {
		t.Fatalf("ValidateStateRoot(root, root) = nil, want error")
	}
	if err := runstore.ValidateStateRoot(root, repo); err != nil {
		t.Fatalf("ValidateStateRoot(root, repo) = %v, want nil", err)
	}

	if err := s.Close(externalBackground); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}
	if err := s.Close(externalBackground); err != nil {
		t.Fatalf("second Close = %v, want nil (idempotent)", err)
	}

	// A closed store fails classified on a stale handle rather than with an
	// unclassified error from the closed state root.
	_, err = s.ReadRecord(externalBackground, id)
	var closedErr *runstore.Error
	if !errors.As(err, &closedErr) || closedErr.Kind != domain.ErrorKindStoreClosed {
		t.Fatalf("ReadRecord after Close: kind = %v, want %q", err, domain.ErrorKindStoreClosed)
	}
}
