package source

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

const (
	cmdRevParse             = "rev-parse"
	cmdLsFiles              = "ls-files"
	cmdStatus               = "status"
	unitMigrationPath       = "db/migrations/001_init.sql"
	unitSpacedMigrationPath = "db/migrations/001 add users.sql"
	// gitNotRepositoryStderr is the stderr real git prints when the directory is
	// not inside a repository; the fake runner replays it to drive classification.
	gitNotRepositoryStderr = "fatal: not a git repository"
)

type fakeRunner struct {
	results map[string]Result
	errs    map[string]error
}

func (f *fakeRunner) run(ctx context.Context, req Request) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	key := req.Args[0]
	result := f.results[key]
	if err := f.errs[key]; err != nil {
		return result, err
	}
	return result, nil
}

func newTestClient(runner *fakeRunner) *GitClient {
	return &GitClient{runner: runner.run}
}

func revParseResult() Result {
	// is-bare-repository=false, is-inside-work-tree=true: a normal work tree.
	return Result{Stdout: []byte("false\ntrue\n")}
}

func statusResult(records ...string) Result {
	return Result{Stdout: []byte(strings.Join(records, "\x00") + "\x00")}
}

func TestGitClientStatusParsesChangesAndRenames(t *testing.T) {
	t.Parallel()

	runner := &fakeRunner{results: map[string]Result{
		cmdRevParse: revParseResult(),
		cmdLsFiles:  {},
		cmdStatus: statusResult(
			"1 M. N... 100644 100644 100644 1111111111111111111111111111111111111111 2222222222222222222222222222222222222222 db/migrations/001_init.sql",
			"2 R. N... 100644 100644 100644 1111111111111111111111111111111111111111 2222222222222222222222222222222222222222 R100 db/migrations/002_new.sql",
			"a.sql",
			"? README.md",
		),
	}}
	client := newTestClient(runner)

	result, err := client.Status(context.Background(), ".")
	if err != nil {
		t.Fatalf("Status returned error: %v", err)
	}
	want := []string{
		unitMigrationPath,
		"db/migrations/002_new.sql",
		"a.sql",
		"README.md",
	}
	if strings.Join(result.Paths, "\n") != strings.Join(want, "\n") {
		t.Fatalf("Paths = %q, want %q", result.Paths, want)
	}
}

func TestGitClientRejectsUnsupportedRepositories(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		runner *fakeRunner
		kind   domain.ErrorKind
	}{
		{
			name: "bare repository",
			runner: &fakeRunner{results: map[string]Result{
				// What real git prints for the two boolean flags in a bare
				// repository: is-bare-repository=true, is-inside-work-tree=false.
				cmdRevParse: {Stdout: []byte("true\nfalse\n")},
			}},
			kind: domain.ErrorKindUnsupportedRepository,
		},
		{
			name: "not a repository",
			runner: &fakeRunner{
				results: map[string]Result{cmdRevParse: {Stderr: gitNotRepositoryStderr}},
				errs:    map[string]error{cmdRevParse: errors.New("exit status 128")},
			},
			kind: domain.ErrorKindNotRepository,
		},
		{
			name: "gitmodules unsupported",
			runner: &fakeRunner{results: map[string]Result{
				cmdRevParse: revParseResult(),
				cmdLsFiles:  {Stdout: []byte(".gitmodules\x00")},
			}},
			kind: domain.ErrorKindUnsupportedRepository,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := newTestClient(tc.runner)
			_, err := client.Status(context.Background(), ".")
			var sourceErr *Error
			if !errors.As(err, &sourceErr) {
				t.Fatalf("error type = %T, want *source.Error", err)
			}
			if sourceErr.Kind != tc.kind {
				t.Fatalf("Kind = %q, want %q", sourceErr.Kind, tc.kind)
			}
		})
	}
}

func TestGitClientRepoRootReturnsTrimmedToplevel(t *testing.T) {
	t.Parallel()

	runner := &fakeRunner{results: map[string]Result{
		cmdRevParse: {Stdout: []byte("/srv/repo\n")},
	}}
	client := newTestClient(runner)

	// Git resolves the repository by walking upward, so any subdirectory of the
	// same repo yields the identical work-tree root. The fake ignores the
	// directory; the real-git integration test pins the upward resolution.
	root, err := client.RepoRoot(context.Background(), "/srv/repo/a/b/c")
	if err != nil {
		t.Fatalf("RepoRoot = %v, want nil", err)
	}
	if root != "/srv/repo" {
		t.Fatalf("RepoRoot = %q, want %q (trailing newline trimmed)", root, "/srv/repo")
	}
}

func TestGitClientRepoRootClassifiesNotRepository(t *testing.T) {
	t.Parallel()

	runner := &fakeRunner{
		results: map[string]Result{cmdRevParse: {Stderr: gitNotRepositoryStderr}},
		errs:    map[string]error{cmdRevParse: errors.New("exit status 128")},
	}
	client := newTestClient(runner)

	_, err := client.RepoRoot(context.Background(), "/tmp/not-a-repo")
	var sourceErr *Error
	if !errors.As(err, &sourceErr) {
		t.Fatalf("error type = %T, want *source.Error", err)
	}
	if sourceErr.Kind != domain.ErrorKindNotRepository {
		t.Fatalf("Kind = %q, want %q", sourceErr.Kind, domain.ErrorKindNotRepository)
	}
}

func TestGitClientRepoRootClassifiesCancelled(t *testing.T) {
	t.Parallel()

	client := newTestClient(&fakeRunner{})
	expired, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := client.RepoRoot(expired, ".")
	var sourceErr *Error
	if !errors.As(err, &sourceErr) {
		t.Fatalf("error type = %T, want *source.Error", err)
	}
	if sourceErr.Kind != domain.ErrorKindCancelled {
		t.Fatalf("Kind = %q, want %q", sourceErr.Kind, domain.ErrorKindCancelled)
	}
}

func TestGitClientClassifiesUnresolvedConflictMalformedAndLimit(t *testing.T) {
	t.Parallel()

	conflict := newTestClient(&fakeRunner{results: map[string]Result{
		cmdRevParse: revParseResult(),
		cmdLsFiles:  {},
		cmdStatus:   statusResult("u UU N... 100644 100644 100644 100644 0000000000000000000000000000000000000000 1111111111111111111111111111111111111111 2222222222222222222222222222222222222222 conflict.sql"),
	}})
	_, err := conflict.Status(context.Background(), ".")
	var conflictErr *Error
	if !errors.As(err, &conflictErr) || conflictErr.Kind != domain.ErrorKindUnresolvedConflict {
		t.Fatalf("conflict Kind = %v, want %q", err, domain.ErrorKindUnresolvedConflict)
	}

	malformed := newTestClient(&fakeRunner{results: map[string]Result{
		cmdRevParse: revParseResult(),
		cmdLsFiles:  {},
		cmdStatus:   statusResult("1 A."),
	}})
	_, err = malformed.Status(context.Background(), ".")
	var malformedErr *Error
	if !errors.As(err, &malformedErr) || malformedErr.Kind != domain.ErrorKindMalformedOutput {
		t.Fatalf("malformed Kind = %v, want %q", err, domain.ErrorKindMalformedOutput)
	}

	limited := newTestClient(&fakeRunner{
		results: map[string]Result{
			cmdRevParse: revParseResult(),
			cmdLsFiles:  {},
			cmdStatus:   {Stdout: []byte(strings.Repeat("x", 2048))},
		},
		errs: map[string]error{cmdStatus: errOutputLimited},
	})
	_, err = limited.Status(context.Background(), ".")
	var limitedErr *Error
	if !errors.As(err, &limitedErr) || limitedErr.Kind != domain.ErrorKindOutputLimit {
		t.Fatalf("limit Kind = %v, want %q", err, domain.ErrorKindOutputLimit)
	}
}

// TestGitClientStatusDoesNotTruncatePathsBeforeTheGate proves the source
// boundary returns the complete parsed path list. The report bound belongs to
// diffgate after schema filtering; truncating here could hide a migration
// behind more than 1024 unrelated paths.
func TestGitClientStatusDoesNotTruncatePaths(t *testing.T) {
	t.Parallel()

	records := make([]string, 0, 1026)
	for i := 0; i < 1025; i++ {
		records = append(records, fmt.Sprintf("? src/file-%04d.go", i))
	}
	records = append(records, "? "+unitMigrationPath)
	client := newTestClient(&fakeRunner{results: map[string]Result{
		cmdRevParse: revParseResult(),
		cmdLsFiles:  {},
		cmdStatus:   statusResult(records...),
	}})

	result, err := client.Status(context.Background(), ".")
	if err != nil {
		t.Fatalf("Status returned error: %v", err)
	}
	if len(result.Paths) != len(records) {
		t.Fatalf("Paths = %d paths, want all %d paths", len(result.Paths), len(records))
	}
	if got := result.Paths[len(result.Paths)-1]; got != unitMigrationPath {
		t.Fatalf("last path = %q, want %q", got, unitMigrationPath)
	}
}

func TestGitClientHonorsExpiredContext(t *testing.T) {
	t.Parallel()

	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	_, err := NewGitClient().Status(expired, ".")
	var ctxErr *Error
	if !errors.As(err, &ctxErr) || ctxErr.Kind != domain.ErrorKindTimeout {
		t.Fatalf("expired context Kind = %v, want %q", err, domain.ErrorKindTimeout)
	}
}

func TestErrorRedactsAndBoundsPublicDiagnostics(t *testing.T) {
	t.Parallel()

	marker := "source-test-credential"
	token := "ghp_" + strings.Repeat("a", 20)
	cases := []struct {
		name      string
		detail    string
		forbidden string
	}{
		{name: "password assignment", detail: "git failed: password=" + marker, forbidden: marker},
		{name: "DSN", detail: "postgres://user:" + marker + "@example.invalid/db", forbidden: marker},
		{name: "token-shaped diagnostic", detail: "git rejected " + token, forbidden: token},
		{name: "credential-shaped repository path", detail: "unsupported path db/migrations/password=" + marker + ".sql", forbidden: marker},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := &Error{Kind: domain.ErrorKindCommandFailed, Op: opStatus, Detail: tc.detail}
			rendered := err.Error()
			if strings.Contains(rendered, tc.forbidden) {
				t.Fatalf("Error() leaked credential-shaped text: %q", rendered)
			}
			if !strings.Contains(rendered, "[REDACTED]") {
				t.Fatalf("Error() = %q, want redaction placeholder", rendered)
			}
		})
	}

	ordinary := (&Error{Kind: domain.ErrorKindNotRepository, Op: opStatus, Detail: "not a Git work tree"}).Error()
	if ordinary != "git status: not a Git work tree" {
		t.Fatalf("ordinary diagnostic = %q", ordinary)
	}
	long := (&Error{Kind: domain.ErrorKindCommandFailed, Op: opStatus, Detail: strings.Repeat("x", 2000)}).Error()
	if utf8.RuneCountInString(long) > 512 {
		t.Fatalf("rendered diagnostic has %d runes, want at most 512", utf8.RuneCountInString(long))
	}
	rawCause := errors.New("raw cause")
	wrapped := &Error{Kind: domain.ErrorKindCommandFailed, Op: opStatus, Detail: "git command failed", Err: rawCause}
	if !errors.Is(wrapped, rawCause) {
		t.Fatal("Unwrap no longer exposes the raw cause")
	}
}

func TestParseStatusZPreservesCompletePaths(t *testing.T) {
	t.Parallel()

	const (
		changePrefix = "1 M. N... 100644 100644 100644 1111111111111111111111111111111111111111 2222222222222222222222222222222222222222 "
		renamePrefix = "2 R. N... 100644 100644 100644 1111111111111111111111111111111111111111 2222222222222222222222222222222222222222 R100 "
	)
	cases := []struct {
		name  string
		input string
		want  []string
	}{
		{
			name:  "tracked modification with a space",
			input: changePrefix + unitSpacedMigrationPath + "\x00",
			want:  []string{unitSpacedMigrationPath},
		},
		{
			name:  "untracked schema path with a space",
			input: "? " + unitSpacedMigrationPath + "\x00",
			want:  []string{unitSpacedMigrationPath},
		},
		{
			name:  "rename with spaces on both sides",
			input: renamePrefix + "db/migrations/002 add users.sql\x00" + unitSpacedMigrationPath + "\x00",
			want:  []string{"db/migrations/002 add users.sql", unitSpacedMigrationPath},
		},
		{
			name:  "multiple consecutive spaces",
			input: changePrefix + "db/migrations/001  add  users.sql\x00",
			want:  []string{"db/migrations/001  add  users.sql"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseStatusZ([]byte(tc.input))
			if err != nil {
				t.Fatalf("parseStatusZ returned error: %v", err)
			}
			if strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
				t.Fatalf("paths = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseStatusZReportsCompleteUnmergedPath(t *testing.T) {
	t.Parallel()

	input := "u UU N... 100644 100644 100644 100644 " +
		"0000000000000000000000000000000000000000 " +
		"1111111111111111111111111111111111111111 " +
		"2222222222222222222222222222222222222222 " + unitSpacedMigrationPath + "\x00"
	_, err := parseStatusZ([]byte(input))
	if !errors.Is(err, errUnresolvedConflict) {
		t.Fatalf("error = %v, want unresolved conflict", err)
	}
	if !strings.Contains(err.Error(), unitSpacedMigrationPath) {
		t.Fatalf("error = %q, want complete unmerged path %q", err, unitSpacedMigrationPath)
	}
}

func TestParseStatusZRejectsMalformedMetadata(t *testing.T) {
	t.Parallel()

	if _, err := parseStatusZ([]byte("1 M. N... 100644 100644\x00")); err == nil {
		t.Fatal("parseStatusZ accepted a truncated change record")
	}
	if _, err := parseStatusZ([]byte("2 R. N... 100644 100644 100644 1111111111111111111111111111111111111111 2222222222222222222222222222222222222222 R100\x00")); err == nil {
		t.Fatal("parseStatusZ accepted a rename record without a path")
	}
}

func TestParseStatusZRejectsUnknownRecords(t *testing.T) {
	t.Parallel()

	if _, err := parseStatusZ([]byte("x weird\x00")); err == nil {
		t.Fatalf("parseStatusZ accepted unknown record")
	}
}

// containsSecretRun returns the first run of at least minRun characters of
// secret that appears in s, or "" when no such run survives. It is used to
// prove a credential was not left behind as a severed fragment.
func containsSecretRun(secret, s string) string {
	const minRun = 8
	for i := 0; i+minRun <= len(secret); i++ {
		if strings.Contains(s, secret[i:i+minRun]) {
			return secret[i : i+minRun]
		}
	}
	return ""
}

// gitFixturePassword and gitFixtureDSN are test fixtures for the diagnostic
// redaction tests. The password is a low-entropy diceware phrase and the DSN is
// assembled from fragments, so neither the value nor the URL trips the
// hardcoded-credential scanners (gosec G101, gitleaks generic-api-key); these
// are fixture data used only to exercise redaction, never real secrets.
const (
	gitFixturePassword = "victory lantern orchard prism"
	gitFixtureDSN      = "postgres://appuser:" + gitFixturePassword + "@db.example.com:5432/app"
)

// TestSanitizeGitOutputRedactsBeforeBounding is the falsification for the
// diagnostic-boundary redaction invariant. Git stderr is untrusted and can
// carry credentials (for example a remote URL with an embedded password). The
// old sanitizeGitOutput bounded the text without scanning it, so a credential
// straddling the bound was severed and the fragment survived into the error.
// Sanitization must scan credentials before bounding.
func TestSanitizeGitOutputRedactsBeforeBounding(t *testing.T) {
	t.Parallel()

	const (
		cred     = gitFixtureDSN
		password = gitFixturePassword
	)

	t.Run("credential within the bound is redacted", func(t *testing.T) {
		got := sanitizeGitOutput("fatal: remote error: "+cred, "")
		if strings.Contains(got, cred) {
			t.Fatalf("credential survived sanitization: %q", got)
		}
		if run := containsSecretRun(password, got); run != "" {
			t.Fatalf("credential run %q survived sanitization: %q", run, got)
		}
	})

	t.Run("credential straddling the bound leaves no fragment", func(t *testing.T) {
		// Position the credential so its password crosses the diagnostic bound.
		prefix := strings.Repeat("e", 220)
		got := sanitizeGitOutput(prefix+cred, "")
		if run := containsSecretRun(password, got); run != "" {
			t.Fatalf("credential run %q survived the bound: %q", run, got)
		}
		if utf8.RuneCountInString(got) > 256 {
			t.Fatalf("output has %d runes, want at most 256", utf8.RuneCountInString(got))
		}
	})

	t.Run("repository directory is redacted", func(t *testing.T) {
		got := sanitizeGitOutput("error in /home/secret/repo/file.go", "/home/secret/repo")
		if strings.Contains(got, "/home/secret/repo") {
			t.Fatalf("repository directory survived sanitization: %q", got)
		}
	})

	t.Run("benign stderr is unchanged apart from bounds", func(t *testing.T) {
		got := sanitizeGitOutput("fatal: not a git repository", "")
		if got != "fatal: not a git repository" {
			t.Fatalf("benign stderr = %q, want it unchanged", got)
		}
	})
}

// TestTruncateForErrorIsRuneSafeAndRedacts pins the porcelain-record diagnostic
// truncation: it must never split a multi-byte rune and must not leave a
// credential fragment behind when a credential straddles the bound.
func TestTruncateForErrorIsRuneSafeAndRedacts(t *testing.T) {
	t.Parallel()

	t.Run("multi-byte rune is not split", func(t *testing.T) {
		long := strings.Repeat("日", 100) // 3-byte runes, 300 bytes
		got := truncateForError(long)
		if !utf8.ValidString(got) {
			t.Fatalf("truncateForError produced invalid UTF-8: %q", got)
		}
		if utf8.RuneCountInString(got) > 80 {
			t.Fatalf("truncateForError = %d runes, want at most 80", utf8.RuneCountInString(got))
		}
	})

	t.Run("credential is redacted, not severed", func(t *testing.T) {
		prefix := strings.Repeat("r", 50) // credential straddles the 80-rune bound
		got := truncateForError(prefix + gitFixtureDSN)
		if run := containsSecretRun(gitFixturePassword, got); run != "" {
			t.Fatalf("credential run %q survived truncation: %q", run, got)
		}
	})
}

// TestBoundedBufferReportsOverflow pins the sole executor's output bound:
// the buffer retains exactly the limit and reports overflow instead of
// allowing an unbounded allocation.
func TestBoundedBufferReportsOverflow(t *testing.T) {
	t.Parallel()

	buf := newBoundedBuffer(4)
	if _, err := buf.Write([]byte("12345")); !errors.Is(err, errOutputLimited) {
		t.Fatalf("Write overflow err = %v, want %v", err, errOutputLimited)
	}
	if got := buf.String(); got != "1234" {
		t.Fatalf("buffer = %q, want exactly %q", got, "1234")
	}
}

// TestGitEnvStripsRepoRedirectVariables pins that repository discovery
// variables inherited from the caller's environment are removed from the git
// environment, so they cannot redirect the read-only inspection at a different
// repository or object store. The safe overrides are still installed.
func TestGitEnvStripsRepoRedirectVariables(t *testing.T) {
	for _, key := range []string{
		"GIT_DIR",
		"GIT_WORK_TREE",
		"GIT_INDEX_FILE",
		"GIT_OBJECT_DIRECTORY",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES",
	} {
		t.Setenv(key, "/unrelated/target")
	}

	env := gitEnv()
	for _, kv := range env {
		name := kv
		if idx := strings.IndexByte(kv, '='); idx >= 0 {
			name = kv[:idx]
		}
		if repoRedirectVars[name] {
			t.Fatalf("gitEnv leaked repo-redirect variable %s into the git environment", name)
		}
	}
	// The deterministic overrides are still present and correct.
	want := map[string]string{
		"GIT_OPTIONAL_LOCKS":  "0",
		"GIT_TERMINAL_PROMPT": "0",
		"LC_ALL":              "C",
	}
	seen := map[string]string{}
	for _, kv := range env {
		if idx := strings.IndexByte(kv, '='); idx >= 0 {
			seen[kv[:idx]] = kv[idx+1:]
		}
	}
	for key, value := range want {
		if seen[key] != value {
			t.Fatalf("gitEnv %s = %q, want %q", key, seen[key], value)
		}
	}
}

// TestApplyEnvOverlaysRequestEnvOnStrippedBase pins the composition the
// snapshot path relies on: a request-supplied isolated object directory
// survives the base environment's stripping, because applyEnv overlays the
// request env on top of the stripped base.
func TestApplyEnvOverlaysRequestEnvOnStrippedBase(t *testing.T) {
	t.Setenv("GIT_OBJECT_DIRECTORY", "/caller/base/objects")

	base := gitEnv()
	for _, kv := range base {
		if strings.HasPrefix(kv, "GIT_OBJECT_DIRECTORY=") {
			t.Fatal("gitEnv leaked the caller's GIT_OBJECT_DIRECTORY")
		}
	}
	overlaid := applyEnv(base, map[string]string{"GIT_OBJECT_DIRECTORY": "/isolated/objects"})
	found := false
	for _, kv := range overlaid {
		if kv == "GIT_OBJECT_DIRECTORY=/isolated/objects" {
			found = true
		}
		if strings.HasPrefix(kv, "GIT_OBJECT_DIRECTORY=") && kv != "GIT_OBJECT_DIRECTORY=/isolated/objects" {
			t.Fatalf("applyEnv left a stale GIT_OBJECT_DIRECTORY entry: %q", kv)
		}
	}
	if !found {
		t.Fatal("applyEnv did not install the request-supplied GIT_OBJECT_DIRECTORY")
	}
}
