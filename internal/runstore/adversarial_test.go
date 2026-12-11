package runstore

// Adversarial and hostile-input tests for the run store. These complement
// the existing suite by attacking the store from the outside: malformed
// durable documents, hostile run identifiers, filesystem hostility inside
// the state root, durability-boundary injection, and ledger corruption.
// Nothing here may be weakened to make a failure go away; a failing
// assertion here means the implementation, not the test, must change.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// advAssertRunIDRejected asserts that every public entry point rejects id
// with INVALID_RUN_ID before touching the filesystem.
func advAssertRunIDRejected(t *testing.T, s *Store, id string) {
	t.Helper()
	if _, err := s.ReadRecord(testBackground, id); err == nil {
		t.Errorf("ReadRecord(%q) succeeded, want INVALID_RUN_ID", id)
	} else {
		requireKind(t, err, domain.ErrorKindInvalidRunID)
	}
	if err := s.WriteRecord(testBackground, id, nil, testRecord(t, testRunID)); err == nil {
		t.Errorf("WriteRecord(%q) succeeded, want INVALID_RUN_ID", id)
	} else {
		requireKind(t, err, domain.ErrorKindInvalidRunID)
	}
	if err := s.AppendEvent(testBackground, id, nil, testEvent(1)); err == nil {
		t.Errorf("AppendEvent(%q) succeeded, want INVALID_RUN_ID", id)
	} else {
		requireKind(t, err, domain.ErrorKindInvalidRunID)
	}
	if _, err := s.ReadEvents(testBackground, id); err == nil {
		t.Errorf("ReadEvents(%q) succeeded, want INVALID_RUN_ID", id)
	} else {
		requireKind(t, err, domain.ErrorKindInvalidRunID)
	}
	if lock, err := s.WithLock(context.Background(), id); err == nil {
		_ = lock.Unlock()
		t.Errorf("WithLock(%q) succeeded, want INVALID_RUN_ID", id)
	} else {
		requireKind(t, err, domain.ErrorKindInvalidRunID)
	}
}

// advWriteFixture writes a raw fixture file directly into the run directory,
// bypassing the store, the way the corrupt-fixture tests seed on-disk state.
func advWriteFixture(t *testing.T, root, name string, content []byte) {
	t.Helper()
	dir := runDirOnDisk(root, testRunID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("MkdirAll(%q) = %v, want nil", dir, err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, content, 0o600); err != nil {
		t.Fatalf("WriteFile(%q) = %v, want nil", p, err)
	}
}

// advCheckRecord validates a record read back from the store: non-zero,
// domain-valid, and belonging to the requested run.
func advCheckRecord(rec domain.RunRecord, id string) error {
	if rec == (domain.RunRecord{}) {
		return errors.New("record is the zero value")
	}
	if rec.RunID != id {
		return fmt.Errorf("record run id = %q, want %q", rec.RunID, id)
	}
	if err := domain.ValidateRunRecord(rec); err != nil {
		return fmt.Errorf("record failed validation: %w", err)
	}
	return nil
}

// --- 1. Top-level JSON document shapes for run.json -----------------------

func TestAdversarialRecordRejectsNonObjectDocuments(t *testing.T) {
	t.Parallel()

	validLine, err := encodeJSONLine(testRecord(t, testRunID))
	if err != nil {
		t.Fatalf("encodeJSONLine = %v, want nil", err)
	}
	bom := append([]byte{0xEF, 0xBB, 0xBF}, validLine...)
	arrayOfRecords := []byte("[" + strings.TrimSuffix(string(validLine), "\n") + "]\n")

	cases := map[string][]byte{
		"json null":             []byte("null\n"),
		"empty array":           []byte("[]\n"),
		"number":                []byte("42\n"),
		"string":                []byte("\"skewdeploy\"\n"),
		"boolean":               []byte("true\n"),
		"empty string":          []byte("\"\"\n"),
		"array of valid record": arrayOfRecords,
		"utf-8 bom prefix":      bom,
		"bom only":              {0xEF, 0xBB, 0xBF},
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, root := newTestStore(t, Options{})
			advWriteFixture(t, root, recordFileName, content)

			rec, err := s.ReadRecord(testBackground, testRunID)
			// Fail-closed contract: never a nil error, never a zero-value
			// record masquerading as success.
			if err == nil {
				t.Fatalf("ReadRecord succeeded on %s (rec=%+v), want INVALID_RECORD", name, rec)
			}
			if rec != (domain.RunRecord{}) {
				t.Fatalf("ReadRecord returned non-zero record %+v alongside error %v", rec, err)
			}
			requireKind(t, err, domain.ErrorKindInvalidRecord)
		})
	}
}

func TestAdversarialRecordEmptyObjectClassifiesAsInvalidRecord(t *testing.T) {
	t.Parallel()

	// An empty object decodes into a zero-value RunRecord. Validation then
	// fails inside NormalizeRunID(""), whose error carries INVALID_RUN_ID, so
	// kindOfRunError surfaces INVALID_RUN_ID rather than INVALID_RECORD. The
	// record is still fail-closed (non-nil error, zero record); the kind is
	// pinned here as observed and flagged in review — the ADR groups corrupt
	// durable documents under INVALID_RECORD.
	s, root := newTestStore(t, Options{})
	advWriteFixture(t, root, recordFileName, []byte("{}\n"))

	rec, err := s.ReadRecord(testBackground, testRunID)
	if err == nil {
		t.Fatalf("ReadRecord on {} succeeded (rec=%+v), want classified error", rec)
	}
	if rec != (domain.RunRecord{}) {
		t.Fatalf("ReadRecord returned non-zero record %+v alongside error %v", rec, err)
	}
	// A durable document that fails validation is corrupt state, so a read
	// classifies it as INVALID_RECORD even though the underlying domain kind
	// is INVALID_RUN_ID. A write keeps the domain kind, because there the
	// record is caller input rather than durable state.
	requireKind(t, err, domain.ErrorKindInvalidRecord)
}

// --- 2. Hostile run identifiers --------------------------------------------

func TestAdversarialHostileRunIDsRejected(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})

	hostile := map[string]string{
		"unicode middle dot":    "run\u00b70001abcd",
		"one dot leader":        "run\u20240001abcd",
		"fullwidth full stop":   "run\uff0e0001abcd",
		"ideographic full stop": "run\u30010001abcd",
		"non-breaking hyphen":   "run\u20110001abcd",
		"trailing dot":          "run-0001-abcd.",
		"trailing space":        "run-0001-abcd ",
		"leading dot":           ".run-0001-abcd",
		"single dot":            ".",
		"double dot":            "..",
		"embedded dot dot":      "run..0001abcd",
		"mixed case hex upper":  "0123456789ABCDEF",
		"mixed case token":      "Run-0001-abcd",
		"uppercase token":       "RUN-0001-ABCD",
		"65 byte id":            strings.Repeat("a", 65),
	}
	for name, id := range hostile {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			advAssertRunIDRejected(t, s, id)
		})
	}

	t.Run("case-only mutations of a valid id", func(t *testing.T) {
		t.Parallel()
		for _, id := range []string{
			"Run-0001-abcd",
			"rUN-0001-ABCD",
			"run-0001-ABCD",
			"RUN-0001-ABCD",
			"run-0001-Abcd",
		} {
			advAssertRunIDRejected(t, s, id)
		}
	})

	t.Run("windows reserved device names", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS != goosWindows {
			// Reserved device names (CON, NUL, AUX, ...) are a Windows
			// filesystem hazard; on other platforms the assertion is
			// meaningless. The run-id grammar rejects them everywhere
			// (uppercase/length), but the reserved-name property is only
			// enforceable on the platform that has the hazard.
			return
		}
		for _, id := range []string{"CON", "NUL", "AUX", "PRN", "COM1", "LPT1"} {
			advAssertRunIDRejected(t, s, id)
		}
	})
}

// --- 3. Filesystem hostility inside the run directory ----------------------

func TestAdversarialSymlinkedRunDirTargetingRootRejected(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == goosWindows {
		// Creating a symlink on Windows needs SeCreateSymbolicLinkPrivilege,
		// which CI runners do not always grant; the symlinked-run-dir case is
		// covered on POSIX instead.
		return
	}

	s, root := newTestStore(t, Options{})
	id := testRunID
	// The target lives *inside* the state root, so "the link escapes the
	// root" is not what saves us here — the run directory itself must be
	// rejected for being a symlink, wherever it points.
	inside := filepath.Join(root, "elsewhere")
	if err := os.MkdirAll(inside, 0o700); err != nil {
		t.Fatalf("MkdirAll(inside) = %v, want nil", err)
	}
	if err := os.Symlink(inside, runDirOnDisk(root, id)); err != nil {
		t.Fatalf("Symlink = %v, want nil", err)
	}
	if _, err := s.ReadRecord(testBackground, id); err == nil {
		t.Fatalf("ReadRecord succeeded on a symlinked run dir, want PATH_ESCAPE")
	} else {
		requireKind(t, err, domain.ErrorKindPathEscape)
	}
	if err := s.WriteRecord(testBackground, id, nil, testRecord(t, id)); err == nil {
		t.Fatalf("WriteRecord succeeded on a symlinked run dir, want PATH_ESCAPE")
	} else {
		requireKind(t, err, domain.ErrorKindPathEscape)
	}
	if err := s.AppendEvent(testBackground, id, nil, testEvent(1)); err == nil {
		t.Fatalf("AppendEvent succeeded on a symlinked run dir, want PATH_ESCAPE")
	} else {
		requireKind(t, err, domain.ErrorKindPathEscape)
	}
	if _, err := s.ReadEvents(testBackground, id); err == nil {
		t.Fatalf("ReadEvents succeeded on a symlinked run dir, want PATH_ESCAPE")
	} else {
		requireKind(t, err, domain.ErrorKindPathEscape)
	}
}

func TestAdversarialSymlinkedRunRecordRejectedAndNotFollowed(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == goosWindows {
		// See TestAdversarialSymlinkedRunDirTargetingRootRejected: symlink
		// creation is privilege-gated on Windows.
		return
	}

	s, root := newTestStore(t, Options{})
	id := testRunID
	dir := runDirOnDisk(root, testRunID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("MkdirAll = %v, want nil", err)
	}
	// The symlink target holds bytes that would fail record validation if
	// they were ever read; a followed link therefore yields a different
	// (detectable) outcome than a rejected one.
	target := filepath.Join(root, "elsewhere.json")
	payload := []byte("attacker-controlled bytes that are not a record\n")
	if err := os.WriteFile(target, payload, 0o600); err != nil {
		t.Fatalf("WriteFile(target) = %v, want nil", err)
	}
	if err := os.Symlink(target, filepath.Join(dir, recordFileName)); err != nil {
		t.Fatalf("Symlink = %v, want nil", err)
	}

	_, err := s.ReadRecord(testBackground, id)
	requireKind(t, err, domain.ErrorKindPathEscape)

	got, rerr := os.ReadFile(target) //nolint:gosec // test-only: target is written by this test inside its own t.TempDir
	if rerr != nil {
		t.Fatalf("ReadFile(target) = %v, want nil", rerr)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("symlink target was modified: got %q, want %q", got, payload)
	}
	info, lerr := os.Lstat(filepath.Join(dir, recordFileName))
	if lerr != nil {
		t.Fatalf("Lstat(run.json) = %v, want nil", lerr)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("run.json is no longer a symlink after ReadRecord; the link must be rejected, not replaced")
	}
}

func TestAdversarialRunPathAsRegularFileRejected(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	id := testRunID
	if err := os.MkdirAll(filepath.Join(root, runsDirName), 0o700); err != nil {
		t.Fatalf("MkdirAll(runs) = %v, want nil", err)
	}
	file := runDirOnDisk(root, id)
	original := []byte("a regular file squatting on the run path")
	if err := os.WriteFile(file, original, 0o600); err != nil {
		t.Fatalf("WriteFile = %v, want nil", err)
	}

	if _, err := s.ReadRecord(testBackground, id); err == nil {
		t.Fatalf("ReadRecord succeeded on a regular-file run path")
	} else {
		requireKind(t, err, domain.ErrorKindStoreIOFailed)
	}
	if err := s.WriteRecord(testBackground, id, nil, testRecord(t, id)); err == nil {
		t.Fatalf("WriteRecord succeeded on a regular-file run path")
	} else {
		requireKind(t, err, domain.ErrorKindStoreIOFailed)
	}
	if err := s.AppendEvent(testBackground, id, nil, testEvent(1)); err == nil {
		t.Fatalf("AppendEvent succeeded on a regular-file run path")
	} else {
		requireKind(t, err, domain.ErrorKindStoreIOFailed)
	}
	if _, err := s.ReadEvents(testBackground, id); err == nil {
		t.Fatalf("ReadEvents succeeded on a regular-file run path")
	} else {
		requireKind(t, err, domain.ErrorKindStoreIOFailed)
	}
	if lock, err := s.WithLock(context.Background(), id); err == nil {
		_ = lock.Unlock()
		t.Fatalf("WithLock succeeded on a regular-file run path")
	} else {
		requireKind(t, err, domain.ErrorKindStoreIOFailed)
	}

	got, rerr := os.ReadFile(file) //nolint:gosec // test-only: file is written by this test inside its own t.TempDir
	if rerr != nil {
		t.Fatalf("ReadFile(run path) = %v, want nil", rerr)
	}
	if !bytes.Equal(got, original) {
		t.Fatalf("regular-file run path was modified: got %q, want %q", got, original)
	}
}

func TestAdversarialLockPathAsRegularFileFailsClosed(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	id := testRunID
	dir := runDirOnDisk(root, testRunID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("MkdirAll = %v, want nil", err)
	}
	lockFile := filepath.Join(dir, lockDirName)
	original := []byte("occupied")
	if err := os.WriteFile(lockFile, original, 0o600); err != nil {
		t.Fatalf("WriteFile(lock) = %v, want nil", err)
	}

	// Must fail closed: classified error, no panic, and the squatting file
	// must not be removed or converted into a lock directory.
	lock, err := s.WithLock(context.Background(), id)
	if err == nil {
		_ = lock.Unlock()
		t.Fatalf("WithLock succeeded with a regular file at the lock path")
	}
	requireKind(t, err, domain.ErrorKindStoreLocked)

	if err := s.AppendEvent(testBackground, id, nil, testEvent(1)); err == nil {
		t.Fatalf("AppendEvent succeeded with a regular file at the lock path")
	} else {
		requireKind(t, err, domain.ErrorKindStoreLocked)
	}

	info, lerr := os.Lstat(lockFile)
	if lerr != nil {
		t.Fatalf("Lstat(lock) = %v, want nil", lerr)
	}
	if info.IsDir() {
		t.Fatalf("lock path was converted from regular file to directory")
	}
	got, rerr := os.ReadFile(lockFile) //nolint:gosec // test-only: lockFile is created by this test inside its own t.TempDir
	if rerr != nil {
		t.Fatalf("ReadFile(lock) = %v, want nil", rerr)
	}
	if !bytes.Equal(got, original) {
		t.Fatalf("lock file content changed: got %q, want %q", got, original)
	}
}

func TestAdversarialEventsPathAsDirectoryRejected(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	seedRunRecord(t, s)
	id := testRunID
	dir := runDirOnDisk(root, testRunID)
	if err := os.MkdirAll(filepath.Join(dir, eventsFileName), 0o700); err != nil {
		t.Fatalf("MkdirAll(events-as-dir) = %v, want nil", err)
	}
	if _, err := s.ReadEvents(testBackground, id); err == nil {
		t.Fatalf("ReadEvents succeeded with events.jsonl as a directory")
	} else {
		requireKind(t, err, domain.ErrorKindStoreIOFailed)
	}
	if err := s.AppendEvent(testBackground, id, nil, testEvent(1)); err == nil {
		t.Fatalf("AppendEvent succeeded with events.jsonl as a directory")
	} else {
		requireKind(t, err, domain.ErrorKindStoreIOFailed)
	}
	info, err := os.Lstat(filepath.Join(dir, eventsFileName))
	if err != nil {
		t.Fatalf("Lstat(events.jsonl) = %v, want nil", err)
	}
	if !info.IsDir() {
		t.Fatalf("events.jsonl is no longer a directory; the store must not replace it")
	}
}

func TestAdversarialLeftoverTempFileIsIgnored(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	id := testRunID
	if err := s.WriteRecord(testBackground, id, nil, testRecord(t, id)); err != nil {
		t.Fatalf("WriteRecord = %v, want nil", err)
	}
	if err := s.AppendEvent(testBackground, id, nil, testEvent(1)); err != nil {
		t.Fatalf("AppendEvent = %v, want nil", err)
	}
	dir := runDirOnDisk(root, testRunID)
	tmp := filepath.Join(dir, tempFilePrefix+"deadbeefdeadbeefdeadbeefdeadbeef"+tempFileSuffix)
	garbage := []byte("{ this is not a record and must never be parsed\n")
	if err := os.WriteFile(tmp, garbage, 0o600); err != nil {
		t.Fatalf("WriteFile(tmp) = %v, want nil", err)
	}

	rec, err := s.ReadRecord(testBackground, id)
	if err != nil {
		t.Fatalf("ReadRecord with leftover temp file = %v, want nil", err)
	}
	if rec.RunID != id {
		t.Fatalf("RunID = %q, want %q", rec.RunID, id)
	}
	events, err := s.ReadEvents(testBackground, id)
	if err != nil {
		t.Fatalf("ReadEvents with leftover temp file = %v, want nil", err)
	}
	if len(events) != 1 || events[0].Seq != 1 {
		t.Fatalf("events = %+v, want exactly [seq 1]", events)
	}
	got, rerr := os.ReadFile(tmp) //nolint:gosec // test-only: tmp is the store-owned temp file this test inspected in its own t.TempDir
	if rerr != nil {
		t.Fatalf("ReadFile(tmp) = %v, want nil", rerr)
	}
	if !bytes.Equal(got, garbage) {
		t.Fatalf("leftover temp file was modified: got %q, want %q", got, garbage)
	}
}

// --- 5. Event ledger hostile inputs (fixtures written directly to disk) ----

func advEventLine(t *testing.T, seq uint64) string {
	t.Helper()
	line, err := encodeJSONLine(testEvent(seq))
	if err != nil {
		t.Fatalf("encodeJSONLine = %v, want nil", err)
	}
	return string(line)
}

func TestAdversarialLedgerEmptyAndNewlineOnlyFiles(t *testing.T) {
	t.Parallel()

	t.Run("zero byte active ledger is corruption", func(t *testing.T) {
		t.Parallel()
		s, root := newTestStore(t, Options{})
		advWriteFixture(t, root, eventsFileName, nil)
		// The store renames the active ledger away during rotation and
		// creates a new one on the next append, so it is absent rather than
		// empty. A present zero-length ledger can only be a foreign writer or
		// a truncated append, and it is indistinguishable from one, so it is
		// classified corruption instead of an empty ledger.
		events, err := s.ReadEvents(testBackground, testRunID)
		requireKind(t, err, domain.ErrorKindInvalidRecord)
		if events != nil {
			t.Fatalf("ReadEvents returned %+v alongside error %v, want nil events", events, err)
		}
	})

	t.Run("zero byte previous ledger is corruption", func(t *testing.T) {
		t.Parallel()
		s, root := newTestStore(t, Options{})
		advWriteFixture(t, root, eventsFileName, []byte(advEventLine(t, 1)))
		advWriteFixture(t, root, eventsPreviousFileName, nil)
		_, err := s.ReadEvents(testBackground, testRunID)
		requireKind(t, err, domain.ErrorKindInvalidRecord)
	})

	t.Run("absent ledgers are an empty ledger, not corruption", func(t *testing.T) {
		t.Parallel()
		s, _ := newTestStore(t, Options{})
		// A run directory that exists but holds no ledger files at all is a
		// legitimate empty ledger: the files are absent, not empty.
		if err := s.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID)); err != nil {
			t.Fatalf("seed WriteRecord = %v, want nil", err)
		}
		events, err := s.ReadEvents(testBackground, testRunID)
		if err != nil {
			t.Fatalf("ReadEvents with absent ledgers = %v, want nil", err)
		}
		if len(events) != 0 {
			t.Fatalf("events = %+v, want empty", events)
		}
		if err := s.AppendEvent(testBackground, testRunID, nil, testEvent(1)); err != nil {
			t.Fatalf("AppendEvent after absent ledger = %v, want nil", err)
		}
	})

	t.Run("sole newline is rejected as corruption", func(t *testing.T) {
		t.Parallel()
		s, root := newTestStore(t, Options{})
		// A one-byte ledger of "\n" is an empty interior line, which the
		// ledger decoder rejects — note the asymmetry with the zero-byte
		// case above.
		advWriteFixture(t, root, eventsFileName, []byte("\n"))
		events, err := s.ReadEvents(testBackground, testRunID)
		if err == nil {
			t.Fatalf("ReadEvents on newline-only ledger succeeded (events=%+v), want INVALID_RECORD", events)
		}
		if events != nil {
			t.Fatalf("ReadEvents returned %+v alongside error %v, want nil events", events, err)
		}
		requireKind(t, err, domain.ErrorKindInvalidRecord)
	})
}

func TestAdversarialLedgerCRLFAndTrailingWhitespace(t *testing.T) {
	t.Parallel()

	// A CRLF line terminator and trailing spaces or tabs after the closing brace
	// are classified corruption. encoding/json would tolerate them because it
	// treats '\r', '\t' and ' ' as JSON whitespace, but the store only ever
	// writes `}\n`, so either shape proves a foreign writer, a text-mode
	// transfer, or a tampering attempt rather than a store artefact.
	line1 := strings.TrimSuffix(advEventLine(t, 1), "\n")
	line2 := strings.TrimSuffix(advEventLine(t, 2), "\n")

	reject := map[string]string{
		"crlf line endings":            line1 + "\r\n" + line2 + "\r\n",
		"trailing space after closing": line1 + "   \n" + line2 + "\n",
		"trailing tab after closing":   line1 + " \t\n" + line2 + "\n",
		"carriage return mid ledger":   line1 + "\n" + line2 + "\r\n",
	}
	for name, content := range reject {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, root := newTestStore(t, Options{})
			advWriteFixture(t, root, eventsFileName, []byte(content))
			events, err := s.ReadEvents(testBackground, testRunID)
			requireKind(t, err, domain.ErrorKindInvalidRecord)
			if events != nil {
				t.Fatalf("ReadEvents returned %+v alongside error %v, want nil events", events, err)
			}
		})
	}
}

// A rotated-out ledger that does not end exactly one sequence below the
// active ledger's first entry means the log was rolled back or tampered with.
// The append path must refuse to continue a sequence from such a log rather
// than quietly resuming from the active ledger alone.
func TestAdversarialAppendRejectsRolledBackPreviousLedger(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	seedRunRecord(t, s)
	active := advEventLine(t, 4) + advEventLine(t, 5)
	rolledBack := advEventLine(t, 1) + advEventLine(t, 2)
	advWriteFixture(t, root, eventsFileName, []byte(active))
	advWriteFixture(t, root, eventsPreviousFileName, []byte(rolledBack))

	err := s.AppendEvent(testBackground, testRunID, nil, testEvent(6))
	requireKind(t, err, domain.ErrorKindInvalidRecord)

	// The read path fails closed on the same state.
	events, rerr := s.ReadEvents(testBackground, testRunID)
	requireKind(t, rerr, domain.ErrorKindInvalidRecord)
	if events != nil {
		t.Fatalf("ReadEvents returned %+v alongside error %v, want nil events", events, rerr)
	}

	// The ledger must be untouched: the refused append left no progress.
	if err := s.AppendEvent(testBackground, testRunID, nil, testEvent(6)); err == nil {
		t.Fatal("second AppendEvent on a rolled-back ledger succeeded, want INVALID_RECORD")
	}
}

func TestAdversarialLedgerRejectsDuplicateJSONKey(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	// Raw encoding/json keeps the last value of a duplicated key, which
	// would silently yield seq=2 and pass contiguity checks. The store
	// guards against this with checkNoDuplicateKeys before decoding; this
	// test pins that contract (ADR 0004 classifies duplicate keys as a
	// corruption failure).
	dup := `{"seq":1,"seq":2,"ts":"2026-12-10T12:00:00Z","type":"LEASE_HEARTBEAT","detail":"heartbeat ok","redacted":true}` + "\n"
	advWriteFixture(t, root, eventsFileName, []byte(dup))

	events, err := s.ReadEvents(testBackground, testRunID)
	if err == nil {
		t.Fatalf("ReadEvents accepted a duplicate JSON key (events=%+v); ADR 0004 requires a classified failure", events)
	}
	if events != nil {
		t.Fatalf("ReadEvents returned %+v alongside error %v, want nil events", events, err)
	}
	requireKind(t, err, domain.ErrorKindInvalidRecord)
}

func TestAdversarialLedgerRejectsTwoObjectsOnOneLine(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	line1 := strings.TrimSuffix(advEventLine(t, 1), "\n")
	line2 := strings.TrimSuffix(advEventLine(t, 2), "\n")
	advWriteFixture(t, root, eventsFileName, []byte(line1+line2+"\n"))

	events, err := s.ReadEvents(testBackground, testRunID)
	if err == nil {
		t.Fatalf("ReadEvents accepted two objects on one line (events=%+v), want INVALID_RECORD", events)
	}
	if events != nil {
		t.Fatalf("ReadEvents returned %+v alongside error %v, want nil events", events, err)
	}
	requireKind(t, err, domain.ErrorKindInvalidRecord)
}

func TestAdversarialLedgerLineExceedingMaxEventBytesRejected(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{MaxEventBytes: 64})
	seedRunRecord(t, s)
	// 65 bytes of payload on one line plus the newline: over the configured
	// per-line bound. It is not required to be valid JSON; the bound is
	// enforced before interpretation.
	advWriteFixture(t, root, eventsFileName, append(bytes.Repeat([]byte("a"), 65), '\n'))

	events, err := s.ReadEvents(testBackground, testRunID)
	if err == nil {
		t.Fatalf("ReadEvents accepted an oversized line (events=%+v), want CAPTURE_LIMIT", events)
	}
	if events != nil {
		t.Fatalf("ReadEvents returned %+v alongside error %v, want nil events", events, err)
	}
	requireKind(t, err, domain.ErrorKindCaptureLimit)

	// The append path enforces the same bound when re-validating the ledger.
	err = s.AppendEvent(testBackground, testRunID, nil, testEvent(1))
	requireKind(t, err, domain.ErrorKindCaptureLimit)
}

func TestAdversarialLedgerFinalLineMissingNewlineRejected(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	fixture := strings.TrimSuffix(advEventLine(t, 1), "\n")
	advWriteFixture(t, root, eventsFileName, []byte(fixture))

	events, err := s.ReadEvents(testBackground, testRunID)
	if err == nil {
		t.Fatalf("ReadEvents accepted a ledger without a trailing newline (events=%+v), want INVALID_RECORD", events)
	}
	if events != nil {
		t.Fatalf("ReadEvents returned %+v alongside error %v, want nil events", events, err)
	}
	requireKind(t, err, domain.ErrorKindInvalidRecord)
}

func TestAdversarialLedgerRollbackPreviousAheadOfActiveRejected(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	// Rollback shape: the active ledger was replaced by an older snapshot
	// (seqs 1-2) while the previous ledger still holds seqs 3-4. Reads must
	// fail closed rather than serve an inconsistent history.
	prev := advEventLine(t, 1) + advEventLine(t, 2) + advEventLine(t, 3) + advEventLine(t, 4)
	active := advEventLine(t, 1) + advEventLine(t, 2)
	advWriteFixture(t, root, eventsPreviousFileName, []byte(prev))
	advWriteFixture(t, root, eventsFileName, []byte(active))

	events, err := s.ReadEvents(testBackground, testRunID)
	if err == nil {
		t.Fatalf("ReadEvents accepted a rolled-back ledger (events=%+v), want INVALID_RECORD", events)
	}
	if events != nil {
		t.Fatalf("ReadEvents returned %+v alongside error %v, want nil events", events, err)
	}
	requireKind(t, err, domain.ErrorKindInvalidRecord)
}

func TestAdversarialCorruptPreviousLedgerFailsClosed(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	// Active ledger is perfectly valid; the previous ledger is not JSON.
	// The reader must fail closed instead of ignoring the corrupt file.
	advWriteFixture(t, root, eventsFileName, []byte(advEventLine(t, 1)))
	advWriteFixture(t, root, eventsPreviousFileName, []byte("\xff\xfe not json\n"))

	events, err := s.ReadEvents(testBackground, testRunID)
	if err == nil {
		t.Fatalf("ReadEvents ignored a corrupt events.previous.jsonl (events=%+v), want INVALID_RECORD", events)
	}
	if events != nil {
		t.Fatalf("ReadEvents returned %+v alongside error %v, want nil events", events, err)
	}
	requireKind(t, err, domain.ErrorKindInvalidRecord)
}

// --- 6. Rotation invariants and stray temp files ---------------------------

func TestAdversarialRotationLeavesNoStrayTempFiles(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{MaxEvents: 2})
	seedRunRecord(t, s)
	id := testRunID
	const total = 25
	for seq := uint64(1); seq <= total; seq++ {
		if err := s.AppendEvent(testBackground, id, nil, testEvent(seq)); err != nil {
			t.Fatalf("AppendEvent(seq=%d) = %v, want nil", seq, err)
		}
	}

	dir := runDirOnDisk(root, testRunID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%q) = %v, want nil", dir, err)
	}
	ledgers := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), tempFilePrefix) && strings.HasSuffix(e.Name(), tempFileSuffix) {
			t.Fatalf("stray temp file %q accumulated in the run directory", e.Name())
		}
		switch e.Name() {
		case eventsFileName, eventsPreviousFileName:
			ledgers++
		case recordFileName, lockDirName:
			// The seeded record and the lock directory are expected durable
			// state; only stray temp files are a defect.
		default:
			t.Fatalf("unexpected entry %q in run directory after appends", e.Name())
		}
	}
	if ledgers != 2 {
		t.Fatalf("ledger file count = %d, want exactly 2 (%s and %s)", ledgers, eventsFileName, eventsPreviousFileName)
	}

	events, err := s.ReadEvents(testBackground, id)
	if err != nil {
		t.Fatalf("ReadEvents after rotations = %v, want nil", err)
	}
	if len(events) == 0 || len(events) > 2*2 {
		t.Fatalf("retained %d events, want between 1 and 4", len(events))
	}
	for i, e := range events {
		if i > 0 && e.Seq != events[i-1].Seq+1 {
			t.Fatalf("events[%d].Seq = %d, want %d (contiguous)", i, e.Seq, events[i-1].Seq+1)
		}
	}
	if got := events[len(events)-1].Seq; got != total {
		t.Fatalf("last retained seq = %d, want %d", got, total)
	}

	// Corrupting the rotated-out file must fail reads closed.
	prevPath := filepath.Join(dir, eventsPreviousFileName)
	original, err := os.ReadFile(prevPath) //nolint:gosec // test-only: prevPath is inside the store root this test created in its own t.TempDir
	if err != nil {
		t.Fatalf("ReadFile(previous) = %v, want nil", err)
	}
	corrupted := append([]byte(nil), original...)
	corrupted[0] = '!'
	if err := os.WriteFile(prevPath, corrupted, 0o600); err != nil { //nolint:gosec // test-only: prevPath is inside the store root this test created in its own t.TempDir
		t.Fatalf("WriteFile(previous) = %v, want nil", err)
	}
	if _, err := s.ReadEvents(testBackground, id); err == nil {
		t.Fatalf("ReadEvents succeeded with a corrupt events.previous.jsonl, want INVALID_RECORD")
	} else {
		requireKind(t, err, domain.ErrorKindInvalidRecord)
	}
}

// --- 7. Atomicity invariants  ----------------------------------------------

func TestAdversarialConcurrentWriteRecordSameStoreSameRun(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	id := testRunID
	if err := s.WriteRecord(testBackground, id, nil, testRecord(t, id)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}

	const workers = 8
	const writesPerWorker = 4
	errs := make(chan error, workers*2*writesPerWorker)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < writesPerWorker; i++ {
				rec, err := domain.NewRunRecord(id, testTime().Add(time.Duration(w*writesPerWorker+i+1)*time.Minute))
				if err != nil {
					errs <- fmt.Errorf("worker %d: NewRunRecord: %w", w, err)
					continue
				}
				if err := s.WriteRecord(testBackground, id, nil, rec); err != nil {
					errs <- fmt.Errorf("worker %d write %d: %w", w, i, err)
					continue
				}
				got, err := s.ReadRecord(testBackground, id)
				if err != nil {
					errs <- fmt.Errorf("worker %d read after write %d: %w", w, i, err)
					continue
				}
				if err := advCheckRecord(got, id); err != nil {
					errs <- fmt.Errorf("worker %d read after write %d: %w", w, i, err)
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	// Final independent check: the file on disk is exactly one complete,
	// decodable record — never a torn interleaving of two writes.
	raw, err := os.ReadFile(filepath.Join(runDirOnDisk(root, id), recordFileName))
	if err != nil {
		t.Fatalf("ReadFile(run.json) = %v, want nil", err)
	}
	var rec domain.RunRecord
	if err := decodeJSONValue(raw, &rec); err != nil {
		t.Fatalf("run.json does not decode as one complete document after concurrent writes: %v\n%s", err, raw)
	}
	if err := advCheckRecord(rec, id); err != nil {
		t.Fatalf("run.json failed validation after concurrent writes: %v", err)
	}
}

func TestAdversarialPreRenameFailureKeepsPreviousRecordByteIdentical(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	id := testRunID
	v1 := testRecord(t, id)
	if err := s.WriteRecord(testBackground, id, nil, v1); err != nil {
		t.Fatalf("WriteRecord(v1) = %v, want nil", err)
	}
	// Acquire before the byte snapshot: acquiring legitimately rewrites the
	// record, and this test pins that a *failed* write changes nothing.
	lease := acquireTestLease(t, s, id)
	path := filepath.Join(runDirOnDisk(root, id), recordFileName)
	before, err := os.ReadFile(path) //nolint:gosec // test-only: path is run.json inside the store root this test created in its own t.TempDir
	if err != nil {
		t.Fatalf("ReadFile(before) = %v, want nil", err)
	}

	s.beforeRename = func() error { return errors.New("injected pre-rename abort") }
	err = s.WriteRecord(testBackground, id, lease, runningRecord(v1))
	requireKind(t, err, domain.ErrorKindStoreIOFailed)

	after, rerr := os.ReadFile(path) //nolint:gosec // test-only: path is run.json inside the store root this test created in its own t.TempDir
	if rerr != nil {
		t.Fatalf("ReadFile(after) = %v, want nil", rerr)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("run.json changed across an injected pre-rename failure:\nbefore: %s\nafter:  %s", before, after)
	}
}

func TestAdversarialPostAppendFailureIsReportedNotSwallowed(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	id := testRunID
	seedRunRecord(t, s)
	s.afterAppend = func() error { return errors.New("injected post-append fault") }
	err := s.AppendEvent(testBackground, id, nil, testEvent(1))
	// The failure must surface; the caller must never observe success.
	requireKind(t, err, domain.ErrorKindStoreIOFailed)

	// Pin the durability semantics of the injection point: the bytes are
	// already on disk when afterAppend fires, so the ledger is readable and
	// contains the event, even though the call reported failure.
	s.afterAppend = nil
	events, rerr := s.ReadEvents(testBackground, id)
	if rerr != nil {
		t.Fatalf("ReadEvents after injected post-append fault = %v, want nil", rerr)
	}
	if len(events) != 1 || events[0].Seq != 1 {
		t.Fatalf("events = %+v, want exactly [seq 1]", events)
	}
}

// --- 8. Sleep-safety self-check  --------------------------------------------

func TestAdversarialTestsDoNotUseSleep(t *testing.T) {
	t.Parallel()

	// Governance rule: tests in this package must never wait on wall-clock
	// sleeps; they synchronize with channels, WaitGroups, or context. This
	// test reads the package's own test sources and fails if the pattern
	// appears anywhere. The needle is assembled from parts so this file
	// does not match itself.
	needle := "time." + "Sleep("
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir(.) = %v, want nil", err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		data, err := os.ReadFile(entry.Name())
		if err != nil {
			t.Fatalf("ReadFile(%q) = %v, want nil", entry.Name(), err)
		}
		if bytes.Contains(data, []byte(needle)) {
			t.Errorf("%s contains a sleep-based wait; use channels, sync.WaitGroup, or context cancellation instead", entry.Name())
		}
	}
}
