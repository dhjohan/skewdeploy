package runstore

import (
	"strings"
	"testing"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

func TestValidateRunIDTable(t *testing.T) {
	t.Parallel()

	valid := []string{
		"abcdefgh",
		"0123456789abcdef",
		"run-0001-abcd",
		"a-b-c-d-e-f-g-h",
		strings.Repeat("a", domain.RunIDMaxLen),
	}
	for _, id := range valid {
		got, err := validateRunID(opLock, id)
		if err != nil {
			t.Fatalf("validateRunID(%q) = %v, want nil", id, err)
		}
		if got != id {
			t.Fatalf("validateRunID(%q) = %q, want %q", id, got, id)
		}
	}

	invalid := map[string]string{
		"empty":           "",
		"too short":       "short",
		"too long":        strings.Repeat("a", domain.RunIDMaxLen+1),
		"uppercase":       "Abcdefgh",
		"leading hyphen":  "-abcdefg",
		"trailing hyphen": "abcdefg-",
		"dot dot":         "..",
		"path escape":     "../escape1",
		"forward slash":   "abc/defg",
		"backslash":       `abc\defg`,
		"space":           "abc defg",
		"underscore":      "abc_defg",
		"dot":             "abc.defg",
		"non-ascii":       "abcéfgh1",
		"NUL":             "abc\x00defgh",
		"tab":             "abc\tdefgh",
		"newline":         "abc\ndefgh",
		"windows drive":   `c:\state12`,
		"absolute posix":  "/var/state1",
		"only hyphen":     "--------",
	}
	for name, id := range invalid {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := validateRunID(opLock, id)
			requireKind(t, err, domain.ErrorKindInvalidRunID)
		})
	}
}

func TestValidateRunIDRejectsEveryUnsafeVariantOfValidID(t *testing.T) {
	t.Parallel()

	// Every mutation below must be rejected even though the base id is valid.
	base := testRunID
	unsafe := []string{
		base + "/x",
		base + `\x`,
		"." + base,
		base + ".",
		strings.ToUpper(base),
		"-" + base,
		base + "-",
		base + strings.Repeat("x", domain.RunIDMaxLen),
	}
	for _, id := range unsafe {
		if _, err := validateRunID(opWriteRecord, id); err == nil {
			t.Fatalf("validateRunID(%q) = nil error, want INVALID_RUN_ID", id)
		}
	}
}
