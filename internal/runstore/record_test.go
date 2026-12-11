package runstore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

func TestReadRecordNotFound(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	rec, err := s.ReadRecord(testBackground, testRunID)
	requireKind(t, err, domain.ErrorKindRecordNotFound)
	if rec != (domain.RunRecord{}) {
		t.Fatalf("ReadRecord returned %+v with error, want zero record", rec)
	}
}

func TestReadRecordInvalidRunID(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	_, err := s.ReadRecord(testBackground, "../escape")
	requireKind(t, err, domain.ErrorKindInvalidRunID)

	err = s.WriteRecord(testBackground, "../escape", nil, testRecord(t, testRunID))
	requireKind(t, err, domain.ErrorKindInvalidRunID)

	err = s.AppendEvent(testBackground, "../escape", nil, testEvent(1))
	requireKind(t, err, domain.ErrorKindInvalidRunID)

	_, err = s.ReadEvents(testBackground, "../escape")
	requireKind(t, err, domain.ErrorKindInvalidRunID)
}

func TestWriteRecordRejectsMismatchedRunID(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	other := testRecord(t, "run-0002-efgh")
	err := s.WriteRecord(testBackground, testRunID, nil, other)
	requireKind(t, err, domain.ErrorKindInvalidRunID)
}

func TestWriteRecordRejectsInvalidRecord(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	rec := testRecord(t, testRunID)
	rec.SchemaVersion = "skewdeploy.run.v999"
	err := s.WriteRecord(testBackground, testRunID, nil, rec)
	requireKind(t, err, domain.ErrorKindInvalidRecord)
}

func TestWriteRecordRejectsOversizedPayload(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{MaxRecordBytes: 32})
	err := s.WriteRecord(testBackground, testRunID, nil, testRecord(t, testRunID))
	requireKind(t, err, domain.ErrorKindCaptureLimit)
}

func TestReadRecordCorruptFixtures(t *testing.T) {
	t.Parallel()

	validLine, err := encodeJSONLine(testRecord(t, testRunID))
	if err != nil {
		t.Fatalf("encodeJSONLine = %v, want nil", err)
	}
	otherLine, err := encodeJSONLine(testRecord(t, "run-0002-efgh"))
	if err != nil {
		t.Fatalf("encodeJSONLine = %v, want nil", err)
	}

	cases := map[string]string{
		"empty file":          "",
		"truncated json":      `{"schemaVersion":"skewdeploy.run.v1","runId":"run-0001-ab`,
		"garbage":             "not json at all\n",
		"two json values":     string(validLine) + string(otherLine),
		"unknown field":       strings.Replace(string(validLine), "{", `{"bogus":1,`, 1),
		"null document":       "null\n",
		"array document":      "[]\n",
		"record of other run": string(otherLine),
		"trailing garbage":    string(validLine) + "garbage\n",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, root := newTestStore(t, Options{})
			id := testRunID
			dir := runDirOnDisk(root, id)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatalf("MkdirAll = %v, want nil", err)
			}
			if err := os.WriteFile(filepath.Join(dir, recordFileName), []byte(content), 0o600); err != nil {
				t.Fatalf("WriteFile = %v, want nil", err)
			}

			rec, err := s.ReadRecord(testBackground, id)
			// Falsification case: an empty or corrupt read must never be
			// interpretable as success — the error must be non-nil and the
			// record must be the zero value.
			if err == nil {
				t.Fatalf("ReadRecord with %s content succeeded (rec=%+v), want classified error", name, rec)
			}
			if rec != (domain.RunRecord{}) {
				t.Fatalf("ReadRecord returned non-zero record %+v alongside error %v", rec, err)
			}
			var storeErr *Error
			if !errors.As(err, &storeErr) {
				t.Fatalf("err type = %T, want *Error (err=%v)", err, err)
			}
			if storeErr.Kind != domain.ErrorKindInvalidRecord {
				t.Fatalf("kind = %q, want INVALID_RECORD (err=%v)", storeErr.Kind, err)
			}
		})
	}
}

func TestReadRecordOversizedFile(t *testing.T) {
	t.Parallel()

	s, root := newTestStore(t, Options{MaxRecordBytes: 64})
	id := testRunID
	dir := runDirOnDisk(root, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("MkdirAll = %v, want nil", err)
	}
	payload, err := encodeJSONLine(testRecord(t, id))
	if err != nil {
		t.Fatalf("encodeJSONLine = %v, want nil", err)
	}
	if err := os.WriteFile(filepath.Join(dir, recordFileName), payload, 0o600); err != nil {
		t.Fatalf("WriteFile = %v, want nil", err)
	}
	_, err = s.ReadRecord(testBackground, id)
	requireKind(t, err, domain.ErrorKindCaptureLimit)
}

func TestRecordRoundTrip(t *testing.T) {
	t.Parallel()

	s, _ := newTestStore(t, Options{})
	id := testRunID
	if err := s.WriteRecord(testBackground, id, nil, testRecord(t, id)); err != nil {
		t.Fatalf("seed WriteRecord = %v, want nil", err)
	}
	lease := acquireTestLease(t, s, id)
	rec := runningRecord(testRecord(t, id))
	if err := s.WriteRecord(testBackground, id, lease, rec); err != nil {
		t.Fatalf("WriteRecord = %v, want nil", err)
	}
	got, err := s.ReadRecord(testBackground, id)
	if err != nil {
		t.Fatalf("ReadRecord = %v, want nil", err)
	}
	if got.RunID != rec.RunID || got.Status != rec.Status || got.Lease == nil {
		t.Fatalf("ReadRecord = %+v, want RUNNING record with lease", got)
	}
	if !got.UpdatedAt.Equal(rec.UpdatedAt) || !got.Lease.ExpiresAt.Equal(rec.Lease.ExpiresAt) {
		t.Fatalf("timestamps changed across round trip: got %+v want %+v", got, rec)
	}
}
