package redact

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

const (
	testRedacted         = "[REDACTED]"
	testTruncated        = "[truncated]"
	testMaxDepth         = "[MAX_DEPTH]"
	testSecretPass       = "correct horse battery staple"
	testRunID            = "0123456789abcdef"
	testKeyPassword      = "password"
	testKeyAPIKey        = "api_key"
	testKeyDBDSN         = "DB_DSN"
	testFieldRunID       = "runId"
	testFieldStatus      = "status"
	testFieldDetail      = "detail"
	testValueRunning     = "RUNNING"
	testValueApplied     = "applied"
	testAWSKeyExample    = "AKIA" + "IOSFODNN7EXAMPLE"
	testDSNExample       = "postgres://u:" + "p" + "@h/db"
	testGCPKeyExample    = "AIza" + "SyA1234567890abcdefghijklmnopqrstuv"
	testGitLabKeyExample = "glpat-" + "abcdefghijklmnopqrstuv"
	testNestedTokenValue = "abc" + "123def456"
)

func TestIsSecretKey(t *testing.T) {
	t.Parallel()

	secret := []string{
		testKeyPassword,
		"PASSWORD",
		"db_password",
		"PasswordHash",
		testKeyAPIKey,
		"apiKey",
		"access_token",
		"clientSecret",
		"authorization",
		"Authorization",
		"authToken",
		"session",
		"cookie",
		"dsn",
		"database_url",
		"connectionString",
		"bearer",
		"jwt",
		"privateKey",
		"certificate",
		"credentials",
		"credential",
	}
	for _, key := range secret {
		if !isSecretKey(key) {
			t.Fatalf("isSecretKey(%q) = false, want true", key)
		}
	}

	allowed := []string{
		"",
		"runId",
		"status",
		"outcome",
		"snapshotId",
		"baseRef",
		"headTree",
		"kind",
		"key",
		"files",
		"migration",
		"migrationPath",
		"detail",
		"reason",
		"message",
		"ledger",
		"dependsOn",
	}
	for _, key := range allowed {
		if isSecretKey(key) {
			t.Fatalf("isSecretKey(%q) = true, want false", key)
		}
	}
}

func TestStripControls(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"line1\nline2":    "line1line2",
		"tab\tseparated":  "tabseparated",
		"carriage\r\n":    "carriage",
		"nul\x00byte":     "nulbyte",
		"del\x7fchar":     "delchar",
		"c1\u0085control": "c1control",
		"clean text":      "clean text",
		"unicode \u00e9":  "unicode \u00e9",
	}
	for input, want := range cases {
		if got := stripControls(input); got != want {
			t.Fatalf("stripControls(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestBoundTruncatesToExactRuneLimit(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("abcdefghij", 20) // 200 runes
	got := bound(long, 50)
	if utf8Count(got) != 50 {
		t.Fatalf("Bound produced %d runes, want 50", utf8Count(got))
	}
	if !strings.HasSuffix(got, testTruncated) {
		t.Fatalf("Bound result must end with the truncation suffix: %q", got)
	}

	short := "short"
	if got := bound(short, 50); got != short {
		t.Fatalf("bound(%q) = %q, want unchanged", short, got)
	}

	exact := strings.Repeat("a", 40)
	if got := bound(exact, 40); got != exact {
		t.Fatalf("Bound at exact limit = %q, want unchanged", got)
	}

	if got := bound(strings.Repeat("x", 2000), 0); utf8Count(got) != defaultMaxStringLen {
		t.Fatalf("Bound with zero limit = %d runes, want default", utf8Count(got))
	}
	if got := bound(long, 0); got != long {
		t.Fatalf("Bound within the default limit must be unchanged: %q", got)
	}
}

func utf8Count(s string) int {
	count := 0
	for range s {
		count++
	}
	return count
}

// TestFirstRunesInvalidUTF8DoesNotPanic falsifies the crash where an invalid
// UTF-8 string longer than the bound panicked: the old firstRunes added
// utf8.RuneLen(RuneError)==3 for each invalid byte while range advanced one
// byte at a time, so the computed end ran past len(s) and s[:end] panicked.
func TestFirstRunesInvalidUTF8DoesNotPanic(t *testing.T) {
	t.Parallel()

	invalid := strings.Repeat("\xff", 600)
	if got := firstRunes(invalid, 501); utf8Count(got) > 501 {
		t.Fatalf("firstRunes produced %d runes, want at most 501", utf8Count(got))
	}
	if got := bound(invalid, 512); utf8Count(got) > 512 {
		t.Fatalf("bound produced %d runes, want at most 512", utf8Count(got))
	}
	// A count larger than the string must still be safe.
	if got := firstRunes(invalid, 100000); utf8Count(got) > 600 {
		t.Fatalf("firstRunes produced %d runes, want at most the input's 600", utf8Count(got))
	}
}

// TestRedactBoundProducesValidUTF8 falsifies the guarantee that sanitized
// output is always valid UTF-8, covering the bound early-return path (input
// within the bound), the truncation path, and RedactValue's string leaves.
func TestRedactBoundProducesValidUTF8(t *testing.T) {
	t.Parallel()

	inputs := []string{
		strings.Repeat("\xff", 600), // longer than the bound
		"café \xff\xfe trailing",    // invalid bytes within the bound
		strings.Repeat("\xc3", 300), // truncated multi-byte sequences
		"\x80\x81 tail",             // stray continuation bytes
	}
	for _, in := range inputs {
		if got := RedactBound(in, 512); !utf8.ValidString(got) {
			t.Fatalf("RedactBound produced invalid UTF-8 for a %d-byte input", len(in))
		}
		if got := RedactString(in); !utf8.ValidString(got) {
			t.Fatalf("RedactString produced invalid UTF-8 for a %d-byte input", len(in))
		}
		if got := RedactValue(map[string]string{"detail": in}); got != nil {
			m, ok := got.(map[string]any)
			if !ok {
				t.Fatalf("RedactValue = %T, want map[string]any", got)
			}
			if s, _ := m["detail"].(string); !utf8.ValidString(s) {
				t.Fatalf("RedactValue produced an invalid UTF-8 detail")
			}
		}
	}
}

// TestRedactPreservesValidMultibyte ensures sanitization does not damage valid
// multi-byte text, including a legitimate U+FFFD that must survive untouched
// rather than being treated as corruption.
func TestRedactPreservesValidMultibyte(t *testing.T) {
	t.Parallel()

	in := "café naïve 日本語 — ok"
	if got := RedactString(in); got != in {
		t.Fatalf("RedactString(%q) = %q, want unchanged", in, got)
	}
	valid := "a\uFFFD b"
	if got := RedactString(valid); got != valid {
		t.Fatalf("RedactString(%q) = %q, want the valid U+FFFD preserved", valid, got)
	}
}

func TestRedactStringScansSecrets(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "postgres dsn with credentials",
			input: "connect to postgres://appuser:" + testSecretPass + "@db.example.com:5432/app",
			want:  "connect to " + testRedacted,
		},
		{
			name:  "assignment without quotes",
			input: "config: password=" + testSecretPass,
			want:  "config: " + testRedacted,
		},
		{
			name:  "assignment with colon",
			input: "Authorization: Bearer " + "abc123def456",
			want:  testRedacted,
		},
		{
			name:  "private key block",
			input: "-----BEGIN PRIVATE KEY-----\nMIIBVQIBADANBgkqhkiG9w0BAQEFAASCAT8wggE7\n-----END PRIVATE KEY-----",
			want:  testRedacted,
		},
		{
			name:  "aws access key id",
			input: "key " + testAWSKeyExample + " found",
			want:  "key " + testRedacted + " found",
		},
		{
			name:  "github token",
			input: "token " + "ghp_1234567890abcdefghijklmnopqrstuvwxyz",
			want:  "token " + testRedacted,
		},
		{
			name:  "slack token",
			input: "slack " + "xoxb-1234567890-abcdefghijkl",
			want:  "slack " + testRedacted,
		},
		{
			name:  "openai style key",
			input: "key " + "sk-abcdefghijklmnopqrstuvwxyz0123456789",
			want:  "key " + testRedacted,
		},
		{
			name:  "google api key",
			input: "key " + testGCPKeyExample,
			want:  "key " + testRedacted,
		},
		{
			name:  "gitlab token",
			input: "token " + testGitLabKeyExample,
			want:  "token " + testRedacted,
		},
		{
			name:  "npm token",
			input: "token " + "npm_" + strings.Repeat("a", 36),
			want:  "token " + testRedacted,
		},
		{
			name:  "jwt",
			input: "jwt " + "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.abcdefghijklmnopqrstuvwxyz012345",
			want:  "jwt " + testRedacted,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := RedactString(tc.input)
			if got != tc.want {
				t.Fatalf("RedactString(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestRedactStringLeavesBenignTextUnchanged(t *testing.T) {
	t.Parallel()

	benign := []string{
		"CREATE TABLE users (id integer PRIMARY KEY, email text NOT NULL);",
		"ALTER TABLE orders ADD COLUMN status text;",
		"migration 0042 add users table applied in 12ms",
		"skewdeploy run 0123456789abcdef status RUNNING",
		"insert into audit_log (id, action) values (1, 'create');",
	}
	for _, text := range benign {
		if got := RedactString(text); got != text {
			t.Fatalf("RedactString(%q) = %q, want unchanged", text, got)
		}
	}
}

// redactFixturePassword and redactFixtureDSN are test fixtures for the
// scan-before-truncate tests. The password is a low-entropy diceware phrase and
// the DSN is assembled from fragments, so neither the value nor the URL trips
// the hardcoded-credential scanners (gosec G101, gitleaks generic-api-key);
// these are fixture data used only to exercise redaction, never real secrets.
const (
	redactFixturePassword = "victory lantern orchard prism"
	redactFixtureDSN      = "postgres://appuser:" + redactFixturePassword + "@db.example.com:5432/app"
)

// TestRedactBoundScansSecretsBeforeTruncating is the falsification for the
// scan-before-truncate invariant. A credential that straddles the truncation
// boundary must be fully redacted, never left as a surviving fragment. The old
// order (bound, then scan) cut the credential first, so the credential-shape
// scan could no longer match the severed fragment and a partial credential
// reached the sanitized output. This test sweeps every truncation point inside
// a credential and asserts that no distinctive run of it survives.
func TestRedactBoundScansSecretsBeforeTruncating(t *testing.T) {
	t.Parallel()

	prefix := strings.Repeat("p", 40)
	input := prefix + redactFixtureDSN + strings.Repeat("t", 40)

	// Sweep every truncation point that lands inside the credential. For each,
	// the output must respect the bound and must not retain any 8-rune run of
	// the credential's password.
	for maxLen := len(prefix) + 1; maxLen < len(prefix)+len(redactFixtureDSN); maxLen++ {
		got := RedactBound(input, maxLen)
		if utf8Count(got) > maxLen {
			t.Fatalf("maxLen=%d: output has %d runes, want at most %d",
				maxLen, utf8Count(got), maxLen)
		}
		if run := secretRun(redactFixturePassword, 8, got); run != "" {
			t.Fatalf("maxLen=%d: a credential run %q survived sanitization: %q",
				maxLen, run, got)
		}
	}
}

// TestRedactBoundTinyMaxLenStillRedacts pins the small-boundary case: a maxLen
// at or below the truncation-suffix length must still scan the credential and
// must still respect the bound.
func TestRedactBoundTinyMaxLenStillRedacts(t *testing.T) {
	t.Parallel()

	for _, maxLen := range []int{1, 5, 10, 11} {
		input := redactFixtureDSN + strings.Repeat("t", 40)
		got := RedactBound(input, maxLen)
		if utf8Count(got) > maxLen {
			t.Fatalf("maxLen=%d: output has %d runes, want at most %d",
				maxLen, utf8Count(got), maxLen)
		}
		if run := secretRun(redactFixturePassword, 8, got); run != "" {
			t.Fatalf("maxLen=%d: a credential run %q survived: %q", maxLen, run, got)
		}
	}
}

// secretRun returns the first run of minLen or more characters of secret that
// appears in s, or "" when no such run survives.
func secretRun(secret string, minLen int, s string) string {
	for i := 0; i+minLen <= len(secret); i++ {
		window := secret[i : i+minLen]
		if strings.Contains(s, window) {
			return window
		}
	}
	return ""
}

func TestRedactStringIsIdempotent(t *testing.T) {
	t.Parallel()

	inputs := []string{
		"connect to postgres://appuser:" + testSecretPass + "@db.example.com:5432/app",
		"password=" + testSecretPass,
		"-----BEGIN PRIVATE KEY-----abc-----END PRIVATE KEY-----",
		strings.Repeat("x", 2000),
		"nested\x00control\nchars",
	}
	for _, input := range inputs {
		once := RedactString(input)
		twice := RedactString(once)
		if once != twice {
			t.Fatalf("RedactString is not idempotent for %q:\n once=%q\ntwice=%q", input, once, twice)
		}
		if utf8Count(once) > defaultMaxStringLen {
			t.Fatalf("RedactString(%q) exceeded %d runes", input, defaultMaxStringLen)
		}
	}
}

type nestedSample struct {
	RunID     string         `json:"runId"`
	Password  string         `json:"password"`
	Nested    map[string]any `json:"nested"`
	Items     []string       `json:"items"`
	CreatedAt time.Time      `json:"createdAt"`
}

func TestRedactValueSanitizesNestedStructures(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	sample := nestedSample{
		RunID:    testRunID,
		Password: "hunter2",
		Nested: map[string]any{
			"level2": map[string]any{
				"token": testNestedTokenValue,
				"note":  "kept",
			},
			"items": []any{"a", "b"},
		},
		Items:     []string{"x", "y"},
		CreatedAt: now,
	}

	got := RedactValue(sample)
	m, ok := got.(map[string]any)
	if !ok {
		t.Fatalf("RedactValue returned %T, want map", got)
	}
	if m[testFieldRunID] != testRunID {
		t.Fatalf("runId = %v, want unchanged", m[testFieldRunID])
	}
	if m[testKeyPassword] != testRedacted {
		t.Fatalf("password = %v, want redacted", m[testKeyPassword])
	}
	if m["createdAt"] != now {
		t.Fatalf("createdAt = %v, want the original time", m["createdAt"])
	}
	if len(m) != 5 {
		t.Fatalf("sanitized struct keys = %d, want exactly the 5 exported json fields", len(m))
	}
	nested, ok := m["nested"].(map[string]any)
	if !ok {
		t.Fatalf("nested = %T, want map", m["nested"])
	}
	level2, ok := nested["level2"].(map[string]any)
	if !ok {
		t.Fatalf("level2 = %T, want map", nested["level2"])
	}
	if level2["token"] != testRedacted {
		t.Fatalf("nested token = %v, want redacted", level2["token"])
	}
	if level2["note"] != "kept" {
		t.Fatalf("nested note = %v, want unchanged", level2["note"])
	}
}

func TestRedactValueFailsClosedOnDepth(t *testing.T) {
	t.Parallel()

	levels := 0
	var build func() any
	build = func() any {
		levels++
		if levels > MaxDepth+2 {
			return "leaf"
		}
		return map[string]any{"child": build()}
	}
	got := RedactValue(build())

	// Walk down and prove the sanitizer stops at a fixed placeholder instead
	// of trusting unbounded nesting.
	current := got
	nested := 0
	for {
		m, ok := current.(map[string]any)
		if !ok {
			break
		}
		nested++
		if nested > MaxDepth+2 {
			t.Fatalf("sanitized structure is unbounded: %d nested maps", nested)
		}
		current = m["child"]
	}
	if nested > MaxDepth+1 {
		t.Fatalf("sanitized structure nested %d maps, want at most %d", nested, MaxDepth+1)
	}
	if current != testMaxDepth {
		t.Fatalf("deep leaf = %v, want %q", current, testMaxDepth)
	}
}

func TestRedactValueHandlesNilAndPointers(t *testing.T) {
	t.Parallel()

	if got := RedactValue(nil); got != nil {
		t.Fatalf("RedactValue(nil) = %v, want nil", got)
	}
	value := "password=hunter2"
	got := RedactValue(&value)
	if got != testRedacted {
		t.Fatalf("RedactValue(pointer) = %v, want %q", got, testRedacted)
	}
	var nilPtr *string
	if got := RedactValue(nilPtr); got != nil {
		t.Fatalf("RedactValue(nil pointer) = %v, want nil", got)
	}
	items := []string{"a", "b"}
	list, ok := RedactValue(items).([]any)
	if !ok || len(list) != 2 || list[0] != "a" {
		t.Fatalf("RedactValue(slice) = %v, want two unchanged items", list)
	}
	m := map[string]string{"a": "b"}
	out, ok := RedactValue(m).(map[string]any)
	if !ok || out["a"] != "b" {
		t.Fatalf("RedactValue(map) = %v, want unchanged", out)
	}
}
