//go:build darwin || linux

package controllers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// fakeProcCheck makes the native check a shell script that publishes its own
// process in a fake /proc (holding a validation file open and naming a manifest
// file on its command line), then hangs like a slow archive download.
const fakeProcCheck = `p="$PROC/$$"; mkdir -p "$p/fd" &&
echo "$$ (php) S 1 $$ 0 0" > "$p/stat" &&
printf 'wget\0-O\0%s\0' "$MANIFEST" > "$p/cmdline" &&
: > "$VALIDATE" && : > "$MANIFEST" && ln -s "$VALIDATE" "$p/fd/3" &&
: > "$READY"; sleep 30`

type cancelFixture struct {
	validate, manifest, sibling, plg, invalid, ready string
}

func newCancelFixture(t *testing.T) cancelFixture {
	t.Helper()
	scanner, tmpDir, plugins := newTestTempScanner(t)
	original := pluginCheckTempScanner
	pluginCheckTempScanner = scanner
	t.Cleanup(func() { pluginCheckTempScanner = original })
	f := cancelFixture{
		validate: filepath.Join(tmpDir, "validate-plugin-owned"),
		manifest: filepath.Join(plugins, "plugin-manifest-owned"),
		sibling:  filepath.Join(tmpDir, "validate-plugin-native-plugincheck"),
		plg:      filepath.Join(plugins, "slow.plg"),
		invalid:  filepath.Join(plugins, "slow.plg.invalid"),
		ready:    filepath.Join(t.TempDir(), "ready"),
	}
	for _, path := range []string{f.sibling, f.plg, f.invalid} {
		touch(t, path)
	}
	t.Setenv("PROC", scanner.procRoot)
	t.Setenv("VALIDATE", f.validate)
	t.Setenv("MANIFEST", f.manifest)
	t.Setenv("READY", f.ready)

	originalExec := pluginCheckExec
	t.Cleanup(func() { pluginCheckExec = originalExec })
	pluginCheckExec = func(ctx context.Context, _ string, args ...string) (string, error) {
		if args[1] != "slow.plg" {
			return "", nil
		}
		return runPluginCheck(ctx, "sh", "-c", fakeProcCheck)
	}
	return f
}

// waitReady reports whether the fake check started; safe off the test goroutine.
func waitReady(path string) bool {
	deadline := time.Now().Add(5 * time.Second)
	for !exists(path) {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
	return true
}

func (f cancelFixture) assertCleaned(t *testing.T) {
	t.Helper()
	if exists(f.validate) || exists(f.manifest) {
		t.Fatal("cancelled check left owned temp files behind")
	}
	for _, path := range []string{f.sibling, f.plg, f.invalid} {
		if !exists(path) {
			t.Fatalf("cancellation removed unowned file %s", path)
		}
	}
}

func TestTargetTimeoutRemovesOwnedCheckFiles(t *testing.T) {
	f := newCancelFixture(t)
	err := refreshPluginTargets(t.Context(), checkTargets("slow.plg", "healthy.plg"), time.Second, false, time.Now())
	if err != nil {
		t.Fatalf("healthy target should keep the refresh successful: %v", err)
	}
	f.assertCleaned(t)
	if _, cooled := pluginCheckCooldowns["slow.plg"]; cooled {
		t.Fatal("timed-out target entered cooldown")
	}
}

func TestSharedBudgetExpiryRemovesOwnedCheckFiles(t *testing.T) {
	f := newCancelFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		if !waitReady(f.ready) {
			t.Error("fake check did not start")
		}
		cancel()
	}()
	err := refreshPluginTargets(ctx, checkTargets("slow.plg", "never.plg"), time.Minute, false, time.Now())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected budget cancellation, got %v", err)
	}
	f.assertCleaned(t)
}

func TestSuccessfulCheckKeepsFiles(t *testing.T) {
	f := newCancelFixture(t)
	touch(t, f.validate)
	if _, err := runPluginCheck(t.Context(), "true"); err != nil {
		t.Fatal(err)
	}
	if !exists(f.validate) {
		t.Fatal("completed check must not clean up")
	}
	_ = os.Remove(f.validate)
}
