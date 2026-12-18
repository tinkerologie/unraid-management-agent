package controllers

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// The check script mirrors the native validator: the group leader holds
// validate-plugin-* open, and a child shell names plugin-manifest-* on its
// command line. Paths travel via the environment, which is not scanned, so the
// leader's own command line does not reveal them.
const realProcCheck = `exec 3>"$VALIDATE"
: > "$MANIFEST"
sh -c "touch '$READY'; sleep 30; : $MANIFEST $PLG" &
wait`

func TestLinuxCancelledCheckGroupLeavesNoOwnedTempFiles(t *testing.T) {
	base := t.TempDir()
	tmpDir := filepath.Join(base, "tmp")
	plugins := filepath.Join(tmpDir, "plugins")
	if err := os.MkdirAll(plugins, 0o750); err != nil {
		t.Fatal(err)
	}
	original := pluginCheckTempScanner
	pluginCheckTempScanner = pluginTempScanner{procRoot: "/proc", allowed: []pluginTempDir{
		{dir: tmpDir, prefix: "validate-plugin-"},
		{dir: plugins, prefix: "plugin-manifest-"},
	}}
	t.Cleanup(func() { pluginCheckTempScanner = original })

	validate := filepath.Join(tmpDir, "validate-plugin-owned")
	manifest := filepath.Join(plugins, "plugin-manifest-owned")
	plg := filepath.Join(plugins, "slow.plg")
	sibling := filepath.Join(tmpDir, "validate-plugin-sibling")
	ready := filepath.Join(base, "ready")
	touch(t, plg)

	// An unrelated process (like a concurrent native plugincheck) holds a
	// sibling temp file in the same directory.
	other := exec.Command("sh", "-c", `exec 3>"$1"; sleep 30`, "sh", sibling)
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Process.Kill(); _ = other.Wait() })

	t.Setenv("VALIDATE", validate)
	t.Setenv("MANIFEST", manifest)
	t.Setenv("PLG", plg)
	t.Setenv("READY", ready)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		if !waitReady(ready) {
			t.Error("check did not start")
		}
		cancel()
	}()
	if _, err := runPluginCheck(ctx, "sh", "-c", realProcCheck); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}

	if exists(validate) || exists(manifest) {
		t.Fatal("cancelled check group left owned temp files")
	}
	if !exists(sibling) || !exists(plg) {
		t.Fatal("cancellation removed files it did not own")
	}
	// The whole group, including the grandchild, must be gone.
	deadline := time.Now().Add(2 * time.Second)
	for groupHasLiveMembers(t, manifest) {
		if time.Now().After(deadline) {
			t.Fatal("check process group survived cancellation")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// groupHasLiveMembers reports whether any process still names the manifest on
// its command line (zombies have an empty cmdline).
func groupHasLiveMembers(t *testing.T, manifest string) bool {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		cmdline, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
		if err != nil || len(cmdline) == 0 {
			continue
		}
		if bytes.Contains(cmdline, []byte(manifest)) {
			return true
		}
	}
	return false
}
