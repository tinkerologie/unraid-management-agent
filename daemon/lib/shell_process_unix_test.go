//go:build darwin || linux

package lib

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestCanceledCommandClosesDescendantOutputPipe(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ready := filepath.Join(t.TempDir(), "started")
	result := make(chan error, 1)
	go func() {
		_, err := ExecCommandOutputWithContext(ctx, "sh", "-c", `sleep 30 & : > "$1"; wait`, "fixture", ready)
		result <- err
	}()

	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("command did not start its child")
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("canceled command succeeded")
		}
	case <-time.After(950 * time.Millisecond):
		t.Fatal("descendant still held the canceled command's output pipe")
	}
}

func TestCancelHookInspectsFrozenGroupBeforeKillAndCleansUpAfterExit(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pidFile := filepath.Join(t.TempDir(), "pid")
	var hookPgid int
	var hookState string
	var cleanups int
	result := make(chan error, 1)
	go func() {
		_, err := ExecCommandOutputWithCancelHook(ctx, func(pgid int) func() {
			hookPgid = pgid
			out, _ := exec.Command("ps", "-o", "state=", "-p", strconv.Itoa(pgid)).Output()
			hookState = strings.TrimSpace(string(out))
			return func() { cleanups++ }
		}, "sh", "-c", `echo $$ > "$1.tmp" && mv "$1.tmp" "$1"; sleep 30 & wait`, "fixture", pidFile)
		result <- err
	}()

	var leader int
	deadline := time.Now().Add(3 * time.Second)
	for leader == 0 {
		if data, err := os.ReadFile(pidFile); err == nil {
			leader, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		}
		if time.Now().After(deadline) {
			t.Fatal("command did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("canceled command did not return")
	}
	if hookPgid != leader {
		t.Fatalf("hook pgid = %d, want leader %d", hookPgid, leader)
	}
	if !strings.HasPrefix(hookState, "T") {
		t.Fatalf("process group was not stopped during inspection: state %q", hookState)
	}
	if cleanups != 1 {
		t.Fatalf("cleanup ran %d times", cleanups)
	}
}

func TestCancelHookNotCalledOnCompletion(t *testing.T) {
	called := false
	out, err := ExecCommandOutputWithCancelHook(t.Context(), func(int) func() {
		called = true
		return nil
	}, "sh", "-c", "echo ok")
	if err != nil || strings.TrimSpace(out) != "ok" || called {
		t.Fatalf("out=%q err=%v called=%v", out, err, called)
	}
	if _, err := ExecCommandOutputWithCancelHook(t.Context(), nil, "sh", "-c", "exit 3"); err == nil {
		t.Fatal("expected failure for non-zero exit")
	}
}

func TestCancelHookWithNilCleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := ExecCommandOutputWithCancelHook(ctx, func(int) func() { return nil }, "sleep", "30"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline error, got %v", err)
	}
}

func TestExecCommandStreamWithCancelHookBoundsHugeLines(t *testing.T) {
	var mu sync.Mutex
	var lines []string
	var truncatedFlags []bool

	// Emit a normal line, an oversized 20KB line, and a trailing stderr line.
	script := `printf 'first\n'; head -c 20000 /dev/zero | tr '\0' 'x'; printf '\nlast-err\n' >&2`
	err := ExecCommandStreamWithCancelHook(
		t.Context(),
		64,
		nil,
		func(line string, truncated bool) {
			mu.Lock()
			lines = append(lines, line)
			truncatedFlags = append(truncatedFlags, truncated)
			mu.Unlock()
		},
		"sh", "-c", script,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(lines) != 3 {
		t.Fatalf("got %d lines (%v), want 3", len(lines), lines)
	}
	if lines[0] != "first" || truncatedFlags[0] {
		t.Fatalf("line 0 = (%q, %v), want (first, false)", lines[0], truncatedFlags[0])
	}
	if len(lines[1]) != 64 || !truncatedFlags[1] || strings.Trim(lines[1], "x") != "" {
		t.Fatalf("line 1 len=%d truncated=%v, want len=64 truncated=true", len(lines[1]), truncatedFlags[1])
	}
	if lines[2] != "last-err" || truncatedFlags[2] {
		t.Fatalf("line 2 = (%q, %v), want (last-err, false)", lines[2], truncatedFlags[2])
	}
}

func TestExecCommandStreamWithCancelHookSplitsCarriageReturns(t *testing.T) {
	var lines []string
	// The plugin CLI ends each download tick with CR and the last one with CR then LF.
	script := `printf 'plugin: downloading: a.txz ...\r'; printf 'plugin: downloading: a.txz ... 50%%\r'; ` +
		`printf 'plugin: downloading: a.txz ... done\r'; sleep 0.1; printf '\n'; printf 'crlf\r\n\nlast'`
	err := ExecCommandStreamWithCancelHook(t.Context(), 4096, nil, func(line string, truncated bool) {
		if truncated {
			t.Errorf("line %q reported as truncated", line)
		}
		lines = append(lines, line)
	}, "sh", "-c", script)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"plugin: downloading: a.txz ...", "plugin: downloading: a.txz ... 50%", "plugin: downloading: a.txz ... done", "crlf", "", "last",
	}
	if !slices.Equal(lines, want) {
		t.Fatalf("lines = %q, want %q", lines, want)
	}
}

func TestExecCommandStreamWithCancelHookKillsGrandchildGroupOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	childPIDFile := filepath.Join(t.TempDir(), "child.pid")
	var cleanups int
	errCh := make(chan error, 1)

	go func() {
		errCh <- ExecCommandStreamWithCancelHook(
			ctx,
			4096,
			func(int) func() {
				return func() { cleanups++ }
			},
			func(string, bool) {},
			"sh", "-c", `sleep 30 & echo $! > "$1.tmp" && mv "$1.tmp" "$1"; echo started; wait`,
			"fixture", childPIDFile,
		)
	}()

	var childPID int
	deadline := time.Now().Add(3 * time.Second)
	for childPID == 0 {
		if data, err := os.ReadFile(childPIDFile); err == nil {
			childPID, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		}
		if time.Now().After(deadline) {
			t.Fatal("grandchild process did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled streaming command did not return")
	}
	if cleanups != 1 {
		t.Fatalf("cleanup ran %d times, want 1", cleanups)
	}

	// Verify grandchild process is gone.
	checkDeadline := time.Now().Add(2 * time.Second)
	for {
		err := syscall.Kill(childPID, 0)
		if errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(checkDeadline) {
			t.Fatalf("grandchild PID %d still alive after cancel (err=%v)", childPID, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
