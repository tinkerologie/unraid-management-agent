package controllers

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/plugininventory"
)

type pluginLifecycleFixture struct {
	root         string
	runtimeDir   string
	bootDir      string
	candidateDir string
	versionPath  string
	resolver     plugininventory.Resolver
}

func newPluginLifecycleFixture(t *testing.T) *pluginLifecycleFixture {
	t.Helper()
	root := t.TempDir()
	f := &pluginLifecycleFixture{
		root:         root,
		runtimeDir:   filepath.Join(root, "runtime"),
		bootDir:      filepath.Join(root, "boot"),
		candidateDir: filepath.Join(root, "candidates"),
		versionPath:  filepath.Join(root, "unraid-version"),
	}
	for _, dir := range []string{f.runtimeDir, f.bootDir, f.candidateDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(f.versionPath, []byte("version=\"7.4.0\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.resolver = plugininventory.NewResolver()
	f.resolver.RuntimeDir = f.runtimeDir
	f.resolver.CandidateDir = f.candidateDir
	f.resolver.OSVersionPath = f.versionPath
	return f
}

func (f *pluginLifecycleFixture) addInstalled(t *testing.T, filename, name, version, pluginURL string) {
	t.Helper()
	manifestPath := filepath.Join(f.bootDir, filename)
	manifest := fmt.Sprintf(`<PLUGIN name=%q version=%q pluginURL=%q/>`, name, version, pluginURL)
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(f.runtimeDir, filename)
	_ = os.Remove(linkPath)
	if err := os.Symlink(manifestPath, linkPath); err != nil {
		t.Fatal(err)
	}
}

func (f *pluginLifecycleFixture) addCandidate(t *testing.T, filename, version, minOS string) {
	t.Helper()
	manifest := fmt.Sprintf(`<PLUGIN version=%q min=%q/>`, version, minOS)
	if err := os.WriteFile(filepath.Join(f.candidateDir, filename), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
}

func publicLookup(_ context.Context, _ string) ([]net.IP, error) {
	return []net.IP{net.ParseIP("93.184.216.34")}, nil
}

func waitForOperationDone(t *testing.T, svc *PluginLifecycleService, id string) dto.PluginOperation {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		op, err := svc.GetOperation(id)
		if err != nil {
			t.Fatalf("GetOperation(%q) failed: %v", id, err)
		}
		if op.Status != dto.PluginOperationStatusRunning {
			return op
		}
		time.Sleep(5 * time.Millisecond)
	}
	op, _ := svc.GetOperation(id)
	t.Fatalf("operation %q did not complete in time; last status=%q", id, op.Status)
	return dto.PluginOperation{}
}

func TestPluginLifecycleInstallSucceedsAndRefreshesInventory(t *testing.T) {
	f := newPluginLifecycleFixture(t)
	hub := domain.NewEventBus(32)
	opCh := hub.Sub(constants.TopicPluginOperationUpdate.Name)
	updatesCh := hub.Sub(constants.TopicPluginUpdatesUpdate.Name)
	t.Cleanup(func() {
		hub.Unsub(opCh)
		hub.Unsub(updatesCh)
	})

	// Seed a stale cooldown entry to prove install clears it on completion.
	pluginCheckCooldownsMu.Lock()
	pluginCheckCooldowns["sample.plg"] = pluginCooldown{version: "1.0", checkedAt: time.Now()}
	pluginCheckCooldownsMu.Unlock()

	var capturedCmd string
	var capturedArgs []string
	svc := NewPluginLifecycleService(PluginLifecycleOptions{
		Resolver: &f.resolver,
		Hub:      hub,
		Slot:     make(chan struct{}, 1),
		LookupIP: publicLookup,
		Runner: func(_ context.Context, onLine func(string, bool), command string, args ...string) error {
			capturedCmd = command
			capturedArgs = append([]string(nil), args...)
			onLine("downloading sample.plg", false)
			onLine("installed sample.plg", false)
			// Simulate the plugin installing itself with an available candidate update.
			f.addInstalled(t, "sample.plg", "sample", "2026.01.01", "https://example.com/sample.plg")
			f.addCandidate(t, "sample.plg", "2026.02.01", "7.0.0")
			return nil
		},
	})
	t.Cleanup(svc.Close)

	op, err := svc.InstallPlugin(t.Context(), "https://example.com/sample.plg", false)
	if err != nil {
		t.Fatalf("InstallPlugin failed: %v", err)
	}
	if op.ID == "" || op.Action != dto.PluginOperationActionInstall || op.Status != dto.PluginOperationStatusRunning {
		t.Fatalf("unexpected initial op: %+v", op)
	}

	done := waitForOperationDone(t, svc, op.ID)
	if done.Status != dto.PluginOperationStatusSucceeded {
		t.Fatalf("status = %q, want succeeded (error=%q)", done.Status, done.Error)
	}
	if done.CompletedAt == nil {
		t.Fatal("CompletedAt should be set on terminal operation")
	}
	if capturedCmd != constants.PluginBin || !slices.Equal(capturedArgs, []string{"install", "https://example.com/sample.plg"}) {
		t.Fatalf("invoked %q %v, want %q [install https://example.com/sample.plg]", capturedCmd, capturedArgs, constants.PluginBin)
	}
	if !slices.Equal(done.Output, []string{"downloading sample.plg", "installed sample.plg"}) {
		t.Fatalf("output = %v", done.Output)
	}

	// Verify cooldown cleared.
	pluginCheckCooldownsMu.Lock()
	_, stillCooled := pluginCheckCooldowns["sample.plg"]
	pluginCheckCooldownsMu.Unlock()
	if stillCooled {
		t.Fatal("expected install completion to clear plugin check cooldown for sample.plg")
	}

	// Verify TopicPluginUpdatesUpdate refreshed.
	select {
	case msg := <-updatesCh:
		list, ok := msg.(*dto.PluginList)
		if !ok || list.UpdatesAvailable != 1 || len(list.Plugins) != 1 || list.Plugins[0].Name != "sample" {
			t.Fatalf("unexpected refreshed plugin updates event: %#v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for TopicPluginUpdatesUpdate refresh")
	}

	// Verify TopicPluginOperationUpdate received terminal event.
	sawTerminal := false
	timeout := time.After(2 * time.Second)
	for !sawTerminal {
		select {
		case msg := <-opCh:
			ev, ok := msg.(*dto.PluginOperation)
			if ok && ev.ID == op.ID && ev.Status == dto.PluginOperationStatusSucceeded {
				sawTerminal = true
			}
		case <-timeout:
			t.Fatal("timed out waiting for terminal TopicPluginOperationUpdate")
		}
	}
}

func TestPluginLifecycleInstallConflictAndForcedAndProtected(t *testing.T) {
	f := newPluginLifecycleFixture(t)
	f.addInstalled(t, "existing.plg", "existing", "2026.01.01", "https://example.com/existing.plg")

	var capturedArgs []string
	svc := NewPluginLifecycleService(PluginLifecycleOptions{
		Resolver: &f.resolver,
		Slot:     make(chan struct{}, 1),
		LookupIP: publicLookup,
		Runner: func(_ context.Context, _ func(string, bool), _ string, args ...string) error {
			capturedArgs = append([]string(nil), args...)
			return nil
		},
	})
	t.Cleanup(svc.Close)

	// Already installed without forced:true -> ErrPluginAlreadyInstalled.
	if _, err := svc.InstallPlugin(t.Context(), "https://example.com/existing.plg", false); !errors.Is(err, ErrPluginAlreadyInstalled) {
		t.Fatalf("expected ErrPluginAlreadyInstalled, got %v", err)
	}

	// Protected plugins rejected even with forced:true.
	for _, protectedURL := range []string{
		"https://example.com/unraid-management-agent.plg",
		"https://example.com/UNRAID-MANAGEMENT-AGENT.PLG",
		"https://example.com/unRAIDServer.plg",
		"https://example.com/dynamix.plg",
	} {
		if _, err := svc.InstallPlugin(t.Context(), protectedURL, true); !errors.Is(err, ErrProtectedPlugin) {
			t.Fatalf("InstallPlugin(%q, forced=true) err = %v, want ErrProtectedPlugin", protectedURL, err)
		}
	}

	// Forced install on non-protected already-installed plugin succeeds and passes "forced".
	op, err := svc.InstallPlugin(t.Context(), "https://example.com/existing.plg", true)
	if err != nil {
		t.Fatalf("forced install failed: %v", err)
	}
	done := waitForOperationDone(t, svc, op.ID)
	if done.Status != dto.PluginOperationStatusSucceeded {
		t.Fatalf("status = %q, want succeeded", done.Status)
	}
	if !slices.Equal(capturedArgs, []string{"install", "https://example.com/existing.plg", "forced"}) {
		t.Fatalf("args = %v, want [install https://example.com/existing.plg forced]", capturedArgs)
	}
}

func TestPluginLifecycleInstallRejectsDNSRebinding(t *testing.T) {
	f := newPluginLifecycleFixture(t)
	svc := NewPluginLifecycleService(PluginLifecycleOptions{
		Resolver: &f.resolver,
		Slot:     make(chan struct{}, 1),
		LookupIP: func(_ context.Context, _ string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("169.254.169.254")}, nil
		},
		Runner: func(_ context.Context, _ func(string, bool), _ string, _ ...string) error {
			t.Error("runner should never be invoked for blocked SSRF URL")
			return nil
		},
	})
	t.Cleanup(svc.Close)

	if _, err := svc.InstallPlugin(t.Context(), "https://rebind.example.com/evil.plg", false); !errors.Is(err, ErrInvalidPluginURL) {
		t.Fatalf("expected ErrInvalidPluginURL, got %v", err)
	}
}

func TestPluginLifecycleRejectsConcurrentMutationWithActiveID(t *testing.T) {
	f := newPluginLifecycleFixture(t)
	started := make(chan struct{})
	release := make(chan struct{})
	svc := NewPluginLifecycleService(PluginLifecycleOptions{
		Resolver: &f.resolver,
		Slot:     make(chan struct{}, 1),
		LookupIP: publicLookup,
		Runner: func(ctx context.Context, _ func(string, bool), _ string, _ ...string) error {
			close(started)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
	t.Cleanup(svc.Close)

	first, err := svc.InstallPlugin(t.Context(), "https://example.com/one.plg", false)
	if err != nil {
		t.Fatalf("first install failed: %v", err)
	}
	<-started

	_, err = svc.InstallPlugin(t.Context(), "https://example.com/two.plg", false)
	var conflict *OperationInProgressError
	if !errors.As(err, &conflict) {
		t.Fatalf("expected OperationInProgressError, got %v", err)
	}
	if conflict.ActiveOperationID != first.ID {
		t.Fatalf("conflict ActiveOperationID = %q, want %q", conflict.ActiveOperationID, first.ID)
	}

	close(release)
	done := waitForOperationDone(t, svc, first.ID)
	if done.Status != dto.PluginOperationStatusSucceeded {
		t.Fatalf("first op status = %q, want succeeded", done.Status)
	}
}

func TestPluginLifecycleSerializesWithSharedSlotAndCancelsWhileWaiting(t *testing.T) {
	f := newPluginLifecycleFixture(t)
	sharedSlot := make(chan struct{}, 1)
	// Hold the slot as if a plugin update check is in progress.
	sharedSlot <- struct{}{}

	var runnerCalled atomic.Bool
	svc := NewPluginLifecycleService(PluginLifecycleOptions{
		Resolver: &f.resolver,
		Slot:     sharedSlot,
		LookupIP: publicLookup,
		Runner: func(_ context.Context, _ func(string, bool), _ string, _ ...string) error {
			runnerCalled.Store(true)
			return nil
		},
	})
	t.Cleanup(svc.Close)

	op, err := svc.InstallPlugin(t.Context(), "https://example.com/queued.plg", false)
	if err != nil {
		t.Fatalf("InstallPlugin failed: %v", err)
	}

	time.Sleep(30 * time.Millisecond)
	if runnerCalled.Load() {
		t.Fatal("mutation ran while shared pluginCheckSlot was still held")
	}

	// Cancel while blocked waiting for slot.
	if _, err := svc.CancelOperation(op.ID); err != nil {
		t.Fatalf("CancelOperation failed: %v", err)
	}
	done := waitForOperationDone(t, svc, op.ID)
	if done.Status != dto.PluginOperationStatusCancelled {
		t.Fatalf("status = %q, want cancelled", done.Status)
	}
	if runnerCalled.Load() {
		t.Fatal("cancelled operation should not have invoked runner")
	}

	// Release slot and confirm a subsequent install proceeds cleanly.
	<-sharedSlot
	op2, err := svc.InstallPlugin(t.Context(), "https://example.com/queued.plg", false)
	if err != nil {
		t.Fatalf("second InstallPlugin failed: %v", err)
	}
	done2 := waitForOperationDone(t, svc, op2.ID)
	if done2.Status != dto.PluginOperationStatusSucceeded || !runnerCalled.Load() {
		t.Fatalf("second op = %+v, runnerCalled=%v", done2, runnerCalled.Load())
	}
}

func TestPluginLifecycleBoundsOutputAndRetentionAndTTL(t *testing.T) {
	f := newPluginLifecycleFixture(t)
	var mu sync.Mutex
	currentTime := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	now := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return currentTime
	}
	advance := func(d time.Duration) {
		mu.Lock()
		currentTime = currentTime.Add(d)
		mu.Unlock()
	}

	svc := NewPluginLifecycleService(PluginLifecycleOptions{
		Resolver:       &f.resolver,
		Slot:           make(chan struct{}, 1),
		LookupIP:       publicLookup,
		Now:            now,
		MaxOutputLines: 5,
		MaxLineBytes:   16,
		MaxCompleted:   3,
		CompletedTTL:   time.Hour,
		Runner: func(_ context.Context, onLine func(string, bool), _ string, args ...string) error {
			if strings.HasSuffix(args[1], "noisy.plg") {
				for i := range 8 {
					onLine(fmt.Sprintf("line-%d-%s", i, strings.Repeat("a", 30)), false)
				}
			}
			return nil
		},
	})
	t.Cleanup(svc.Close)

	// 1. Verify bounded output lines & line bytes.
	noisy, err := svc.InstallPlugin(t.Context(), "https://example.com/noisy.plg", false)
	if err != nil {
		t.Fatal(err)
	}
	doneNoisy := waitForOperationDone(t, svc, noisy.ID)
	if len(doneNoisy.Output) != 5 {
		t.Fatalf("output len = %d, want 5", len(doneNoisy.Output))
	}
	if !doneNoisy.OutputTruncated {
		t.Fatal("expected OutputTruncated = true")
	}
	for i, line := range doneNoisy.Output {
		if len(line) > 16 {
			t.Fatalf("line[%d] len = %d, want <= 16", i, len(line))
		}
	}

	// 2. Verify max completed count (3) evicts oldest completed ops.
	ids := []string{noisy.ID}
	for i := range 4 {
		advance(time.Minute)
		op, err := svc.InstallPlugin(t.Context(), fmt.Sprintf("https://example.com/p%d.plg", i), false)
		if err != nil {
			t.Fatal(err)
		}
		waitForOperationDone(t, svc, op.ID)
		ids = append(ids, op.ID)
	}

	list := svc.ListOperations()
	if list.TotalCount != 3 || len(list.Operations) != 3 {
		t.Fatalf("retained ops = %d, want 3", list.TotalCount)
	}
	// Oldest two (ids[0], ids[1]) must be evicted.
	if _, err := svc.GetOperation(ids[0]); !errors.Is(err, ErrOperationNotFound) {
		t.Fatalf("expected oldest op to be evicted, got err=%v", err)
	}
	// Newest op must be first in ListOperations.
	if list.Operations[0].ID != ids[len(ids)-1] {
		t.Fatalf("first listed op = %q, want newest %q", list.Operations[0].ID, ids[len(ids)-1])
	}

	// Cancel on already-completed op returns ErrOperationNotRunning.
	if _, err := svc.CancelOperation(ids[len(ids)-1]); !errors.Is(err, ErrOperationNotRunning) {
		t.Fatalf("CancelOperation on completed op err = %v, want ErrOperationNotRunning", err)
	}

	// 3. Verify 1-hour TTL eviction.
	advance(61 * time.Minute)
	expiredList := svc.ListOperations()
	if expiredList.TotalCount != 0 {
		t.Fatalf("expected all completed ops to expire after TTL, got %d", expiredList.TotalCount)
	}
	if _, err := svc.GetOperation(ids[len(ids)-1]); !errors.Is(err, ErrOperationNotFound) {
		t.Fatalf("expected expired op to return ErrOperationNotFound, got %v", err)
	}
}
