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
)

// DefaultMaxOutput bounds combined Git stdout captured for one command.
const DefaultMaxOutput = 8 << 20 // 8 MiB

// DefaultMaxPaths bounds the number of changed paths carried into a report.
const DefaultMaxPaths = 1024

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

// Error renders a bounded, non-panicking message.
func (e *Error) Error() string {
	if e.Detail != "" {
		return e.Op + ": " + e.Detail
	}
	return e.Op
}

// Unwrap exposes the single underlying cause.
func (e *Error) Unwrap() error {
	return e.Err
}

// StatusResult contains repository-relative paths discovered by a read-only
// status read. Truncated reports that the path list was bounded.
type StatusResult struct {
	Paths     []string
	Truncated bool
}

// StatusReader is the boundary used by the diff gate. Implementations must be
// read-only against the target repository.
type StatusReader interface {
	Status(ctx context.Context, dir string) (StatusResult, error)
}

// GitClient reads Git status through fixed argument arrays and bounded
// process output.
type GitClient struct {
	runner    commandRunner
	maxOutput int
	maxPaths  int
}

// NewGitClient returns a Git-backed status reader with default bounds.
func NewGitClient() *GitClient {
	return &GitClient{
		runner:    execRunner{maxOutput: DefaultMaxOutput},
		maxOutput: DefaultMaxOutput,
		maxPaths:  DefaultMaxPaths,
	}
}

// Status implements StatusReader.
func (c *GitClient) Status(ctx context.Context, dir string) (StatusResult, error) {
	if err := ctx.Err(); err != nil {
		return StatusResult{}, classifyContextError("git status", err)
	}

	root, err := c.runGit(ctx, dir, "rev-parse", "--is-bare-repository", "--is-inside-work-tree", "--show-toplevel")
	if err != nil {
		return StatusResult{}, err
	}
	lines := strings.Split(strings.TrimRight(string(root.stdout), "\n"), "\n")
	if len(lines) != 3 {
		return StatusResult{}, &Error{
			Kind:   domain.ErrorKindMalformedOutput,
			Op:     "git rev-parse",
			Detail: "expected bare, work-tree, and toplevel lines",
		}
	}
	if lines[0] == "true" {
		return StatusResult{}, &Error{
			Kind:   domain.ErrorKindUnsupportedRepository,
			Op:     opStatus,
			Detail: "bare repositories are unsupported",
		}
	}
	if lines[1] != "true" || lines[2] == "" {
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
	if len(submodules.stdout) > 0 {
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

	paths, err := parseStatusZ(status.stdout)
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
	if len(paths) > c.maxPaths {
		return StatusResult{Paths: paths[:c.maxPaths], Truncated: true}, nil
	}
	return StatusResult{Paths: paths, Truncated: false}, nil
}

func (c *GitClient) runGit(ctx context.Context, dir string, args ...string) (commandResult, error) {
	result, err := c.runner.run(ctx, dir, args...)
	if err != nil {
		if errors.Is(err, errOutputLimited) {
			return commandResult{}, &Error{
				Kind:   domain.ErrorKindOutputLimit,
				Op:     "git " + args[0],
				Detail: "bounded output limit exceeded",
				Err:    err,
			}
		}
		return commandResult{}, classifyCommandError("git "+args[0], dir, result, err)
	}
	if len(result.stdout) > c.maxOutput {
		return commandResult{}, &Error{
			Kind:   domain.ErrorKindOutputLimit,
			Op:     "git " + args[0],
			Detail: "bounded output limit exceeded",
		}
	}
	return result, nil
}

type commandResult struct {
	stdout []byte
	stderr string
}

type commandRunner interface {
	run(ctx context.Context, dir string, args ...string) (commandResult, error)
}

type execRunner struct {
	maxOutput int
}

func (r execRunner) run(ctx context.Context, dir string, args ...string) (commandResult, error) {
	fullArgs := make([]string, 0, len(args)+10)
	fullArgs = append(fullArgs,
		"-c", "core.fsmonitor=false",
		"-c", "core.untrackedCache=false",
		"-c", "core.preloadIndex=false",
		"--no-optional-locks",
		"-C", dir,
	)
	fullArgs = append(fullArgs, args...)

	cmd := exec.CommandContext(ctx, "git")
	cmd.Args = append(cmd.Args, fullArgs...)
	cmd.Env = gitEnv()
	cmd.Stdin = nil

	stdout := newBoundedBuffer(r.maxOutput)
	stderr := newBoundedBuffer(r.maxOutput)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	runErr := cmd.Run()
	result := commandResult{stdout: append([]byte(nil), stdout.Bytes()...), stderr: sanitizeGitOutput(stderr.String(), dir)}
	if stdout.limited || stderr.limited {
		return result, errOutputLimited
	}
	return result, runErr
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

func classifyCommandError(op, dir string, result commandResult, err error) *Error {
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
	stderr := sanitizeGitOutput(result.stderr, dir)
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

// sanitizeGitOutput removes terminal control characters, redacts the local
// repository directory, and bounds diagnostics before they can reach a report.
func sanitizeGitOutput(s, dir string) string {
	if dir != "" {
		s = strings.ReplaceAll(s, dir, "<repo>")
		s = strings.ReplaceAll(s, strings.ReplaceAll(dir, `/`, `\`), "<repo>")
	}
	var b strings.Builder
	b.Grow(min(len(s), 256))
	for _, r := range s {
		if r < 0x20 && r != '\t' || r == 0x7f {
			continue
		}
		b.WriteRune(r)
		if b.Len() >= 256 {
			break
		}
	}
	return b.String()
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
		fields := strings.Split(record, " ")
		switch fields[0] {
		case "1":
			if len(fields) < 9 {
				return nil, fmt.Errorf("malformed porcelain v2 change record: %q", truncateForError(record))
			}
			paths = appendPath(paths, fields[8])
		case "2":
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
			path := ""
			if len(fields) >= 10 {
				path = fields[9]
			}
			return nil, fmt.Errorf("%w: %q", errUnresolvedConflict, truncateForError(path))
		case "?":
			if len(fields) < 2 {
				return nil, fmt.Errorf("malformed porcelain v2 untracked record: %q", truncateForError(record))
			}
			paths = appendPath(paths, fields[1])
		case "!":
			// Ignored entries are intentionally not evaluated.
		default:
			return nil, fmt.Errorf("unknown porcelain v2 record type %q", truncateForError(fields[0]))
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

func truncateForError(s string) string {
	const max = 80
	if len(s) > max {
		return s[:max] + "..."
	}
	return s
}
