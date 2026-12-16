package source

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

// gitCommand is the sole executable this package starts.
const gitCommand = "git"

// Request describes one fixed-argument Git invocation. Callers must never
// interpolate repository-controlled text into Args or Stdin.
type Request struct {
	Dir       string
	Args      []string
	Env       map[string]string
	Stdin     []byte
	MaxOutput int
}

// Result is the bounded result of one Git invocation.
type Result struct {
	Stdout []byte
	Stderr string
}

// RunGit executes Git through the package's sole bounded, read-only-safe
// process executor. It never invokes a shell.
func RunGit(ctx context.Context, req Request) (Result, error) {
	op := gitCommand
	if len(req.Args) > 0 {
		op = "git " + req.Args[0]
	}
	result, err := executeGit(ctx, req)
	if err != nil {
		return result, classifyGitRunError(op, result, err)
	}
	return result, nil
}

// classifyGitRunError maps one executeGit failure to the package taxonomy.
// Already-classified validation and context failures pass through; output
// overflow becomes OUTPUT_LIMIT; process failures are classified from the
// already-sanitized stderr in result.
func classifyGitRunError(op string, result Result, err error) error {
	if errors.Is(err, errOutputLimited) {
		return &Error{
			Kind:   domain.ErrorKindOutputLimit,
			Op:     op,
			Detail: detailBoundedOutputLimit,
			Err:    err,
		}
	}
	var sourceErr *Error
	if errors.As(err, &sourceErr) {
		return sourceErr
	}
	return classifyCommandError(op, result.Stderr, err)
}

// executeGit is the only implementation that starts a Git process. It
// returns the raw process error (or errOutputLimited) for classification by
// its callers; request-shape and already-expired-context failures are
// returned classified because no process ran.
func executeGit(ctx context.Context, req Request) (Result, error) {
	if req.Dir == "" {
		return Result{}, &Error{Kind: domain.ErrorKindMalformedOutput, Op: gitCommand, Detail: "missing repository directory"}
	}
	if len(req.Args) == 0 {
		return Result{}, &Error{Kind: domain.ErrorKindMalformedOutput, Op: gitCommand, Detail: "missing git command"}
	}
	if err := ctx.Err(); err != nil {
		return Result{}, classifyContextError("git "+req.Args[0], err)
	}

	maxOutput := req.MaxOutput
	if maxOutput <= 0 {
		maxOutput = DefaultMaxOutput
	}

	fullArgs := make([]string, 0, len(req.Args)+10)
	fullArgs = append(fullArgs,
		"-c", "core.fsmonitor=false",
		"-c", "core.untrackedCache=false",
		"-c", "core.preloadIndex=false",
		"--no-optional-locks",
		"-C", req.Dir,
	)
	fullArgs = append(fullArgs, req.Args...)

	cmd := exec.CommandContext(ctx, gitCommand)
	cmd.Args = append(cmd.Args, fullArgs...)
	cmd.Env = applyEnv(gitEnv(), req.Env)
	if req.Stdin != nil {
		cmd.Stdin = bytes.NewReader(req.Stdin)
	}

	stdout := newBoundedBuffer(maxOutput)
	stderr := newBoundedBuffer(maxOutput)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	runErr := cmd.Run()
	result := Result{
		Stdout: append([]byte(nil), stdout.Bytes()...),
		Stderr: sanitizeGitOutput(stderr.String(), req.Dir),
	}
	if stdout.limited || stderr.limited {
		return result, errOutputLimited
	}
	return result, runErr
}

// applyEnv overlays explicit request environment variables on top of the safe
// base environment. Later entries win for duplicate keys, matching os/exec.
func applyEnv(base []string, overrides map[string]string) []string {
	if len(overrides) == 0 {
		return base
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		key := kv
		if idx := strings.IndexByte(kv, '='); idx >= 0 {
			key = kv[:idx]
		}
		if _, ok := overrides[key]; ok {
			continue
		}
		out = append(out, kv)
	}
	for key, value := range overrides {
		out = append(out, key+"="+value)
	}
	return out
}
