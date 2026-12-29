package lib

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestExecCommand(t *testing.T) {
	// Test successful command
	lines, err := ExecCommand("echo", "hello", "world")
	if err != nil {
		t.Fatalf("ExecCommand failed: %v", err)
	}
	if len(lines) != 1 {
		t.Errorf("Expected 1 line, got %d", len(lines))
	}
	if lines[0] != "hello world" {
		t.Errorf("Expected 'hello world', got '%s'", lines[0])
	}
}

func TestExecCommandWithContext(t *testing.T) {
	t.Run("success returns stdout lines", func(t *testing.T) {
		lines, err := ExecCommandWithContext(context.Background(), 5*time.Second, "printf", "alpha\nbeta\n")
		if err != nil {
			t.Fatalf("ExecCommandWithContext failed: %v", err)
		}
		if len(lines) != 2 || lines[0] != "alpha" || lines[1] != "beta" {
			t.Fatalf("lines = %v, want [alpha beta]", lines)
		}
	})

	t.Run("nil parent context defaults to Background", func(t *testing.T) {
		var nilCtx context.Context
		lines, err := ExecCommandWithContext(nilCtx, 5*time.Second, "echo", "ok")
		if err != nil || len(lines) != 1 || lines[0] != "ok" {
			t.Fatalf("got lines=%v err=%v, want [ok]/nil", lines, err)
		}
	})

	t.Run("pre-canceled parent context fails fast", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		start := time.Now()
		_, err := ExecCommandWithContext(ctx, 5*time.Second, "sleep", "30")
		if err == nil || !strings.Contains(err.Error(), "canceled") {
			t.Fatalf("expected cancellation error, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Errorf("pre-canceled context took %v", elapsed)
		}
	})

	t.Run("active parent cancellation kills running child promptly", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(80*time.Millisecond, cancel)
		start := time.Now()
		_, err := ExecCommandWithContext(ctx, 10*time.Second, "sleep", "30")
		if err == nil || !strings.Contains(err.Error(), "canceled") {
			t.Fatalf("expected cancellation error, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Errorf("cancellation took %v, want prompt exit", elapsed)
		}
	})

	t.Run("timeout still fires with uncanceled parent", func(t *testing.T) {
		_, err := ExecCommandWithContext(context.Background(), 100*time.Millisecond, "sleep", "5")
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("expected timeout error, got %v", err)
		}
	})
}

func TestExecCommandWithTimeout(t *testing.T) {
	// Test command timeout (sleep for 2 seconds with 1 second timeout)
	_, err := ExecCommandWithTimeout(1*time.Second, "sleep", "2")
	if err == nil {
		t.Fatal("Expected timeout error, got nil")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("Expected timeout error, got: %v", err)
	}
}

func TestExecCommandOutput(t *testing.T) {
	// Test successful command with output
	output, err := ExecCommandOutput("echo", "test output")
	if err != nil {
		t.Fatalf("ExecCommandOutput failed: %v", err)
	}
	if !strings.Contains(output, "test output") {
		t.Errorf("Expected 'test output' in output, got: %s", output)
	}
}

func TestExecCommandOutputWithContext(t *testing.T) {
	t.Run("success returns combined output", func(t *testing.T) {
		out, err := ExecCommandOutputWithContext(context.Background(), "echo", "hello ctx")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(out, "hello ctx") {
			t.Errorf("output = %q, want it to contain 'hello ctx'", out)
		}
	})

	t.Run("already-cancelled context fails fast", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := ExecCommandOutputWithContext(ctx, "sleep", "30")
		if err == nil {
			t.Fatal("expected error for cancelled context, got nil")
		}
	})

	t.Run("nonexistent binary returns error", func(t *testing.T) {
		_, err := ExecCommandOutputWithContext(context.Background(), "this-binary-does-not-exist-xyz")
		if err == nil {
			t.Fatal("expected error for nonexistent binary, got nil")
		}
	})
}

func TestCommandExists(t *testing.T) {
	// Test for commands that should exist
	if !CommandExists("echo") {
		t.Error("echo command should exist")
	}
	if !CommandExists("ls") {
		t.Error("ls command should exist")
	}

	// Test for command that shouldn't exist
	if CommandExists("this-command-definitely-does-not-exist-12345") {
		t.Error("Non-existent command should not exist")
	}
}

func TestExecCommandFailure(t *testing.T) {
	// Test command that doesn't exist
	_, err := ExecCommand("command-that-does-not-exist")
	if err == nil {
		t.Fatal("Expected error for non-existent command")
	}
}

func TestExecCommandOutputFailure(t *testing.T) {
	// Test command that returns non-zero exit code
	output, err := ExecCommandOutput("false")
	if err == nil {
		t.Fatal("Expected error for failed command")
	}
	// Output might be empty but error should indicate failure
	_ = output
}

func TestExecCommandOutputNonExistent(t *testing.T) {
	// Test command that doesn't exist
	_, err := ExecCommandOutput("command-that-does-not-exist")
	if err == nil {
		t.Fatal("Expected error for non-existent command")
	}
}

func TestExecCommandWithTimeoutSuccess(t *testing.T) {
	// Test command completes within timeout
	lines, err := ExecCommandWithTimeout(5*time.Second, "echo", "quick")
	if err != nil {
		t.Fatalf("ExecCommandWithTimeout failed: %v", err)
	}
	if len(lines) != 1 || lines[0] != "quick" {
		t.Errorf("Expected ['quick'], got %v", lines)
	}
}

func TestExecCommandWithTimeoutMultiLine(t *testing.T) {
	// Test command with multiple lines of output
	lines, err := ExecCommandWithTimeout(5*time.Second, "printf", "line1\nline2\nline3")
	if err != nil {
		t.Fatalf("ExecCommandWithTimeout failed: %v", err)
	}
	if len(lines) != 3 {
		t.Errorf("Expected 3 lines, got %d", len(lines))
	}
}

func TestExecCommandWithTimeoutNonExistent(t *testing.T) {
	// Test non-existent command
	_, err := ExecCommandWithTimeout(5*time.Second, "command-that-does-not-exist")
	if err == nil {
		t.Fatal("Expected error for non-existent command")
	}
}

func TestExecCommandStdout(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantOut    string
		wantErr    bool
		wantErrMsg string
		mockStdout string
		mockStderr string
		mockExit   int
		mockCmdErr bool
	}{
		{
			name:       "success stdout-only",
			args:       []string{"echo", "hello stdout"},
			wantOut:    "hello stdout\n",
			wantErr:    false,
			mockStdout: "hello stdout\n",
			mockExit:   0,
		},
		{
			name:       "stdout with stderr present",
			args:       []string{"bash", "-c", "echo stdout_only; echo stderr_warning >&2"},
			wantOut:    "stdout_only\n",
			wantErr:    false,
			mockStdout: "stdout_only\n",
			mockStderr: "stderr_warning\n",
			mockExit:   0,
		},
		{
			name:       "non-zero exit returning wrapped command failed error",
			args:       []string{"false"},
			wantOut:    "",
			wantErr:    true,
			wantErrMsg: "command failed",
			mockStdout: "",
			mockExit:   1,
		},
		{
			name:       "non-existent command returns error",
			args:       []string{"command-that-does-not-exist-xyz"},
			wantOut:    "",
			wantErr:    true,
			wantErrMsg: "",
			mockCmdErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Save original execCommand and restore after test
			origExecCommand := execCommand
			t.Cleanup(func() {
				execCommand = origExecCommand
			})

			// Mock execCommand using the test helper process pattern
			execCommand = func(ctx context.Context, name string, arg ...string) *exec.Cmd {
				// Use the current test binary as the command to execute
				cs := []string{"-test.run=TestHelperProcess", "--", name}
				cs = append(cs, arg...)
				cmd := exec.Command(os.Args[0], cs...)
				cmd.Env = []string{
					"GO_TEST_HELPER_PROCESS=1",
					"MOCK_STDOUT=" + tt.mockStdout,
					"MOCK_STDERR=" + tt.mockStderr,
					fmt.Sprintf("MOCK_EXIT=%d", tt.mockExit),
					fmt.Sprintf("MOCK_CMD_ERR=%t", tt.mockCmdErr),
				}
				return cmd
			}

			// Execute the function under test
			var out string
			var err error
			if len(tt.args) > 0 {
				out, err = ExecCommandStdout(tt.args[0], tt.args[1:]...)
			} else {
				out, err = ExecCommandStdout("")
			}

			// Assert error expectations
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if tt.wantErrMsg != "" && !strings.Contains(err.Error(), tt.wantErrMsg) {
					t.Errorf("expected error containing %q, got %v", tt.wantErrMsg, err)
				}
			} else {
				if err != nil {
					t.Fatalf("expected no error, got %v", err)
				}
			}

			// Assert output expectations
			if out != tt.wantOut {
				t.Errorf("expected output %q, got %q", tt.wantOut, out)
			}
		})
	}
}

// TestHelperProcess is not a real test - it's a helper process used by TestExecCommandStdout
// to mock command execution. When GO_TEST_HELPER_PROCESS is set, it simulates a command
// by outputting the mock data and exiting with the mock exit code.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_TEST_HELPER_PROCESS") != "1" {
		return
	}
	defer os.Exit(0)

	// Check if we should simulate a command not found error
	if os.Getenv("MOCK_CMD_ERR") == "true" {
		fmt.Fprintf(os.Stderr, "executable file not found in $PATH\n")
		os.Exit(127)
	}

	// Write stdout
	stdout := os.Getenv("MOCK_STDOUT")
	if stdout != "" {
		fmt.Fprint(os.Stdout, stdout)
	}

	// Write stderr
	stderr := os.Getenv("MOCK_STDERR")
	if stderr != "" {
		fmt.Fprint(os.Stderr, stderr)
	}

	// Exit with the specified exit code
	exitCode := 0
	if exitStr := os.Getenv("MOCK_EXIT"); exitStr != "" {
		if ec, err := strconv.Atoi(exitStr); err == nil {
			exitCode = ec
		}
	}
	os.Exit(exitCode)
}

func TestExecCommandStdoutGuarded(t *testing.T) {
	waitDone := func(t *testing.T, done <-chan struct{}) {
		t.Helper()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("done channel was not closed after the child exited")
		}
	}

	t.Run("returns stdout only", func(t *testing.T) {
		out, done, err := ExecCommandStdoutGuarded(context.Background(), 10*time.Second,
			"sh", "-c", "echo stdout_only; echo stderr_noise >&2")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out != "stdout_only\n" {
			t.Errorf("stdout = %q, want %q", out, "stdout_only\n")
		}
		select {
		case <-done:
		default:
			t.Fatal("done channel must already be closed when ExecCommandStdoutGuarded returns normally")
		}
		waitDone(t, done)
	})

	t.Run("non-zero exit keeps stdout and wraps error with stderr", func(t *testing.T) {
		out, done, err := ExecCommandStdoutGuarded(context.Background(), 10*time.Second,
			"sh", "-c", "echo partial; echo 'lsblk: unrecognized option' >&2; exit 3")
		if err == nil || !strings.Contains(err.Error(), "command failed") || !strings.Contains(err.Error(), "unrecognized option") {
			t.Fatalf("expected command failed error with stderr, got %v", err)
		}
		if out != "partial\n" {
			t.Errorf("stdout = %q, want %q", out, "partial\n")
		}
		waitDone(t, done)
	})

	t.Run("stderr capture is bounded on oversized stderr", func(t *testing.T) {
		out, done, err := ExecCommandStdoutGuarded(context.Background(), 10*time.Second,
			"sh", "-c", "awk 'BEGIN{for(i=0;i<6000;i++) printf \"x\"}' >&2; exit 2")
		if err == nil || !strings.Contains(err.Error(), "command failed") {
			t.Fatalf("expected command failed error, got %v", err)
		}
		if out != "" {
			t.Errorf("stdout = %q, want empty", out)
		}
		if len(err.Error()) > maxGuardedStderrBytes+256 {
			t.Errorf("error length %d exceeded bounded stderr cap", len(err.Error()))
		}
		waitDone(t, done)
	})

	t.Run("timeout kills the child and reports it", func(t *testing.T) {
		start := time.Now()
		out, done, err := ExecCommandStdoutGuarded(context.Background(), 100*time.Millisecond,
			"sleep", "5")
		if err == nil || !strings.Contains(err.Error(), "did not finish within") {
			t.Fatalf("expected timeout error, got %v", err)
		}
		if out != "" {
			t.Errorf("expected no stdout on timeout, got %q", out)
		}
		if elapsed := time.Since(start); elapsed > 4*time.Second {
			t.Errorf("call returned after %v; the timeout was not honoured", elapsed)
		}
		waitDone(t, done)
	})

	t.Run("parent context cancellation stops the child", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(50*time.Millisecond, cancel)
		_, done, err := ExecCommandStdoutGuarded(ctx, 10*time.Second, "sleep", "5")
		if err == nil || !strings.Contains(err.Error(), "context canceled") {
			t.Fatalf("expected cancellation error, got %v", err)
		}
		waitDone(t, done)
	})

	t.Run("start failure closes done immediately", func(t *testing.T) {
		_, done, err := ExecCommandStdoutGuarded(context.Background(), time.Second,
			"command-that-does-not-exist-xyz")
		if err == nil || !strings.Contains(err.Error(), "failed to start command") {
			t.Fatalf("expected start error, got %v", err)
		}
		select {
		case <-done:
		default:
			t.Fatal("done channel should be closed when the command never started")
		}
	})
}

// TestExecCommandOutputWithTimeout checks output is returned for a command that finishes in time.
func TestExecCommandOutputWithTimeout(t *testing.T) {
	output, err := ExecCommandOutputWithTimeout(5*time.Second, "echo", "quick")
	if err != nil {
		t.Fatalf("ExecCommandOutputWithTimeout failed: %v", err)
	}
	if !strings.Contains(output, "quick") {
		t.Errorf("Expected 'quick' in output, got: %q", output)
	}
}

// TestExecCommandOutputWithTimeoutKillsSlowCommand checks a command is stopped at its timeout even when a child holds the output pipe.
func TestExecCommandOutputWithTimeoutKillsSlowCommand(t *testing.T) {
	// A shell whose child keeps the output pipe open: without WaitDelay the
	// call would block until the child's 30 s sleep ends.
	start := time.Now()
	_, err := ExecCommandOutputWithTimeout(100*time.Millisecond, "sh", "-c", "sleep 30; echo done")
	if err == nil {
		t.Fatal("Expected an error for a command that exceeds its timeout")
	}
	if elapsed := time.Since(start); elapsed > 20*time.Second {
		t.Errorf("call returned after %v, want well under the 30 s sleep", elapsed)
	}
}

func TestExecCommandBackground(t *testing.T) {
	t.Run("success returns positive pid and nil completion error", func(t *testing.T) {
		pid, done, err := ExecCommandBackground("/bin/sh", "-c", "exit 0")
		if err != nil {
			t.Fatalf("ExecCommandBackground unexpected error: %v", err)
		}
		if pid <= 0 {
			t.Fatalf("expected positive pid, got %d", pid)
		}
		select {
		case waitErr := <-done:
			if waitErr != nil {
				t.Fatalf("expected nil completion error, got %v", waitErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for background process")
		}
	})

	t.Run("non-zero exit reports error on done channel", func(t *testing.T) {
		pid, done, err := ExecCommandBackground("/bin/sh", "-c", "exit 4")
		if err != nil {
			t.Fatalf("ExecCommandBackground start error: %v", err)
		}
		if pid <= 0 {
			t.Fatalf("expected positive pid, got %d", pid)
		}
		select {
		case waitErr := <-done:
			if waitErr == nil {
				t.Fatal("expected non-nil wait error for exit 4")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for failing background process")
		}
	})

	t.Run("missing binary returns start error immediately", func(t *testing.T) {
		pid, done, err := ExecCommandBackground("/nonexistent-binary-uma-test")
		if err == nil {
			t.Fatal("expected start error for missing binary")
		}
		if pid != 0 || done != nil {
			t.Fatalf("expected pid=0 and done=nil on start error, got pid=%d done=%v", pid, done)
		}
	})
}
