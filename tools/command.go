package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

const (
	defaultCommandTimeoutMS = 120_000
	maxCommandTimeoutMS     = 600_000
	commandWaitDelay        = 5 * time.Second
)

// runCommandArgs is the typed argument shape for run_command. It must agree
// with the run_command schema in schemas.go.
type runCommandArgs struct {
	Intent    string  `json:"intent,omitempty"`
	Command   string  `json:"command"`
	Cwd       *string `json:"cwd,omitempty"`
	TimeoutMS *int    `json:"timeout_ms,omitempty"`
}

func (r *Registry) executeRunCommand(ctx context.Context, args json.RawMessage) Result {
	var a runCommandArgs
	if err := decodeArgs("run_command", args, &a); err != nil {
		return Failure(CodeInvalidArgs, err.Error())
	}
	if a.Command == "" {
		return invalidArgs("run_command", "command is required")
	}
	cwd := "."
	if a.Cwd != nil {
		cwd = *a.Cwd
		if cwd == "" {
			return invalidArgs("run_command", "cwd must not be empty")
		}
	}
	timeoutMS := defaultCommandTimeoutMS
	if a.TimeoutMS != nil {
		timeoutMS = *a.TimeoutMS
		if timeoutMS < 1 {
			return invalidArgs("run_command", "timeout_ms must be at least 1")
		}
		if timeoutMS > maxCommandTimeoutMS {
			timeoutMS = maxCommandTimeoutMS
		}
	}

	rel, err := r.workspaceRel(cwd)
	if err != nil {
		return errorResult(err)
	}
	dir, err := r.ws.resolveDir(rel)
	if err != nil {
		return errorResult(fmt.Errorf("cwd %s: %w", cwd, err))
	}

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMS)*time.Millisecond)
	defer cancel()

	rewriter := r.opts.CommandRewriter
	command, rewriteStatus := rewriteCommand(runCtx, rewriter, a.Command, dir)

	stdout := &cappedBuffer{max: commandOutputCap}
	stderr := &cappedBuffer{max: commandOutputCap}
	spill := newSpillCapture(r.opts.WorkDir, commandOutputCap)
	env := commandEnv(r.opts)
	newCommand := func(command string) *exec.Cmd {
		cmd := newShellCommand(runCtx, command, dir, env, commandWaitDelay)
		cmd.Stdout = spillWriter{inline: stdout, capture: spill, stream: 0}
		cmd.Stderr = spillWriter{inline: stderr, capture: spill, stream: 1}
		cmd.Stdin = nil
		return cmd
	}

	start := time.Now()
	cmd := newCommand(command)
	if rewriter != nil {
		if res, stopped := commandStartContextFailure(ctx, runCtx); stopped {
			return res
		}
	}
	startErr := cmd.Start()
	if rewriteStatus == "applied" && errors.Is(startErr, syscall.E2BIG) {
		// exec rejected the replacement before the shell could run.
		rewriteStatus = "fallback"
		cmd = newCommand(a.Command)
		if res, stopped := commandStartContextFailure(ctx, runCtx); stopped {
			return res
		}
		startErr = cmd.Start()
	}
	if startErr != nil {
		elapsed := time.Since(start).Milliseconds()
		if code, msg, timedOut := commandContextFailure(ctx, runCtx); code != "" {
			return Result{OK: false, Code: code, Error: msg, TimedOut: timedOut, DurationMS: elapsed}
		}
		return Result{OK: false, Code: CodeSpawnFailed, Error: sanitizeUTF8(fmt.Sprintf("start command: %v", startErr)), Details: commandResultDetails("", rewriteStatus), DurationMS: elapsed}
	}
	waitErr := cmd.Wait()
	elapsed := time.Since(start).Milliseconds()

	out, streamTruncated := commandOutput(stdout, stderr)
	out, truncated, details := finalizeCommandOutput(out, streamTruncated, spill, rewriteStatus)
	if code, msg, timedOut := commandContextFailure(ctx, runCtx); code != "" {
		return Result{
			OK:         false,
			Code:       code,
			Output:     out,
			Error:      msg,
			TimedOut:   timedOut,
			Truncated:  truncated,
			Details:    details,
			DurationMS: elapsed,
		}
	}

	var exitErr *exec.ExitError
	switch {
	case waitErr == nil:
		code := 0
		return Result{OK: true, Code: CodeOK, Output: out, ExitCode: &code, Truncated: truncated, Details: details, DurationMS: elapsed}
	case errors.As(waitErr, &exitErr):
		code := exitErr.ExitCode()
		return Result{OK: true, Code: CodeOK, Output: out, ExitCode: &code, Truncated: truncated, Details: details, DurationMS: elapsed}
	case cmd.ProcessState != nil:
		// WaitDelay (or a post-exit wait error) can surface after the process
		// itself finished; the process status is still the normal result.
		code := cmd.ProcessState.ExitCode()
		return Result{OK: true, Code: CodeOK, Output: out, ExitCode: &code, Truncated: truncated, Details: details, DurationMS: elapsed}
	default:
		return Result{
			OK:         false,
			Code:       CodeSpawnFailed,
			Output:     out,
			Error:      sanitizeUTF8(fmt.Sprintf("wait for command: %v", waitErr)),
			Truncated:  truncated,
			Details:    details,
			DurationMS: elapsed,
		}
	}
}

func rewriteCommand(ctx context.Context, rewriter CommandRewriter, original, dir string) (command, status string) {
	if rewriter == nil || ctx.Err() != nil {
		return original, ""
	}
	rewrite, err := rewriter.Rewrite(ctx, original, dir)
	switch {
	case err != nil:
		return original, "fallback"
	case !rewrite.Rewritten || rewrite.Command == original:
		return original, "unchanged"
	case strings.TrimSpace(rewrite.Command) == "" || strings.ContainsRune(rewrite.Command, 0):
		return original, "fallback"
	default:
		return rewrite.Command, "applied"
	}
}

func commandStartContextFailure(parent, runCtx context.Context) (Result, bool) {
	if code, msg, timedOut := commandContextFailure(parent, runCtx); code != "" {
		return Result{Code: code, Error: msg, TimedOut: timedOut}, true
	}
	// The deadline can elapse before its timer delivers cancellation.
	if deadline, ok := runCtx.Deadline(); ok && !time.Now().Before(deadline) {
		return Result{Code: CodeTimeout, Error: "command timed out", TimedOut: true}, true
	}
	return Result{}, false
}

// commandContextFailure classifies a canceled or timed-out command context.
// The parent context's cancellation is reported as canceled; a deadline is a
// timeout whether it came from the tool timeout or a parent deadline.
func commandContextFailure(parent, runCtx context.Context) (Code, string, bool) {
	if err := parent.Err(); err != nil {
		if errors.Is(err, context.Canceled) {
			return CodeCanceled, "command canceled", false
		}
		return CodeTimeout, "command timed out", true
	}
	if err := runCtx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return CodeTimeout, "command timed out", true
		}
		return CodeCanceled, "command canceled", false
	}
	return "", "", false
}

// commandOutput renders labeled streams and applies the combined cap.
func commandOutput(stdout, stderr *cappedBuffer) (string, bool) {
	stdoutStr, stdoutTruncated := stdout.render()
	stderrStr, stderrTruncated := stderr.render()
	stdoutStr = sanitizeUTF8(stdoutStr)
	stderrStr = sanitizeUTF8(stderrStr)

	var b strings.Builder
	if stdoutStr != "" {
		b.WriteString("stdout:\n")
		b.WriteString(stdoutStr)
		if !strings.HasSuffix(stdoutStr, "\n") {
			b.WriteByte('\n')
		}
	}
	if stderrStr != "" {
		b.WriteString("stderr:\n")
		b.WriteString(stderrStr)
		if !strings.HasSuffix(stderrStr, "\n") {
			b.WriteByte('\n')
		}
	}
	out, combinedTruncated := capOutput(b.String(), commandOutputCap)
	return out, combinedTruncated || stdoutTruncated || stderrTruncated
}

// commandEnv returns the explicit child environment allowlist. It never
// inherits os.Environ wholesale.
//
// HOME is inherited rather than replaced: it is where git, ssh, and language
// toolchains find user identity and configuration, and a harness-owned HOME
// silently breaks git commits. Replacing it buys no containment, because
// run_command already runs with the harness's privileges and can read any path
// by absolute name; the boundary is external isolation (bwrap, container, VM).
// TMPDIR stays harness-owned because the host /tmp may be noexec, size-limited,
// or cleaned mid-session.
func commandEnv(opts Options) []string {
	env := make([]string, 0, 6)
	add := func(name, value string) {
		if envDenied(name) {
			return
		}
		env = append(env, name+"="+value)
	}
	for _, name := range []string{"PATH", "LANG", "LC_ALL", "TERM", "HOME"} {
		if value, ok := os.LookupEnv(name); ok {
			add(name, value)
		}
	}
	if opts.TmpDir != "" {
		add("TMPDIR", opts.TmpDir)
	}
	return env
}

// envDenied reports whether a variable name matches the defense-in-depth
// credential denylist.
func envDenied(name string) bool {
	upper := strings.ToUpper(name)
	for _, suffix := range []string{"_TOKEN", "_SECRET", "_KEY", "_PASSWORD"} {
		if strings.HasSuffix(upper, suffix) {
			return true
		}
	}
	return false
}
