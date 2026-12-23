// Package source reads target repository metadata through a read-only,
// bounded process boundary.
//
// The source package never mutates the target repository and never returns a
// compatibility verdict. It returns paths and classified infrastructure
// errors only.
package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/dhjohan/skewdeploy/internal/domain"
	"github.com/dhjohan/skewdeploy/internal/redact"
)

// DefaultMaxOutput bounds combined Git stdout captured for one command.
const DefaultMaxOutput = 8 << 20 // 8 MiB

var (
	errOutputLimited      = errors.New("output limit exceeded")
	errUnresolvedConflict = errors.New("unresolved merge conflict")
)

// opStatus is the stable operation name used in source error rendering.
const opStatus = "git status"

// Error is the source package failure taxonomy. It has exactly one wrapped
// cause and carries a stable domain error kind for callers.
type Error struct {
	Kind   domain.ErrorKind
	Op     string
	Detail string
	Err    error
}

// Error renders a bounded, control-stripped, credential-redacted message. The
// wrapped cause remains available through Unwrap but is never rendered here.
func (e *Error) Error() string {
	if e.Detail != "" {
		return redact.RedactString(e.Op + ": " + e.Detail)
	}
	return redact.RedactString(e.Op)
}

// Unwrap exposes the single underlying cause.
func (e *Error) Unwrap() error {
	return e.Err
}

// StatusResult contains repository-relative paths discovered by a read-only
// status read. The gate applies its report bound after schema filtering, so
// this boundary does not truncate the complete path list.
type StatusResult struct {
	Paths []string
}

// StatusReader is the boundary used by the diff gate. Implementations must be
// read-only against the target repository.
type StatusReader interface {
	Status(ctx context.Context, dir string) (StatusResult, error)
}

// GitClient reads Git status through fixed argument arrays and bounded
// process output.
type GitClient struct {
	runner gitRunner
}

// gitRunner is the process seam shared by RunGit and the status reader. The
// production implementation is executeGit; tests substitute a fake with the
// same Result-and-error shape.
type gitRunner func(ctx context.Context, req Request) (Result, error)

// NewGitClient returns a Git-backed status reader with default bounds.
func NewGitClient() *GitClient {
	return &GitClient{runner: executeGit}
}

// Status implements StatusReader.
func (c *GitClient) Status(ctx context.Context, dir string) (StatusResult, error) {
	if err := ctx.Err(); err != nil {
		return StatusResult{}, classifyContextError("git status", err)
	}

	// Only the two boolean flags are requested. --show-toplevel is deliberately
	// absent: in a bare repository it fails the whole command with exit 128
	// ("this operation must be run in a work tree") before the results are
	// parsed, so a bare repo was misclassified as a generic command failure
	// instead of the intended UNSUPPORTED_REPOSITORY. The toplevel path is not
	// used here, and --is-inside-work-tree already guarantees a work tree has
	// one, so the two boolean flags classify every case on their own: a bare
	// repo answers "true/false" with exit 0, a work tree "false/true", and a
	// non-repository fails with "not a git repository".
	root, err := c.runGit(ctx, dir, "rev-parse", "--is-bare-repository", "--is-inside-work-tree")
	if err != nil {
		return StatusResult{}, err
	}
	lines := strings.Split(strings.TrimRight(string(root.Stdout), "\n"), "\n")
	if len(lines) != 2 {
		return StatusResult{}, &Error{
			Kind:   domain.ErrorKindMalformedOutput,
			Op:     "git rev-parse",
			Detail: "expected bare and work-tree lines",
		}
	}
	if lines[0] == "true" {
		return StatusResult{}, &Error{
			Kind:   domain.ErrorKindUnsupportedRepository,
			Op:     opStatus,
			Detail: "bare repositories are unsupported",
		}
	}
	if lines[1] != "true" {
		return StatusResult{}, &Error{
			Kind:   domain.ErrorKindNotRepository,
			Op:     opStatus,
			Detail: "not a Git work tree",
		}
	}

	submodules, err := c.runGit(ctx, dir, "ls-files", "-z", "--", ".gitmodules")
	if err != nil {
		return StatusResult{}, err
	}
	if len(submodules.Stdout) > 0 {
		return StatusResult{}, &Error{
			Kind:   domain.ErrorKindUnsupportedRepository,
			Op:     opStatus,
			Detail: "repositories with .gitmodules are unsupported in M0A",
		}
	}

	status, err := c.runGit(ctx, dir, "status", "--porcelain=v2", "--untracked-files=all", "--ignore-submodules=all", "-z")
	if err != nil {
		return StatusResult{}, err
	}

	paths, err := parseStatusZ(status.Stdout)
	if err != nil {
		kind := domain.ErrorKindMalformedOutput
		if errors.Is(err, errUnresolvedConflict) {
			kind = domain.ErrorKindUnresolvedConflict
		}
		return StatusResult{}, &Error{
			Kind:   kind,
			Op:     opStatus,
			Detail: err.Error(),
			Err:    err,
		}
	}
	return StatusResult{Paths: paths}, nil
}

// opRevParse is the stable operation name for the rev-parse probes.
const opRevParse = "git rev-parse"

// RepoRoot returns the absolute path of the work-tree root that contains dir.
// Git resolves the repository by walking upward from dir, so calling this from
// any subdirectory returns the same root — which is what a path-containment
// check needs: the boundary is the repository, not the directory the process
// happens to be started in.
//
// A directory outside any repository, or inside a bare repository (which has no
// work tree), fails here: --show-toplevel exits non-zero for both. Callers that
// want a best-effort boundary treat any error as "no repository" and choose
// their own fallback; the error is classified so a caller that needs to
// distinguish "not a repository" from an infrastructure failure can.
func (c *GitClient) RepoRoot(ctx context.Context, dir string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", classifyContextError(opRevParse, err)
	}
	result, err := c.runGit(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	root := strings.TrimSpace(string(result.Stdout))
	if root == "" {
		return "", &Error{
			Kind:   domain.ErrorKindMalformedOutput,
			Op:     opRevParse,
			Detail: "git rev-parse --show-toplevel returned an empty path",
		}
	}
	return root, nil
}

func (c *GitClient) runGit(ctx context.Context, dir string, args ...string) (Result, error) {
	result, err := c.runner(ctx, Request{Dir: dir, Args: args})
	if err != nil {
		return Result{}, classifyGitRunError("git "+args[0], result, err)
	}
	return result, nil
}

// repoRedirectVars can point Git's repository discovery, index, or object
// storage somewhere other than the -C <dir> this package passes, so a value
// inherited from the caller's environment could redirect a read-only
// inspection at a different repository. They are stripped from the base
// environment; the snapshot path supplies its own isolated values through
// Request.Env, which applyEnv overlays on top afterward.
var repoRedirectVars = map[string]bool{
	"GIT_DIR":                          true,
	"GIT_WORK_TREE":                    true,
	"GIT_INDEX_FILE":                   true,
	"GIT_OBJECT_DIRECTORY":             true,
	"GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
}

func gitEnv() []string {
	overrides := map[string]string{
		"GIT_OPTIONAL_LOCKS":  "0",
		"GIT_TERMINAL_PROMPT": "0",
		"LC_ALL":              "C",
	}
	env := os.Environ()
	out := make([]string, 0, len(env)+len(overrides))
	for _, kv := range env {
		key := kv
		if idx := strings.IndexByte(kv, '='); idx >= 0 {
			key = kv[:idx]
		}
		if _, ok := overrides[key]; ok {
			continue
		}
		if repoRedirectVars[key] {
			continue
		}
		out = append(out, kv)
	}
	for _, key := range []string{"GIT_OPTIONAL_LOCKS", "GIT_TERMINAL_PROMPT", "LC_ALL"} {
		out = append(out, key+"="+overrides[key])
	}
	return out
}

// boundedBuffer caps captured output and reports overflow instead of allowing
// an unbounded allocation.
type boundedBuffer struct {
	buf     bytes.Buffer
	limit   int
	limited bool
}

func newBoundedBuffer(limit int) *boundedBuffer {
	return &boundedBuffer{limit: limit}
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.limited {
		return 0, errOutputLimited
	}
	available := b.limit - b.buf.Len()
	if available <= 0 {
		b.limited = true
		return 0, errOutputLimited
	}
	if len(p) > available {
		b.buf.Write(p[:available])
		b.limited = true
		return len(p), errOutputLimited
	}
	return b.buf.Write(p)
}

func (b *boundedBuffer) Bytes() []byte {
	return b.buf.Bytes()
}

func (b *boundedBuffer) String() string {
	return b.buf.String()
}

func classifyContextError(op string, err error) *Error {
	if errors.Is(err, context.DeadlineExceeded) {
		return &Error{Kind: domain.ErrorKindTimeout, Op: op, Detail: "context deadline exceeded", Err: err}
	}
	return &Error{Kind: domain.ErrorKindCancelled, Op: op, Detail: "context cancelled", Err: err}
}

func classifyCommandError(op, stderr string, err error) *Error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return classifyContextError(op, err)
	}
	if errors.Is(err, context.Canceled) {
		return classifyContextError(op, err)
	}
	if errors.Is(err, exec.ErrNotFound) {
		return &Error{Kind: domain.ErrorKindGitUnavailable, Op: op, Detail: "git executable not found", Err: err}
	}
	// stderr arrives already sanitized by executeGit; this helper only
	// classifies it for the public error.
	if strings.Contains(strings.ToLower(stderr), "not a git repository") {
		return &Error{Kind: domain.ErrorKindNotRepository, Op: op, Detail: "not a Git work tree", Err: err}
	}
	detail := "git command failed"
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		detail = fmt.Sprintf("git command failed with exit code %d", exitErr.ExitCode())
		if stderr != "" {
			detail += ": " + stderr
		}
	}
	return &Error{Kind: domain.ErrorKindCommandFailed, Op: op, Detail: detail, Err: err}
}

// maxGitDiagnosticLen bounds one sanitized git stderr diagnostic.
const maxGitDiagnosticLen = 256

// sanitizeGitOutput redacts the local repository directory, removes terminal
// control characters, scans for credential shapes, and bounds the diagnostic
// before it can reach a report. The credential scan runs before the bound (via
// redact.RedactBound), so a credential straddling the bound is redacted whole
// and can never survive as a severed fragment.
func sanitizeGitOutput(s, dir string) string {
	if dir != "" {
		s = strings.ReplaceAll(s, dir, "<repo>")
		s = strings.ReplaceAll(s, strings.ReplaceAll(dir, `/`, `\`), "<repo>")
	}
	return redact.RedactBound(s, maxGitDiagnosticLen)
}

// parseStatusZ parses NUL-delimited porcelain v2 output. It returns all
// changed and untracked paths, including both sides of a rename.
func parseStatusZ(data []byte) ([]string, error) {
	records := bytes.Split(data, []byte{0})
	if len(records) > 0 {
		records[0] = stripStatusHeaders(records[0])
	}

	paths := make([]string, 0, 16)
	for i := 0; i < len(records); i++ {
		record := string(records[i])
		if record == "" || strings.HasPrefix(record, "#") {
			continue
		}
		recordType, _, _ := strings.Cut(record, " ")
		switch recordType {
		case "1":
			// The path is the remainder after eight fixed metadata fields.
			fields := strings.SplitN(record, " ", 9)
			if len(fields) < 9 {
				return nil, fmt.Errorf("malformed porcelain v2 change record: %q", truncateForError(record))
			}
			paths = appendPath(paths, fields[8])
		case "2":
			// The new path is the remainder after nine fixed metadata fields;
			// the original path is the following NUL-delimited record.
			fields := strings.SplitN(record, " ", 10)
			if len(fields) < 10 {
				return nil, fmt.Errorf("malformed porcelain v2 rename record: %q", truncateForError(record))
			}
			if i+1 >= len(records) || len(records[i+1]) == 0 {
				return nil, errors.New("malformed porcelain v2 rename record: missing original path")
			}
			paths = appendPath(paths, fields[9])
			paths = appendPath(paths, string(records[i+1]))
			i++
		case "u":
			// Unmerged records have ten fixed metadata fields before the path.
			fields := strings.SplitN(record, " ", 11)
			path := ""
			if len(fields) >= 11 {
				path = fields[10]
			}
			return nil, fmt.Errorf("%w: %q", errUnresolvedConflict, truncateForError(path))
		case "?":
			fields := strings.SplitN(record, " ", 2)
			if len(fields) < 2 {
				return nil, fmt.Errorf("malformed porcelain v2 untracked record: %q", truncateForError(record))
			}
			paths = appendPath(paths, fields[1])
		case "!":
			// Ignored entries are intentionally not evaluated.
		default:
			return nil, fmt.Errorf("unknown porcelain v2 record type %q", truncateForError(recordType))
		}
	}
	return paths, nil
}

func appendPath(paths []string, path string) []string {
	if path == "" {
		return paths
	}
	return append(paths, path)
}

func stripStatusHeaders(record []byte) []byte {
	text := string(record)
	if !strings.HasPrefix(text, "#") {
		return record
	}
	parts := strings.Split(text, "\n")
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		if !strings.HasPrefix(part, "#") {
			kept = append(kept, part)
		}
	}
	return []byte(strings.Join(kept, "\n"))
}

// maxErrorFragmentLen bounds one untrusted porcelain fragment embedded in an
// error diagnostic.
const maxErrorFragmentLen = 80

// truncateForError bounds one untrusted porcelain fragment (a record, path, or
// record type) for an error diagnostic. It is rune-safe — it never splits a
// multi-byte rune the way a byte slice would — and it runs the credential scan
// before bounding, so a credential straddling the bound is redacted whole and
// can never survive as a severed fragment.
func truncateForError(s string) string {
	return redact.RedactBound(s, maxErrorFragmentLen)
}
