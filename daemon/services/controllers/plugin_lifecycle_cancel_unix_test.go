//go:build darwin || linux

package controllers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
)

func waitPIDFile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for PID file %s", path)
	return 0
}

func assertProcessGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("process %d still alive after process-group termination", pid)
}

func TestPluginLifecycleCancelKillsUnixProcessGroupAndCleansOwnedFiles(t *testing.T) {
	f := newPluginLifecycleFixture(t)
	scanner, tmpDir, pluginsDir := newTestTempScanner(t)
	origScanner := pluginCheckTempScanner
	pluginCheckTempScanner = scanner
	t.Cleanup(func() { pluginCheckTempScanner = origScanner })

	ownedValidate := filepath.Join(tmpDir, "validate-plugin-lifecycle")
	siblingFile := filepath.Join(tmpDir, "validate-plugin-unrelated")
	if err := os.WriteFile(siblingFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = pluginsDir

	grandchildPIDFile := filepath.Join(t.TempDir(), "grandchild.pid")
	script := `p="$PROC/$$"; mkdir -p "$p/fd" &&
echo "$$ (plugin) S 1 $$ 0 0" > "$p/stat" &&
: > "$VALIDATE" && ln -s "$VALIDATE" "$p/fd/3";
sleep 30 &
echo $! > "$PIDFILE.tmp" && mv "$PIDFILE.tmp" "$PIDFILE"
echo "installing plugin..."
wait`

	t.Setenv("PROC", scanner.procRoot)
	t.Setenv("VALIDATE", ownedValidate)
	t.Setenv("PIDFILE", grandchildPIDFile)

	svc := NewPluginLifecycleService(PluginLifecycleOptions{
		Resolver:         &f.resolver,
		Slot:             make(chan struct{}, 1),
		LookupIP:         publicLookup,
		DownloadManifest: newTestManifestDownloader(t),
		Runner: func(ctx context.Context, onLine func(string, bool), _ string, _ ...string) error {
			return lib.ExecCommandStreamWithCancelHook(ctx, 4096, pluginLifecycleCancelInspect, onLine, "sh", "-c", script)
		},
	})
	t.Cleanup(svc.Close)

	op, err := svc.InstallPlugin(t.Context(), "https://example.com/slow-cancel.plg", false)
	if err != nil {
		t.Fatalf("InstallPlugin failed: %v", err)
	}

	grandchildPID := waitPIDFile(t, grandchildPIDFile)

	if _, err := svc.CancelOperation(op.ID); err != nil {
		t.Fatalf("CancelOperation failed: %v", err)
	}

	done := waitForOperationDone(t, svc, op.ID)
	if done.Status != dto.PluginOperationStatusCancelled {
		t.Fatalf("status = %q, want cancelled (err=%q)", done.Status, done.Error)
	}

	assertProcessGone(t, grandchildPID)
	if exists(ownedValidate) {
		t.Fatal("cancelled lifecycle command left owned temp file behind")
	}
	if !exists(siblingFile) {
		t.Fatal("cancellation removed unrelated sibling file")
	}
}

func TestPluginLifecycleTimeoutKillsUnixProcessGroup(t *testing.T) {
	f := newPluginLifecycleFixture(t)
	grandchildPIDFile := filepath.Join(t.TempDir(), "timeout-grandchild.pid")
	script := `sleep 30 & echo $! > "$1.tmp" && mv "$1.tmp" "$1"; echo "hanging..."; wait`

	svc := NewPluginLifecycleService(PluginLifecycleOptions{
		Resolver:         &f.resolver,
		Slot:             make(chan struct{}, 1),
		LookupIP:         publicLookup,
		DownloadManifest: newTestManifestDownloader(t),
		CommandTimeout:   400 * time.Millisecond,
		Runner: func(ctx context.Context, onLine func(string, bool), _ string, _ ...string) error {
			return lib.ExecCommandStreamWithCancelHook(ctx, 4096, nil, onLine, "sh", "-c", script, "fixture", grandchildPIDFile)
		},
	})
	t.Cleanup(svc.Close)

	op, err := svc.InstallPlugin(t.Context(), "https://example.com/slow-timeout.plg", false)
	if err != nil {
		t.Fatalf("InstallPlugin failed: %v", err)
	}

	grandchildPID := waitPIDFile(t, grandchildPIDFile)

	done := waitForOperationDone(t, svc, op.ID)
	if done.Status != dto.PluginOperationStatusFailed {
		t.Fatalf("status = %q, want failed", done.Status)
	}
	if !strings.Contains(strings.ToLower(done.Error), "timed out") {
		t.Fatalf("error = %q, want timeout message", done.Error)
	}

	assertProcessGone(t, grandchildPID)
}
