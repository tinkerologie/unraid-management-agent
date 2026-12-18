//go:build darwin || linux

package lib

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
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
