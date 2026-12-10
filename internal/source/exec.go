package source

import (
	"bytes"
	"context"
	"os/exec"
	"strings"

	"github.com/dhjohan/skewdeploy/internal/domain"
)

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

// RunGit executes Git through the same bounded, read-only-safe boundary used
// by the status reader. It never invokes a shell.
func RunGit(ctx context.Context, req Request) (Result, error) {
	if req.Dir == "" {
		return Result{}, &Error{Kind: domain.ErrorKindMalformedOutput, Op: "git", Detail: "missing repository directory"}
	}
	if len(req.Args) == 0 {
		return Result{}, &Error{Kind: domain.ErrorKindMalformedOutput, Op: "git", Detail: "missing git command"}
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

	cmd := exec.CommandContext(ctx, "git")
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
		return Result{}, &Error{
			Kind:   domain.ErrorKindOutputLimit,
			Op:     "git " + req.Args[0],
			Detail: detailBoundedOutputLimit,
			Err:    errOutputLimited,
		}
	}
	if runErr != nil {
		return result, classifyCommandError("git "+req.Args[0], req.Dir, commandResult{stdout: result.Stdout, stderr: result.Stderr}, runErr)
	}
	return result, nil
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
