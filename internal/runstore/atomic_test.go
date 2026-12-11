package runstore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

func TestAtomicWriteInitialRecordIsFullJSON(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	id := testRunID
	rec := testRecord(t, id)
	// HTML-significant characters must be escaped in the durable payload.
	rec.Error = &domain.ReportError{Kind: domain.ErrorKindTimeout, Message: "a<b&c>"}

	if err := s.WriteRecord(testBackground, id, nil, rec); err != nil {
		t.Fatalf("WriteRecord = %v, want nil", err)
	}
	raw := readRunFile(t, s, recordFileName)
	if !strings.HasSuffix(string(raw), "\n") {
		t.Fatalf("run.json does not end with a newline")
	}
	if !strings.Contains(string(raw), `\u003c`) {
		t.Fatalf("run.json does not HTML-escape '<': %s", raw)
	}
	var decoded domain.RunRecord
	if err := decodeJSONValue(raw, &decoded); err != nil {
		t.Fatalf("decodeJSONValue = %v, want nil", err)
	}
	if decoded.RunID != id || decoded.Status != rec.Status || !decoded.CreatedAt.Equal(rec.CreatedAt) {
		t.Fatalf("decoded record = %+v, want run id %q status %q", decoded, id, rec.Status)
	}
	got, err := s.ReadRecord(testBackground, id)
	if err != nil {
		t.Fatalf("ReadRecord = %v, want nil", err)
	}
	if got.RunID != id || got.Status != domain.RunStatusCreated {
		t.Fatalf("ReadRecord = %+v, want CREATED record for %q", got, id)
	}
	requireNoTempFiles(t, runDirOnDisk(root, id))
}

func TestAtomicWritePreRenameFailureKeepsPreviousRecord(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	id := testRunID
	rec1 := testRecord(t, id)
	if err := s.WriteRecord(testBackground, id, nil, rec1); err != nil {
		t.Fatalf("WriteRecord(v1) = %v, want nil", err)
	}

	dir := runDirOnDisk(root, id)
	keep := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(keep, []byte("keep me"), 0o600); err != nil {
		t.Fatalf("WriteFile(keep.txt) = %v, want nil", err)
	}

	lease := acquireTestLease(t, s, id)
	s.beforeRename = func() error { return errors.New("injected pre-rename abort") }
	err := s.WriteRecord(testBackground, id, lease, runningRecord(rec1))
	requireKind(t, err, domain.ErrorKindStoreIOFailed)

	// The previous record is intact and complete.
	got, rerr := s.ReadRecord(testBackground, id)
	if rerr != nil {
		t.Fatalf("ReadRecord after failed write = %v, want nil", rerr)
	}
	if got.Status != domain.RunStatusCreated {
		t.Fatalf("record status = %q after failed write, want CREATED", got.Status)
	}

	// Only this attempt's temp file is removed; unrelated files are untouched.
	requireNoTempFiles(t, dir)
	if data := readRunFile(t, s, "keep.txt"); string(data) != "keep me" {
		t.Fatalf("unrelated file changed: content=%q", data)
	}
}

func TestAtomicWritePostRenameFailureLeavesCompleteOldOrNewJSON(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	id := testRunID
	rec1 := testRecord(t, id)
	if err := s.WriteRecord(testBackground, id, nil, rec1); err != nil {
		t.Fatalf("WriteRecord(v1) = %v, want nil", err)
	}

	lease := acquireTestLease(t, s, id)
	s.afterRename = func() error { return errors.New("injected post-rename fault") }
	err := s.WriteRecord(testBackground, id, lease, runningRecord(rec1))
	// Falsification case: a broken implementation that returned success
	// after a failed rename would be caught here — the failure must be
	// reported, never swallowed.
	requireKind(t, err, domain.ErrorKindStoreIOFailed)

	// The rename already replaced the destination atomically, so the durable
	// file is the complete new record — never truncated or half-written.
	raw := readRunFile(t, s, recordFileName)
	var decoded domain.RunRecord
	if err := decodeJSONValue(raw, &decoded); err != nil {
		t.Fatalf("run.json is not one complete JSON value after post-rename fault: %v", err)
	}
	if decoded.Status != domain.RunStatusRunning {
		t.Fatalf("decoded status = %q, want RUNNING", decoded.Status)
	}
	got, rerr := s.ReadRecord(testBackground, id)
	if rerr != nil {
		t.Fatalf("ReadRecord = %v, want nil", rerr)
	}
	if got.Status != domain.RunStatusRunning || got.Lease == nil {
		t.Fatalf("ReadRecord = %+v, want RUNNING record with lease", got)
	}
	requireNoTempFiles(t, runDirOnDisk(root, id))
}

func TestAtomicWriteRenameOntoDirectoryFailsClosed(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{})
	id := testRunID
	dir := runDirOnDisk(root, id)
	if err := os.MkdirAll(filepath.Join(dir, recordFileName), 0o700); err != nil {
		t.Fatalf("MkdirAll = %v, want nil", err)
	}

	// Renaming a file onto a directory fails on every platform, so this
	// forces a real rename failure without hooks. The error must be reported
	// and there must be no remove-then-rename destructive fallback.
	err := s.WriteRecord(testBackground, id, nil, testRecord(t, id))
	requireKind(t, err, domain.ErrorKindStoreIOFailed)

	info, serr := os.Lstat(filepath.Join(dir, recordFileName))
	if serr != nil || !info.IsDir() {
		t.Fatalf("destination run.json was destructively replaced: info=%v err=%v", info, serr)
	}
	requireNoTempFiles(t, dir)
}
