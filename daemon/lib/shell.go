package lib

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// These helpers execute binaries directly without shell expansion. Callers must
// pass fixed internal commands or values that have already been validated.

// execCommand is a package-level variable that defaults to exec.CommandContext.
// It can be overridden in tests to inject mock command execution.
var execCommand = exec.CommandContext

// ExecCommand executes a shell command with timeout
func ExecCommand(command string, args ...string) ([]string, error) {
	return ExecCommandWithTimeout(60*time.Second, command, args...)
}

// ExecCommandWithTimeout executes a command with a specific timeout.
// stdout reading runs on a separate goroutine so a child process stuck in
// uninterruptible sleep (e.g. smartctl against an unresponsive disk) cannot
// block the caller past the configured deadline.
func ExecCommandWithTimeout(timeout time.Duration, command string, args ...string) ([]string, error) {
	return ExecCommandWithContext(context.Background(), timeout, command, args...)
}

// ExecCommandWithContext executes a command honoring both parent cancellation
// and a bounded timeout. stdout reading runs on a separate goroutine so a child
// process stuck in uninterruptible sleep cannot block the caller past
// cancellation or timeout.
func ExecCommandWithContext(parent context.Context, timeout time.Duration, command string, args ...string) ([]string, error) {
	if parent == nil {
		parent = context.Background()
	}
	if err := parent.Err(); err != nil {
		return nil, fmt.Errorf("command canceled: %w", err)
	}

	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	cmd := execCommand(ctx, command, args...) // #nosec G204 -- callers pass validated commands and arguments without shell interpolation
	cancelProcessGroup(cmd)
	cmd.WaitDelay = time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("failed to create stdout pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("failed to start command: %w", err)
	}

	type readResult struct {
		lines []string
		err   error
	}
	resultCh := make(chan readResult, 1)

	go func() {
		var lines []string
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			lines = append(lines, scanner.Text())
		}
		resultCh <- readResult{lines: lines, err: scanner.Err()}
	}()

	var lines []string
	var scanErr error

	select {
	case res := <-resultCh:
		lines = res.lines
		scanErr = res.err
	case <-ctx.Done():
		// Context expired or parent canceled while reading — kill and clean up without blocking caller.
		if cmd.Cancel != nil {
			_ = cmd.Cancel()
		} else if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = stdout.Close()
		select {
		case res := <-resultCh:
			lines = res.lines
		case <-time.After(10 * time.Millisecond):
		}
		go func() {
			<-resultCh
			_ = cmd.Wait()
		}()
		if parentErr := parent.Err(); parentErr != nil {
			return lines, fmt.Errorf("command canceled: %w", parentErr)
		}
		return lines, fmt.Errorf("command timed out after %v", timeout)
	}

	if scanErr != nil {
		_ = cmd.Wait()
		return lines, fmt.Errorf("error reading output: %w", scanErr)
	}

	if err := cmd.Wait(); err != nil {
		if parentErr := parent.Err(); parentErr != nil {
			return lines, fmt.Errorf("command canceled: %w", parentErr)
		}
		if ctx.Err() == context.DeadlineExceeded {
			return lines, fmt.Errorf("command timed out after %v", timeout)
		}
		return lines, fmt.Errorf("command failed: %w", err)
	}

	return lines, nil
}

// ExecCommandOutput executes a command and returns combined output
func ExecCommandOutput(command string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, command, args...) // #nosec G204 -- callers pass validated commands and arguments without shell interpolation
	output, err := cmd.CombinedOutput()
	if err != nil {
		return string(output), fmt.Errorf("command failed: %w", err)
	}

	return string(output), nil
}

// ExecCommandOutputWithTimeout executes a command and returns its combined
// output, killing it after timeout. WaitDelay keeps a child process that
// inherited the output pipe (e.g. one started by a shell script) from
// blocking the caller long after the deadline.
func ExecCommandOutputWithTimeout(timeout time.Duration, command string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, command, args...) // #nosec G204 -- callers pass validated commands and arguments without shell interpolation
	cmd.WaitDelay = time.Second
	output, err := cmd.CombinedOutput()
	if err != nil {
		return string(output), fmt.Errorf("command failed: %w", err)
	}

	return string(output), nil
}

// ExecCommandOutputWithContext executes a command and returns combined output,
// honouring the caller's context for cancellation.
func ExecCommandOutputWithContext(ctx context.Context, command string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, command, args...) // #nosec G204 -- callers pass validated commands and arguments without shell interpolation
	cancelProcessGroup(cmd)
	cmd.WaitDelay = time.Second
	output, err := cmd.CombinedOutput()
	if err != nil {
		return string(output), fmt.Errorf("command failed: %w", err)
	}
	return string(output), nil
}

// ExecCommandOutputWithCancelHook behaves like ExecCommandOutputWithContext,
// but when ctx is cancelled it freezes the child's process group, calls inspect
// with the group id, kills the group, and runs the cleanup returned by inspect
// once the command has exited. inspect runs only on cancellation.
func ExecCommandOutputWithCancelHook(ctx context.Context, inspect func(pgid int) func(), command string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, command, args...) // #nosec G204 -- callers pass validated commands and arguments without shell interpolation
	var cleanup func()
	cancelProcessGroupWithHook(cmd, func(pgid int) {
		if inspect != nil {
			cleanup = inspect(pgid)
		}
	})
	cmd.WaitDelay = time.Second
	output, err := cmd.CombinedOutput()
	// Wait returns only after Cancel has finished, so cleanup is visible here.
	if cleanup != nil {
		cleanup()
	}
	if ctxErr := ctx.Err(); err != nil && ctxErr != nil {
		return string(output), fmt.Errorf("command failed: %w", ctxErr)
	}
	if err != nil {
		return string(output), fmt.Errorf("command failed: %w", err)
	}
	return string(output), nil
}

// ExecCommandStreamWithCancelHook executes a command directly without shell
// expansion, streaming combined stdout and stderr line by line to onLine. A line
// ends at LF, CR or CRLF.
// Each emitted line is bounded to maxLineBytes (defaulting to 4096 when <= 0),
// draining any excess bytes without failing or growing memory unboundedly and
// reporting truncated=true for that line. When ctx is cancelled, it freezes
// the child process group, calls inspect(pgid), kills the group with SIGKILL,
// and runs the cleanup callback returned by inspect once the command exits.
func ExecCommandStreamWithCancelHook(
	ctx context.Context,
	maxLineBytes int,
	inspect func(pgid int) func(),
	onLine func(line string, truncated bool),
	command string,
	args ...string,
) error {
	if maxLineBytes <= 0 {
		maxLineBytes = 4096
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("failed to create output pipe: %w", err)
	}

	cmd := exec.CommandContext(ctx, command, args...) // #nosec G204 -- callers pass validated commands and arguments without shell interpolation
	cmd.Stdout = pw
	cmd.Stderr = pw
	var cleanup func()
	cancelProcessGroupWithHook(cmd, func(pgid int) {
		if inspect != nil {
			cleanup = inspect(pgid)
		}
	})
	cmd.WaitDelay = time.Second

	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		_ = pr.Close()
		return fmt.Errorf("failed to start command: %w", err)
	}
	// Close the parent's copy of the write end so pr observes EOF once the
	// child process group finishes.
	_ = pw.Close()

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		streamBoundedLines(pr, maxLineBytes, onLine)
	}()

	waitErr := cmd.Wait()
	// Wait for buffered pipe output to drain; if cancellation left an orphan
	// outside the process group holding the pipe, close pr after WaitDelay.
	select {
	case <-readDone:
	case <-time.After(time.Second):
		_ = pr.Close()
		<-readDone
	}
	_ = pr.Close()

	// cmd.Wait returns only after cmd.Cancel has finished, so cleanup is visible here.
	if cleanup != nil {
		cleanup()
	}
	if ctxErr := ctx.Err(); waitErr != nil && ctxErr != nil {
		return fmt.Errorf("command failed: %w", ctxErr)
	}
	if waitErr != nil {
		return fmt.Errorf("command failed: %w", waitErr)
	}
	return nil
}

// streamBoundedLines ends a line at LF, CR or CRLF. The plugin CLI ends download
// progress with a bare CR, so a line is emitted as soon as its CR arrives.
func streamBoundedLines(r io.Reader, maxLineBytes int, onLine func(line string, truncated bool)) {
	reader := bufio.NewReaderSize(r, 4096)
	buf := make([]byte, 0, min(maxLineBytes, 4096))
	truncated := false
	afterCR := false
	emit := func() {
		if onLine != nil {
			onLine(string(buf), truncated)
		}
		buf = buf[:0]
		truncated = false
	}
	for {
		b, err := reader.ReadByte()
		if err != nil {
			if len(buf) > 0 || truncated {
				emit()
			}
			return
		}
		switch {
		case b == '\n' && afterCR: // second half of CRLF
		case b == '\n' || b == '\r':
			emit()
		case len(buf) < maxLineBytes:
			buf = append(buf, b)
		default:
			truncated = true
		}
		afterCR = b == '\r'
	}
}

// ExecCommandWithEnvAndDir executes a command directly without shell expansion
// using an explicit working directory (when non-empty) and explicit allowlisted
// environment slice, returning combined stdout and stderr verbatim.
func ExecCommandWithEnvAndDir(ctx context.Context, dir string, env []string, command string, args ...string) (string, error) {
	cmd := execCommand(ctx, command, args...) // #nosec G204 -- callers pass validated commands and arguments without shell interpolation
	if dir != "" {
		cmd.Dir = dir
	}
	if len(env) > 0 {
		cmd.Env = env
	}
	cancelProcessGroup(cmd)
	cmd.WaitDelay = time.Second
	output, err := cmd.CombinedOutput()
	if err != nil {
		return string(output), fmt.Errorf("command failed: %w", err)
	}
	return string(output), nil
}

// ExecCommandStdout executes a command and returns only stdout, discarding
// stderr. Use this instead of ExecCommandOutput when the output is
// machine-parsed (e.g. JSON) and stderr warnings could contaminate results.
func ExecCommandStdout(command string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cmd := execCommand(ctx, command, args...) // #nosec G204 -- callers pass validated commands and arguments without shell interpolation
	out, err := cmd.Output()
	if err != nil {
		return string(out), fmt.Errorf("command failed: %w", err)
	}
	return string(out), nil
}

const maxGuardedStderrBytes = 4096

type cappedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	remaining := b.max - b.buf.Len()
	if remaining > 0 {
		if len(p) <= remaining {
			_, _ = b.buf.Write(p)
		} else {
			_, _ = b.buf.Write(p[:remaining])
		}
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	return b.buf.String()
}

// ExecCommandStdoutGuarded runs a command and returns only its stdout. The child
// is killed when ctx is cancelled or timeout elapses, and the call returns
// immediately in that case. The returned channel is closed once the child has
// actually been reaped, which can be much later than the return when the child
// is stuck in uninterruptible sleep (e.g. a storage tool waiting on stalled
// controller firmware). Callers that must never run two instances of a tool at
// once can poll that channel before starting the next invocation.
// On non-zero exit (after Wait completes), up to 4 KiB of stderr is included
// in the returned error so callers can diagnose option/CLI errors without
// polluting stdout.
func ExecCommandStdoutGuarded(ctx context.Context, timeout time.Duration, command string, args ...string) (string, <-chan struct{}, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	done := make(chan struct{})

	cmd := execCommand(runCtx, command, args...) // #nosec G204 -- callers pass validated commands and arguments without shell interpolation
	cmd.WaitDelay = time.Second
	var stdout bytes.Buffer
	stderr := &cappedBuffer{max: maxGuardedStderrBytes}
	cmd.Stdout = &stdout
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		cancel()
		close(done)
		return "", done, fmt.Errorf("failed to start command: %w", err)
	}

	result := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		// Close done before sending the wait result so callers receiving a
		// normal completion immediately observe <-done as closed without a race.
		close(done)
		result <- err
	}()

	var waitErr error
	select {
	case waitErr = <-result:
	case <-runCtx.Done():
	}
	ctxErr := runCtx.Err()
	cancel()
	if ctxErr != nil {
		// The context killed the child. stdout/stderr are not read: unless Wait
		// has returned, the copy goroutine may still be writing to them.
		return "", done, fmt.Errorf("command %s did not finish within %v: %w", command, timeout, ctxErr)
	}
	if waitErr != nil {
		if errText := strings.TrimSpace(stderr.String()); errText != "" {
			return stdout.String(), done, fmt.Errorf("command failed: %w: %s", waitErr, errText)
		}
		return stdout.String(), done, fmt.Errorf("command failed: %w", waitErr)
	}
	return stdout.String(), done, nil
}

// ExecCommandBackground starts a command directly without shell expansion,
// connecting stdin/stdout/stderr to os.DevNull (default nil exec.Cmd stdio) and
// reaping the child process in a background goroutine. It returns the child PID
// and a buffered channel that receives the exit error (or nil) once the process completes.
func ExecCommandBackground(command string, args ...string) (int, <-chan error, error) {
	cmd := exec.Command(command, args...) // #nosec G204 -- callers pass validated commands and arguments without shell interpolation
	if err := cmd.Start(); err != nil {
		return 0, nil, fmt.Errorf("failed to start command: %w", err)
	}
	done := make(chan error, 1)
	pid := cmd.Process.Pid
	go func() {
		done <- cmd.Wait()
		close(done)
	}()
	return pid, done, nil
}

// CommandExists checks if a command exists in PATH
func CommandExists(command string) bool {
	_, err := exec.LookPath(command)
	return err == nil
}
