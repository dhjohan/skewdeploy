package runstore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// TestLedgerStateDerivedFromHeadAndTail covers the boundary shapes of the
// bounded readers: single line, exactly the rotation limit, a line at the
// per-line bound, and every corruption at either end.
func TestLedgerStateDerivedFromHeadAndTail(t *testing.T) {
	t.Parallel()

	t.Run("absent ledgers report an empty view", func(t *testing.T) {
		t.Parallel()
		s, _ := newTestStore(t, Options{})
		if err := s.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID)); err != nil {
			t.Fatalf("WriteRecord = %v, want nil", err)
		}
		state, err := s.ledgerState(runDir(testRunID), opAppendEvent)
		if err != nil {
			t.Fatalf("ledgerState = %v, want nil", err)
		}
		if state != (LedgerState{}) {
			t.Fatalf("state = %+v, want the zero view", state)
		}
	})

	t.Run("single line reports first and last", func(t *testing.T) {
		t.Parallel()
		s, root := newTestStore(t, Options{})
		advWriteFixture(t, root, eventsFileName, []byte(advEventLine(t, 7)))
		state, err := s.ledgerState(runDir(testRunID), opAppendEvent)
		if err != nil {
			t.Fatalf("ledgerState = %v, want nil", err)
		}
		if state.LastSeq != 7 || state.ActiveFirstSeq != 7 || state.ActiveCount != 1 {
			t.Fatalf("state = %+v, want last=7 first=7 count=1", state)
		}
	})

	t.Run("line at exactly the per-line bound is read", func(t *testing.T) {
		t.Parallel()
		s, root := newTestStore(t, Options{MaxEventBytes: len(advEventLine(t, 1))})
		advWriteFixture(t, root, eventsFileName, []byte(advEventLine(t, 1)+advEventLine(t, 2)))
		state, err := s.ledgerState(runDir(testRunID), opAppendEvent)
		if err != nil {
			t.Fatalf("ledgerState = %v, want nil", err)
		}
		if state.LastSeq != 2 || state.ActiveFirstSeq != 1 || state.ActiveCount != 2 {
			t.Fatalf("state = %+v, want last=2 first=1 count=2", state)
		}
	})

	t.Run("first line over the bound is a bound failure", func(t *testing.T) {
		t.Parallel()
		s, root := newTestStore(t, Options{MaxEventBytes: 8})
		advWriteFixture(t, root, eventsFileName, []byte(advEventLine(t, 1)+advEventLine(t, 2)))
		_, err := s.ledgerState(runDir(testRunID), opAppendEvent)
		requireKind(t, err, domain.ErrorKindCaptureLimit)
	})

	t.Run("corrupt last line is rejected", func(t *testing.T) {
		t.Parallel()
		s, root := newTestStore(t, Options{})
		lines := []byte(advEventLine(t, 1) + advEventLine(t, 2))
		lines[len(lines)-2] = 'x'
		advWriteFixture(t, root, eventsFileName, lines)
		_, err := s.ledgerState(runDir(testRunID), opAppendEvent)
		requireKind(t, err, domain.ErrorKindInvalidRecord)
	})

	t.Run("corrupt first line is rejected", func(t *testing.T) {
		t.Parallel()
		s, root := newTestStore(t, Options{})
		first := []byte(advEventLine(t, 1))
		first[1] = 'x'
		advWriteFixture(t, root, eventsFileName, append(first, []byte(advEventLine(t, 2))...))
		_, err := s.ledgerState(runDir(testRunID), opAppendEvent)
		requireKind(t, err, domain.ErrorKindInvalidRecord)
	})

	t.Run("empty ledger is corruption", func(t *testing.T) {
		t.Parallel()
		s, root := newTestStore(t, Options{})
		advWriteFixture(t, root, eventsFileName, nil)
		_, err := s.ledgerState(runDir(testRunID), opAppendEvent)
		requireKind(t, err, domain.ErrorKindInvalidRecord)
	})

	t.Run("non-monotonic sequences are rejected", func(t *testing.T) {
		t.Parallel()
		s, root := newTestStore(t, Options{})
		advWriteFixture(t, root, eventsFileName, []byte(advEventLine(t, 5)+advEventLine(t, 4)))
		_, err := s.ledgerState(runDir(testRunID), opAppendEvent)
		requireKind(t, err, domain.ErrorKindInvalidRecord)
	})

	t.Run("previous ledger must continue the active one", func(t *testing.T) {
		t.Parallel()
		s, root := newTestStore(t, Options{})
		advWriteFixture(t, root, eventsFileName, []byte(advEventLine(t, 4)+advEventLine(t, 5)))
		advWriteFixture(t, root, eventsPreviousFileName, []byte(advEventLine(t, 1)+advEventLine(t, 2)))
		if _, err := s.ledgerState(runDir(testRunID), opAppendEvent); err == nil {
			t.Fatal("ledgerState accepted a rolled-back previous ledger, want INVALID_RECORD")
		} else {
			requireKind(t, err, domain.ErrorKindInvalidRecord)
		}
	})

	t.Run("previous ledger alone carries the last sequence", func(t *testing.T) {
		t.Parallel()
		s, root := newTestStore(t, Options{})
		advWriteFixture(t, root, eventsPreviousFileName, []byte(advEventLine(t, 1)+advEventLine(t, 2)+advEventLine(t, 3)))
		state, err := s.ledgerState(runDir(testRunID), opAppendEvent)
		if err != nil {
			t.Fatalf("ledgerState = %v, want nil", err)
		}
		if state.LastSeq != 3 || state.ActiveCount != 0 || state.PreviousLastSeq != 3 {
			t.Fatalf("state = %+v, want last=3 active=0 previous=3", state)
		}
	})
}

// TestAppendSequenceStaysContiguousAtScale is the regression guard for the
// O(n) per append: with a ledger far larger than the read window, appends
// must still derive the right sequence and rotate at the right boundary.
func TestAppendSequenceStaysContiguousAtScale(t *testing.T) {
	t.Parallel()

	const maxEvents = 64
	s, root := newTestStore(t, Options{MaxEvents: maxEvents})
	seedRunRecord(t, s)
	id := testRunID
	const total = maxEvents * 4
	for seq := uint64(1); seq <= total; seq++ {
		if err := s.AppendEvent(testBackground, id, nil, testEvent(seq)); err != nil {
			t.Fatalf("AppendEvent(%d) = %v, want nil", seq, err)
		}
	}

	events, err := s.ReadEvents(testBackground, id)
	if err != nil {
		t.Fatalf("ReadEvents = %v, want nil", err)
	}
	if len(events) != maxEvents*2 {
		t.Fatalf("retained events = %d, want at most %d", len(events), maxEvents*2)
	}
	for i, e := range events {
		if e.Seq != events[0].Seq+uint64(i) {
			t.Fatalf("events[%d].Seq = %d, want %d", i, e.Seq, events[0].Seq+uint64(i))
		}
	}
	if want := total - uint64(maxEvents*2) + 1; events[0].Seq != want {
		t.Fatalf("first retained seq = %d, want %d", events[0].Seq, want)
	}
	requireNoTempFiles(t, runDirOnDisk(root, id))
}

// TestReadEventsStillDetectsMidFileCorruption documents the validation scope
// of the bounded read: the append path validates the first and last line, so
// a corrupt middle line is caught by the read path rather than by appends.
func TestReadEventsStillDetectsMidFileCorruption(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	seedRunRecord(t, s)
	id := testRunID
	for seq := uint64(1); seq <= 8; seq++ {
		if err := s.AppendEvent(testBackground, id, nil, testEvent(seq)); err != nil {
			t.Fatalf("AppendEvent(%d) = %v, want nil", seq, err)
		}
	}
	p := filepath.Join(runDirOnDisk(root, id), eventsFileName)
	data, err := os.ReadFile(p) //nolint:gosec // test-only: p is inside the run directory this test created in its own t.TempDir
	if err != nil {
		t.Fatalf("ReadFile = %v, want nil", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) < 3 {
		t.Fatalf("fixture has %d lines, want at least 3", len(lines))
	}
	lines[1] = lines[1][:1] + "x" + lines[1][2:]
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil { //nolint:gosec // test-only: p is inside the run directory this test created in its own t.TempDir
		t.Fatalf("WriteFile = %v, want nil", err)
	}

	if _, err := s.ReadEvents(testBackground, id); err == nil {
		t.Fatal("ReadEvents accepted mid-file corruption, want INVALID_RECORD")
	} else {
		requireKind(t, err, domain.ErrorKindInvalidRecord)
	}
}
