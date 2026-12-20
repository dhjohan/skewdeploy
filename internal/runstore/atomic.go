package runstore

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"runtime"
	"strings"
	"unicode/utf8"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// encodeJSONLine encodes v as exactly one JSON line with HTML escaping and
// a single trailing newline.
func encodeJSONLine(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(true)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// decodeJSONValue decodes exactly one JSON value from data into v. Empty,
// truncated, malformed, or trailing content is rejected, and unknown fields
// are disallowed, so a durable file can never be reinterpreted as a
// different, smaller document.
//
// A document whose top-level value is not a JSON object is rejected outright,
// because "null" and other scalar documents decode successfully into a
// zero-value struct. Such a file is corruption: it must never surface as a
// usable record that merely failed validation.
//
// Invalid UTF-8 is rejected as corruption. The store only ever writes valid
// UTF-8 (free text is sanitized by internal/redact, identities are
// charset-restricted), so invalid UTF-8 in a durable file is tampering or
// damage, not a shape the store produced. Without this check encoding/json
// would silently replace the invalid bytes with U+FFFD, absorbing the
// corruption and returning a value that differs from the bytes on disk.
func decodeJSONValue(data []byte, v any) error {
	if !utf8.Valid(data) {
		return errors.New("JSON document is not valid UTF-8")
	}
	if !topLevelIsObject(data) {
		return errors.New("JSON document is not an object")
	}
	if err := checkNoDuplicateKeys(data); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("empty JSON document")
		}
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing content after JSON document")
	}
	return nil
}

// checkNoDuplicateKeys walks the whole JSON token stream and rejects any
// object that contains the same key twice, at any nesting depth. Comparison
// is case-insensitive, matching how encoding/json resolves object keys to
// struct fields: "runId" and "RunID" address the same field, so a document
// carrying both is the same smuggling attempt as an exact duplicate.
// encoding/json silently keeps the last value of a duplicated key, which
// would let a crafted durable document smuggle a second value past
// validation; that is classified as corruption, never accepted.
func checkNoDuplicateKeys(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := walkJSONValue(dec); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing content after JSON document")
	}
	return nil
}

// walkJSONValue consumes exactly one JSON value from dec, rejecting duplicate
// object keys. Key text is never included in errors, only the fact of the
// duplication.
func walkJSONValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil // scalar value
	}
	switch delim {
	case '{':
		// Keys are compared case-insensitively because that is how
		// encoding/json maps them onto struct fields; two keys that differ
		// only by case address the same field and are a duplicate. The key
		// count per object is small (a bounded struct's fields), so the
		// linear scan is cheap.
		var seen []string
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return err
			}
			key, ok := keyTok.(string)
			if !ok {
				return errors.New("malformed JSON object key")
			}
			dup := false
			for _, prior := range seen {
				if strings.EqualFold(prior, key) {
					dup = true
					break
				}
			}
			if dup {
				return errors.New("duplicate JSON object key")
			}
			seen = append(seen, key)
			if err := walkJSONValue(dec); err != nil {
				return err
			}
		}
		if _, err := dec.Token(); err != nil {
			return err
		}
		return nil
	case '[':
		for dec.More() {
			if err := walkJSONValue(dec); err != nil {
				return err
			}
		}
		if _, err := dec.Token(); err != nil {
			return err
		}
		return nil
	default:
		return errors.New("unexpected JSON delimiter")
	}
}

// topLevelIsObject reports whether data is a JSON document whose top-level
// value is an object. Leading whitespace is permitted.
func topLevelIsObject(data []byte) bool {
	trimmed := bytes.TrimLeft(data, " \t\r\n")
	return len(trimmed) > 0 && trimmed[0] == '{'
}

// writeFileAtomic writes payload to dir/name inside the store root by
// creating an O_EXCL temp file in the same directory, writing the full
// payload, syncing, closing, and renaming the temp file over the
// destination. The rename atomically replaces an existing destination file
// on both POSIX (rename(2)) and Windows (MoveFileEx with
// MOVEFILE_REPLACE_EXISTING); there is deliberately no remove-then-rename
// or other destructive fallback — if the rename cannot replace the
// destination safely, the error is reported. On any failure only the temp
// file created by this attempt is removed.
func (s *Store) writeFileAtomic(dir, name string, payload []byte, op string) error {
	tmp, err := tempFileName()
	if err != nil {
		return newError(domain.ErrorKindStoreIOFailed, op, "failed to generate temp file name", err)
	}
	tmpPath := path.Join(dir, tmp)
	dstPath := path.Join(dir, name)
	f, err := s.root.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return newError(domain.ErrorKindStoreIOFailed, op, "failed to create temp file", err)
	}
	removeTemp := true
	defer func() {
		if removeTemp {
			_ = s.root.Remove(tmpPath)
		}
	}()
	n, werr := f.Write(payload)
	if werr == nil && n != len(payload) {
		werr = io.ErrShortWrite
	}
	if werr != nil {
		_ = f.Close()
		return newError(domain.ErrorKindStoreIOFailed, op, "failed to write temp file", werr)
	}
	if serr := f.Sync(); serr != nil {
		_ = f.Close()
		return newError(domain.ErrorKindStoreIOFailed, op, "failed to sync temp file", serr)
	}
	if cerr := f.Close(); cerr != nil {
		return newError(domain.ErrorKindStoreIOFailed, op, "failed to close temp file", cerr)
	}
	if s.beforeRename != nil {
		if herr := s.beforeRename(); herr != nil {
			return newError(domain.ErrorKindStoreIOFailed, op, "injected pre-rename failure", herr)
		}
	}
	if rerr := s.root.Rename(tmpPath, dstPath); rerr != nil {
		return newError(domain.ErrorKindStoreIOFailed, op, "failed to replace durable file", rerr)
	}
	// The rename already replaced the destination atomically, so the durable
	// file is now complete old-or-new content; the temp name no longer exists.
	removeTemp = false
	if s.afterRename != nil {
		if herr := s.afterRename(); herr != nil {
			return newError(domain.ErrorKindStoreIOFailed, op, "injected post-rename failure", herr)
		}
	}
	if derr := syncDir(s.root, dir); derr != nil {
		return newError(domain.ErrorKindStoreIOFailed, op, "failed to sync directory", derr)
	}
	return nil
}

// syncDir flushes a directory entry so a completed rename is durable. On
// POSIX this is a real fsync of the directory. On Windows a directory handle
// cannot be fsynced (Sync fails with "Access is denied"), so the sync is
// deliberately best-effort there and its error is ignored.
//
// This is a real platform limitation, not a formality: Go's rename on Windows
// goes through NtSetInformationFile with replace-if-exists and POSIX
// semantics but does not request write-through, so after a power loss a
// recent rename — or a new ledger file's directory entry — can be lost.
// Windows durability therefore rests on the OS flushing directory metadata on
// its own schedule, which is weaker than the POSIX fsync guarantee. Callers
// that need the strongest guarantee run on POSIX; this no-op is honest about
// that rather than claiming a write-through property the rename does not have.
func syncDir(root *os.Root, dir string) error {
	f, err := root.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if runtime.GOOS == "windows" {
		// Best-effort on Windows: a directory handle cannot be fsynced, and
		// claiming otherwise would be false.
		_ = f.Sync()
		return nil
	}
	return f.Sync()
}
