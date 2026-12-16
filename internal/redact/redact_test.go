package redact

import (
	"strings"
	"testing"
	"time"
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
