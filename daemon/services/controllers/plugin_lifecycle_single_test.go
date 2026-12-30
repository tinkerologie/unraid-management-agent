package controllers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

func (f *pluginLifecycleFixture) addInvalidMarker(t *testing.T, targetFilename, version, summary string) {
	t.Helper()
	content := `{"version":"` + version + `","summary":"` + summary + `"}`
	if err := os.WriteFile(filepath.Join(f.candidateDir, targetFilename+".invalid"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPluginLifecycleUpdateResolvesTargetsAndRefreshesInventory(t *testing.T) {
	for _, query := range []string{
		"Sample Plugin",
		"sample-plugin.plg",
		"sample-plugin",
		"SAMPLE-PLUGIN",
	} {
		t.Run(query, func(t *testing.T) {
			f := newPluginLifecycleFixture(t)
			f.addInstalled(t, "sample-plugin.plg", "Sample Plugin", "2026.01.01", "https://example.com/sample-plugin.plg")
			f.addCandidate(t, "sample-plugin.plg", "2026.02.01", "7.0.0")

			hub := domain.NewEventBus(32)
			opCh := hub.Sub(constants.TopicPluginOperationUpdate.Name)
			updatesCh := hub.Sub(constants.TopicPluginUpdatesUpdate.Name)
			t.Cleanup(func() {
				hub.Unsub(opCh)
				hub.Unsub(updatesCh)
			})

			// Seed stale cooldown to confirm update completion clears it.
			pluginCheckCooldownsMu.Lock()
			pluginCheckCooldowns["sample-plugin.plg"] = pluginCooldown{version: "2026.01.01", checkedAt: time.Now()}
			pluginCheckCooldownsMu.Unlock()

			var capturedCmd string
			var capturedArgs []string
			svc := NewPluginLifecycleService(PluginLifecycleOptions{
				Resolver: &f.resolver,
				Hub:      hub,
				Slot:     make(chan struct{}, 1),
				Runner: func(_ context.Context, onLine func(string, bool), command string, args ...string) error {
					capturedCmd = command
					capturedArgs = append([]string(nil), args...)
					onLine("updating sample-plugin.plg", false)
					// Simulate installed version advancing to match candidate.
					f.addInstalled(t, "sample-plugin.plg", "Sample Plugin", "2026.02.01", "https://example.com/sample-plugin.plg")
					return nil
				},
			})
			t.Cleanup(svc.Close)

			op, err := svc.UpdatePlugin(t.Context(), query, false)
			if err != nil {
				t.Fatalf("UpdatePlugin(%q) failed: %v", query, err)
			}
			if op.Action != dto.PluginOperationActionUpdate || op.Target != "Sample Plugin" || op.Filename != "sample-plugin.plg" {
				t.Fatalf("unexpected initial op: %+v", op)
			}

			done := waitForOperationDone(t, svc, op.ID)
			if done.Status != dto.PluginOperationStatusSucceeded {
				t.Fatalf("status = %q, want succeeded (error=%q)", done.Status, done.Error)
			}
			if capturedCmd != constants.PluginBin || !slices.Equal(capturedArgs, []string{"update", "sample-plugin.plg"}) {
				t.Fatalf("invoked %q %v, want %q [update sample-plugin.plg]", capturedCmd, capturedArgs, constants.PluginBin)
			}

			pluginCheckCooldownsMu.Lock()
			_, stillCooled := pluginCheckCooldowns["sample-plugin.plg"]
			pluginCheckCooldownsMu.Unlock()
			if stillCooled {
				t.Fatal("expected update completion to clear plugin check cooldown")
			}

			select {
			case msg := <-updatesCh:
				list, ok := msg.(*dto.PluginList)
				if !ok || list.UpdatesAvailable != 0 {
					t.Fatalf("expected 0 updates remaining after update, got %#v", msg)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for TopicPluginUpdatesUpdate refresh")
			}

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
		})
	}
}

func TestPluginLifecycleUpdateValidationProtectedNotFoundAndForceGuard(t *testing.T) {
	f := newPluginLifecycleFixture(t)
	f.addInstalled(t, "incompat.plg", "incompat", "2026.01.01", "https://example.com/incompat.plg")
	f.addCandidate(t, "incompat.plg", "2026.02.01", "8.0.0") // OS is 7.4.0 -> update_incompatible

	f.addInstalled(t, "invalid.plg", "invalid", "2026.01.01", "https://example.com/invalid.plg")
	f.addCandidate(t, "invalid.plg", "2026.02.01", "7.0.0")
	f.addInvalidMarker(t, "invalid.plg", "2026.02.01", "archive checksum mismatch")

	// Also install an alias pointing to a protected manifest name to verify post-lookup defense in depth.
	f.addInstalled(t, "agent-alias.plg", "unraid-management-agent", "2026.01.01", "https://example.com/unraid-management-agent.plg")

	var ranArgs [][]string
	svc := NewPluginLifecycleService(PluginLifecycleOptions{
		Resolver: &f.resolver,
		Slot:     make(chan struct{}, 1),
		Runner: func(_ context.Context, _ func(string, bool), _ string, args ...string) error {
			ranArgs = append(ranArgs, append([]string(nil), args...))
			return nil
		},
	})
	t.Cleanup(svc.Close)

	// Invalid / path-traversal names -> ErrInvalidPluginName.
	for _, bad := range []string{"", "   ", "../etc/passwd", "foo/bar", `foo\bar`, "-flag", ".hidden", "bad..name", "bad;cmd", "bad\x00name"} {
		if _, err := svc.UpdatePlugin(t.Context(), bad, false); !errors.Is(err, ErrInvalidPluginName) {
			t.Fatalf("UpdatePlugin(%q) err = %v, want ErrInvalidPluginName", bad, err)
		}
	}

	// Protected plugins rejected BEFORE inventory lookup (even when not installed).
	for _, protected := range []string{
		"unraid-management-agent",
		"unraid-management-agent.plg",
		"UNRAID-MANAGEMENT-AGENT.PLG",
		"unRAIDServer",
		"unRAIDServer.plg",
		"unRAIDServer-",
		"unRAIDServer-.plg",
		"dynamix",
		"DYNAMIX.PLG",
		"agent-alias", // resolves to manifest name "unraid-management-agent"
	} {
		_, err := svc.UpdatePlugin(t.Context(), protected, true)
		if !errors.Is(err, ErrProtectedPlugin) {
			t.Fatalf("UpdatePlugin(%q, force=true) err = %v, want ErrProtectedPlugin", protected, err)
		}
		if !strings.Contains(err.Error(), "Plugin Manager") {
			t.Fatalf("expected error message to mention Plugin Manager, got %q", err.Error())
		}
	}

	// Unknown/uninstalled plugin -> ErrPluginNotFound.
	if _, err := svc.UpdatePlugin(t.Context(), "not-installed", false); !errors.Is(err, ErrPluginNotFound) {
		t.Fatalf("UpdatePlugin(not-installed) err = %v, want ErrPluginNotFound", err)
	}

	// Incompatible and validation_failed updates are blocked.
	if _, err := svc.UpdatePlugin(t.Context(), "incompat", false); !errors.Is(err, ErrPluginUpdateBlocked) {
		t.Fatalf("UpdatePlugin(incompat, false) err = %v, want ErrPluginUpdateBlocked", err)
	}
	if _, err := svc.UpdatePlugin(t.Context(), "invalid", false); !errors.Is(err, ErrPluginUpdateBlocked) {
		t.Fatalf("UpdatePlugin(invalid, false) err = %v, want ErrPluginUpdateBlocked", err)
	} else if !strings.Contains(err.Error(), "archive checksum mismatch") {
		t.Fatalf("expected validation message in error, got %q", err.Error())
	}

	// The plugin CLI always refuses an incompatible version, so force cannot override it.
	if _, err := svc.UpdatePlugin(t.Context(), "incompat", true); !errors.Is(err, ErrPluginUpdateBlocked) {
		t.Fatalf("UpdatePlugin(incompat, true) err = %v, want ErrPluginUpdateBlocked", err)
	}

	if len(ranArgs) != 0 {
		t.Fatalf("runner should not have been called for rejected updates, got %v", ranArgs)
	}

	// Force=true overrides the validation guard and passes only the validated link filename.
	op, err := svc.UpdatePlugin(t.Context(), "invalid", true)
	if err != nil {
		t.Fatalf("UpdatePlugin(invalid, force=true) failed: %v", err)
	}
	if !op.Forced {
		t.Fatal("expected op.Forced = true")
	}
	if done := waitForOperationDone(t, svc, op.ID); done.Status != dto.PluginOperationStatusSucceeded {
		t.Fatalf("status = %q, want succeeded", done.Status)
	}
	wantArgs := [][]string{{"update", "invalid.plg"}}
	if len(ranArgs) != 1 || !slices.Equal(ranArgs[0], wantArgs[0]) {
		t.Fatalf("ranArgs = %v, want %v", ranArgs, wantArgs)
	}
}

func TestPluginLifecycleRemoveResolvesTargetsAndRefreshesInventory(t *testing.T) {
	for _, query := range []string{
		"Removable Plugin",
		"removable-plugin.plg",
		"removable-plugin",
	} {
		t.Run(query, func(t *testing.T) {
			f := newPluginLifecycleFixture(t)
			f.addInstalled(t, "removable-plugin.plg", "Removable Plugin", "2026.01.01", "https://example.com/removable-plugin.plg")
			f.addCandidate(t, "removable-plugin.plg", "2026.02.01", "7.0.0")

			hub := domain.NewEventBus(32)
			opCh := hub.Sub(constants.TopicPluginOperationUpdate.Name)
			updatesCh := hub.Sub(constants.TopicPluginUpdatesUpdate.Name)
			t.Cleanup(func() {
				hub.Unsub(opCh)
				hub.Unsub(updatesCh)
			})

			pluginCheckCooldownsMu.Lock()
			pluginCheckCooldowns["removable-plugin.plg"] = pluginCooldown{version: "2026.01.01", checkedAt: time.Now()}
			pluginCheckCooldownsMu.Unlock()

			var capturedCmd string
			var capturedArgs []string
			svc := NewPluginLifecycleService(PluginLifecycleOptions{
				Resolver: &f.resolver,
				Hub:      hub,
				Slot:     make(chan struct{}, 1),
				Runner: func(_ context.Context, onLine func(string, bool), command string, args ...string) error {
					capturedCmd = command
					capturedArgs = append([]string(nil), args...)
					onLine("removing removable-plugin.plg", false)
					// Simulate runtime symlink removal on disk.
					_ = os.Remove(filepath.Join(f.runtimeDir, "removable-plugin.plg"))
					return nil
				},
			})
			t.Cleanup(svc.Close)

			op, err := svc.RemovePlugin(t.Context(), query)
			if err != nil {
				t.Fatalf("RemovePlugin(%q) failed: %v", query, err)
			}
			if op.Action != dto.PluginOperationActionRemove || op.Target != "Removable Plugin" || op.Filename != "removable-plugin.plg" {
				t.Fatalf("unexpected initial op: %+v", op)
			}

			done := waitForOperationDone(t, svc, op.ID)
			if done.Status != dto.PluginOperationStatusSucceeded {
				t.Fatalf("status = %q, want succeeded (error=%q)", done.Status, done.Error)
			}
			if capturedCmd != constants.PluginBin || !slices.Equal(capturedArgs, []string{"remove", "removable-plugin.plg"}) {
				t.Fatalf("invoked %q %v, want %q [remove removable-plugin.plg]", capturedCmd, capturedArgs, constants.PluginBin)
			}

			pluginCheckCooldownsMu.Lock()
			_, stillCooled := pluginCheckCooldowns["removable-plugin.plg"]
			pluginCheckCooldownsMu.Unlock()
			if stillCooled {
				t.Fatal("expected remove completion to clear plugin check cooldown")
			}

			select {
			case msg := <-updatesCh:
				list, ok := msg.(*dto.PluginList)
				if !ok || list.UpdatesAvailable != 0 {
					t.Fatalf("expected 0 updates after removal, got %#v", msg)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for TopicPluginUpdatesUpdate refresh")
			}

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
		})
	}
}

func TestPluginLifecycleRemoveProtectedInvalidNotFoundAndOutcomes(t *testing.T) {
	f := newPluginLifecycleFixture(t)
	f.addInstalled(t, "removable.plg", "removable", "2026.01.01", "https://example.com/removable.plg")
	// Manifest targeting a protected name through an alias symlink.
	f.addInstalled(t, "dynamix-alias.plg", "dynamix", "2026.01.01", "https://example.com/dynamix.plg")

	started := make(chan struct{})
	release := make(chan struct{})
	var mode string
	svc := NewPluginLifecycleService(PluginLifecycleOptions{
		Resolver:       &f.resolver,
		Slot:           make(chan struct{}, 1),
		CommandTimeout: 40 * time.Millisecond,
		Runner: func(ctx context.Context, _ func(string, bool), _ string, _ ...string) error {
			switch mode {
			case "block":
				close(started)
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			case "timeout":
				<-ctx.Done()
				return ctx.Err()
			case "fail":
				return errors.New("plugin script exited with status 1")
			default:
				return nil
			}
		},
	})
	t.Cleanup(svc.Close)

	for _, bad := range []string{"", "../etc", "a/b", "-v", "bad..plg"} {
		if _, err := svc.RemovePlugin(t.Context(), bad); !errors.Is(err, ErrInvalidPluginName) {
			t.Fatalf("RemovePlugin(%q) err = %v, want ErrInvalidPluginName", bad, err)
		}
	}

	for _, protected := range []string{
		"unraid-management-agent",
		"unraid-management-agent.plg",
		"unRAIDServer",
		"unRAIDServer-",
		"dynamix",
		"dynamix.plg",
		"dynamix-alias",
	} {
		if _, err := svc.RemovePlugin(t.Context(), protected); !errors.Is(err, ErrProtectedPlugin) {
			t.Fatalf("RemovePlugin(%q) err = %v, want ErrProtectedPlugin", protected, err)
		}
	}

	if _, err := svc.RemovePlugin(t.Context(), "does-not-exist"); !errors.Is(err, ErrPluginNotFound) {
		t.Fatalf("RemovePlugin(does-not-exist) err = %v, want ErrPluginNotFound", err)
	}

	// Command failure outcome.
	mode = "fail"
	failOp, err := svc.RemovePlugin(t.Context(), "removable")
	if err != nil {
		t.Fatal(err)
	}
	failDone := waitForOperationDone(t, svc, failOp.ID)
	if failDone.Status != dto.PluginOperationStatusFailed || !strings.Contains(failDone.Error, "exited with status 1") {
		t.Fatalf("failDone = %+v, want failed with script error", failDone)
	}

	// Timeout outcome.
	mode = "timeout"
	timeoutOp, err := svc.UpdatePlugin(t.Context(), "removable", false)
	if err != nil {
		t.Fatal(err)
	}
	timeoutDone := waitForOperationDone(t, svc, timeoutOp.ID)
	if timeoutDone.Status != dto.PluginOperationStatusFailed || !strings.Contains(timeoutDone.Error, "timed out") {
		t.Fatalf("timeoutDone = %+v, want failed with timeout message", timeoutDone)
	}

	// Concurrent mutation rejected with OperationInProgressError. A running remove
	// refuses cancellation and outlives the ordinary command timeout.
	mode = "block"
	blockOp, err := svc.RemovePlugin(t.Context(), "removable")
	if err != nil {
		t.Fatal(err)
	}
	<-started

	_, err = svc.UpdatePlugin(t.Context(), "removable", false)
	var inProgress *OperationInProgressError
	if !errors.As(err, &inProgress) || inProgress.ActiveOperationID != blockOp.ID {
		t.Fatalf("concurrent UpdatePlugin err = %v, want OperationInProgressError(%q)", err, blockOp.ID)
	}

	if _, err := svc.CancelOperation(blockOp.ID); !errors.Is(err, ErrOperationNotCancellable) {
		t.Fatalf("CancelOperation(running remove) err = %v, want ErrOperationNotCancellable", err)
	}
	time.Sleep(80 * time.Millisecond) // twice CommandTimeout
	if running, err := svc.GetOperation(blockOp.ID); err != nil || running.Status != dto.PluginOperationStatusRunning {
		t.Fatalf("remove after CommandTimeout = %+v, err=%v, want still running", running, err)
	}
	close(release)
	if done := waitForOperationDone(t, svc, blockOp.ID); done.Status != dto.PluginOperationStatusSucceeded {
		t.Fatalf("remove status = %q (err=%q), want succeeded", done.Status, done.Error)
	}
}

func TestPluginLifecycleWaitLetsRunningRemoveFinish(t *testing.T) {
	f := newPluginLifecycleFixture(t)
	f.addInstalled(t, "slow.plg", "slow", "2026.01.01", "https://example.com/slow.plg")
	started := make(chan struct{})
	release := make(chan struct{})
	svc := NewPluginLifecycleService(PluginLifecycleOptions{
		Resolver: &f.resolver,
		Slot:     make(chan struct{}, 1),
		Runner: func(ctx context.Context, _ func(string, bool), _ string, _ ...string) error {
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > constants.PluginRemoveTimeout {
				t.Errorf("remove deadline = %v (set=%v), want one within %v", deadline, ok, constants.PluginRemoveTimeout)
			}
			close(started)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
	op, err := svc.RemovePlugin(t.Context(), "slow")
	if err != nil {
		t.Fatal(err)
	}
	<-started

	svc.Close() // must not block: shutdown restores hardware state after it
	closed := make(chan struct{})
	go func() {
		svc.Wait()
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("Wait returned while the remove was still running")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-closed
	if done, err := svc.GetOperation(op.ID); err != nil || done.Status != dto.PluginOperationStatusSucceeded {
		t.Fatalf("remove = %+v, err=%v, want succeeded", done, err)
	}
}

func TestPluginLifecycleUpdateChecksFirstWhenNoNewerCandidateIsCached(t *testing.T) {
	checkThenUpdate := [][]string{{"check", "foo.plg"}, {"update", "foo.plg"}}
	tests := []struct {
		name       string
		cached     string // candidate version cached before the update; empty after a reboot
		published  string // version the check downloads; empty makes the check fail
		minOS      string
		force      bool
		wantArgs   [][]string
		wantStatus string
		wantText   string
	}{
		{"empty cache after reboot", "", "2026.02.01", "7.0.0", false, checkThenUpdate, dto.PluginOperationStatusSucceeded, "plugin: foo.plg updated"},
		{"cached candidate is not newer", "2026.01.01", "2026.02.01", "7.0.0", false, checkThenUpdate, dto.PluginOperationStatusSucceeded, "plugin: foo.plg updated"},
		{"newer candidate already cached", "2026.02.01", "2026.02.01", "7.0.0", false, checkThenUpdate[1:], dto.PluginOperationStatusSucceeded, "plugin: foo.plg updated"},
		{"already up to date", "", "2026.01.01", "7.0.0", false, checkThenUpdate[:1], dto.PluginOperationStatusSucceeded, "already up to date"},
		{"check finds an incompatible version", "", "2026.02.01", "9.0.0", true, checkThenUpdate[:1], dto.PluginOperationStatusFailed, "installed Unraid version"},
		{"check fails", "", "", "7.0.0", false, checkThenUpdate[:1], dto.PluginOperationStatusFailed, "exit status 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newPluginLifecycleFixture(t)
			f.addInstalled(t, "foo.plg", "foo", "2026.01.01", "https://example.com/foo.plg")
			if tt.cached != "" {
				f.addCandidate(t, "foo.plg", tt.cached, tt.minOS)
			}
			var ran [][]string
			svc := NewPluginLifecycleService(PluginLifecycleOptions{
				Resolver: &f.resolver,
				Slot:     make(chan struct{}, 1),
				// Mirrors the output and exit codes of Unraid 7.4.1's plugin script.
				Runner: func(_ context.Context, onLine func(string, bool), _ string, args ...string) error {
					ran = append(ran, slices.Clone(args))
					if args[0] == "check" {
						onLine("plugin: checking: foo.plg ...", false)
						if tt.published == "" {
							onLine("plugin: foo.plg download failure: Network failure", false)
							return errors.New("command failed: exit status 1")
						}
						f.addCandidate(t, "foo.plg", tt.published, tt.minOS)
						onLine(tt.published, false)
						return nil
					}
					onLine("plugin: updating: foo.plg", false)
					if _, err := os.Stat(filepath.Join(f.candidateDir, "foo.plg")); err != nil {
						onLine("plugin: /tmp/plugins/foo.plg does not exist, check for updates first", false)
						return errors.New("command failed: exit status 1")
					}
					if tt.cached == "2026.01.01" && len(ran) == 1 {
						onLine("Not reinstalling same version", false)
						return errors.New("command failed: exit status 1")
					}
					onLine("plugin: foo.plg updated", false)
					return nil
				},
			})
			t.Cleanup(svc.Close)

			op, err := svc.UpdatePlugin(t.Context(), "foo", tt.force)
			if err != nil {
				t.Fatal(err)
			}
			done := waitForOperationDone(t, svc, op.ID)
			if done.Status != tt.wantStatus {
				t.Fatalf("status = %q (err=%q), want %q", done.Status, done.Error, tt.wantStatus)
			}
			if text := strings.Join(done.Output, "\n") + done.Error; !strings.Contains(text, tt.wantText) {
				t.Fatalf("output and error = %q, want %q", text, tt.wantText)
			}
			if !slices.EqualFunc(ran, tt.wantArgs, slices.Equal[[]string]) {
				t.Fatalf("commands = %v, want %v", ran, tt.wantArgs)
			}
		})
	}
}

func TestPluginLifecycleUpdateAndRemoveRecheckEligibilityUnderSlot(t *testing.T) {
	t.Run("update refuses candidate that becomes validation_failed while waiting for slot", func(t *testing.T) {
		f := newPluginLifecycleFixture(t)
		f.addInstalled(t, "stale.plg", "stale", "2026.01.01", "https://example.com/stale.plg")
		f.addCandidate(t, "stale.plg", "2026.02.01", "7.0.0")

		sharedSlot := make(chan struct{}, 1)
		sharedSlot <- struct{}{}

		runnerCalled := false
		svc := NewPluginLifecycleService(PluginLifecycleOptions{
			Resolver: &f.resolver,
			Slot:     sharedSlot,
			Runner: func(_ context.Context, _ func(string, bool), _ string, _ ...string) error {
				runnerCalled = true
				return nil
			},
		})
		t.Cleanup(svc.Close)

		op, err := svc.UpdatePlugin(t.Context(), "stale", false)
		if err != nil {
			t.Fatalf("UpdatePlugin failed: %v", err)
		}

		// Candidate fails validation while slot is held.
		f.addInvalidMarker(t, "stale.plg", "2026.02.01", "bad digest")
		<-sharedSlot

		done := waitForOperationDone(t, svc, op.ID)
		if done.Status != dto.PluginOperationStatusFailed {
			t.Fatalf("status = %q, want failed", done.Status)
		}
		if !strings.Contains(done.Error, ErrPluginUpdateBlocked.Error()) || !strings.Contains(done.Error, "bad digest") {
			t.Fatalf("error = %q, want ErrPluginUpdateBlocked with validation message", done.Error)
		}
		if runnerCalled {
			t.Fatal("runner must not be called when candidate becomes validation_failed under slot")
		}
	})

	t.Run("update refuses candidate that becomes update_incompatible while waiting for slot", func(t *testing.T) {
		f := newPluginLifecycleFixture(t)
		f.addInstalled(t, "compat.plg", "compat", "2026.01.01", "https://example.com/compat.plg")
		f.addCandidate(t, "compat.plg", "2026.02.01", "7.0.0")

		sharedSlot := make(chan struct{}, 1)
		sharedSlot <- struct{}{}

		runnerCalled := false
		svc := NewPluginLifecycleService(PluginLifecycleOptions{
			Resolver: &f.resolver,
			Slot:     sharedSlot,
			Runner: func(_ context.Context, _ func(string, bool), _ string, _ ...string) error {
				runnerCalled = true
				return nil
			},
		})
		t.Cleanup(svc.Close)

		op, err := svc.UpdatePlugin(t.Context(), "compat", false)
		if err != nil {
			t.Fatalf("UpdatePlugin failed: %v", err)
		}

		// Candidate becomes incompatible while slot is held.
		f.addCandidate(t, "compat.plg", "2026.02.01", "9.0.0")
		<-sharedSlot

		done := waitForOperationDone(t, svc, op.ID)
		if done.Status != dto.PluginOperationStatusFailed {
			t.Fatalf("status = %q, want failed", done.Status)
		}
		if !strings.Contains(done.Error, ErrPluginUpdateBlocked.Error()) {
			t.Fatalf("error = %q, want ErrPluginUpdateBlocked", done.Error)
		}
		if runnerCalled {
			t.Fatal("runner must not be called when candidate becomes incompatible under slot")
		}
	})

	t.Run("remove fails cleanly when plugin is removed while waiting for slot", func(t *testing.T) {
		f := newPluginLifecycleFixture(t)
		f.addInstalled(t, "vanish.plg", "vanish", "2026.01.01", "https://example.com/vanish.plg")

		sharedSlot := make(chan struct{}, 1)
		sharedSlot <- struct{}{}

		runnerCalled := false
		svc := NewPluginLifecycleService(PluginLifecycleOptions{
			Resolver: &f.resolver,
			Slot:     sharedSlot,
			Runner: func(_ context.Context, _ func(string, bool), _ string, _ ...string) error {
				runnerCalled = true
				return nil
			},
		})
		t.Cleanup(svc.Close)

		op, err := svc.RemovePlugin(t.Context(), "vanish")
		if err != nil {
			t.Fatalf("RemovePlugin failed: %v", err)
		}

		// Remove runtime symlink while slot is held.
		if err := os.Remove(filepath.Join(f.runtimeDir, "vanish.plg")); err != nil {
			t.Fatal(err)
		}
		<-sharedSlot

		done := waitForOperationDone(t, svc, op.ID)
		if done.Status != dto.PluginOperationStatusFailed {
			t.Fatalf("status = %q, want failed", done.Status)
		}
		if !strings.Contains(done.Error, ErrPluginNotFound.Error()) {
			t.Fatalf("error = %q, want ErrPluginNotFound", done.Error)
		}
		if runnerCalled {
			t.Fatal("runner must not be called when plugin disappeared while waiting for slot")
		}
	})
}

func TestPluginLifecycleSingleRecheckPreservesExactRuntimeLink(t *testing.T) {
	f := newPluginLifecycleFixture(t)
	// alpha.plg has manifest name "zeta"; helper.plg has manifest name "alpha.plg".
	// Because inventory is sorted by manifest name ("alpha.plg" < "zeta"), a second
	// name-or-alias lookup on "alpha.plg" would mistakenly pick helper.plg instead of
	// re-verifying the exact runtime symlink alpha.plg.
	f.addInstalled(t, "alpha.plg", "zeta", "2026.01.01", "https://example.com/alpha.plg")
	f.addInstalled(t, "helper.plg", "alpha.plg", "2026.01.01", "https://example.com/helper.plg")
	f.addCandidate(t, "alpha.plg", "2026.02.01", "7.0.0")

	var commands [][]string
	svc := NewPluginLifecycleService(PluginLifecycleOptions{
		Resolver: &f.resolver,
		Slot:     make(chan struct{}, 1),
		Runner: func(_ context.Context, _ func(string, bool), _ string, args ...string) error {
			cp := make([]string, len(args))
			copy(cp, args)
			commands = append(commands, cp)
			return nil
		},
	})
	t.Cleanup(svc.Close)

	updateOp, err := svc.UpdatePlugin(t.Context(), "zeta", false)
	if err != nil {
		t.Fatalf("UpdatePlugin(zeta) failed: %v", err)
	}
	updateDone := waitForOperationDone(t, svc, updateOp.ID)
	if updateDone.Status != dto.PluginOperationStatusSucceeded {
		t.Fatalf("update status = %q (err=%q), want succeeded", updateDone.Status, updateDone.Error)
	}

	removeOp, err := svc.RemovePlugin(t.Context(), "zeta")
	if err != nil {
		t.Fatalf("RemovePlugin(zeta) failed: %v", err)
	}
	removeDone := waitForOperationDone(t, svc, removeOp.ID)
	if removeDone.Status != dto.PluginOperationStatusSucceeded {
		t.Fatalf("remove status = %q (err=%q), want succeeded", removeDone.Status, removeDone.Error)
	}

	if len(commands) != 2 {
		t.Fatalf("expected 2 commands, got %v", commands)
	}
	if len(commands[0]) != 2 || commands[0][0] != "update" || commands[0][1] != "alpha.plg" {
		t.Fatalf("update command = %v, want [update alpha.plg]", commands[0])
	}
	if len(commands[1]) != 2 || commands[1][0] != "remove" || commands[1][1] != "alpha.plg" {
		t.Fatalf("remove command = %v, want [remove alpha.plg]", commands[1])
	}
}

func TestPluginLifecycleSingleReverifyGuardsAndSlotCancel(t *testing.T) {
	f := newPluginLifecycleFixture(t)
	f.addInstalled(t, "cancellable.plg", "cancellable", "2026.01.01", "https://example.com/cancellable.plg")
	f.addInstalled(t, "protected-alias.plg", "dynamix", "2026.01.01", "https://example.com/protected-alias.plg")

	sharedSlot := make(chan struct{}, 1)
	svc := NewPluginLifecycleService(PluginLifecycleOptions{
		Resolver: &f.resolver,
		Slot:     sharedSlot,
		Runner: func(_ context.Context, _ func(string, bool), _ string, _ ...string) error {
			return nil
		},
	})
	t.Cleanup(svc.Close)

	// Direct reverifySinglePluginTargetByLink guardrails: invalid filename, protected link, protected manifest, missing.
	if _, err := svc.reverifySinglePluginTargetByLink(t.Context(), "../bad.plg"); !errors.Is(err, ErrInvalidPluginName) {
		t.Fatalf("reverify invalid link err = %v, want ErrInvalidPluginName", err)
	}
	if _, err := svc.reverifySinglePluginTargetByLink(t.Context(), "unraid-management-agent.plg"); !errors.Is(err, ErrProtectedPlugin) {
		t.Fatalf("reverify protected link err = %v, want ErrProtectedPlugin", err)
	}
	if _, err := svc.reverifySinglePluginTargetByLink(t.Context(), "protected-alias.plg"); !errors.Is(err, ErrProtectedPlugin) {
		t.Fatalf("reverify protected manifest err = %v, want ErrProtectedPlugin", err)
	}
	if _, err := svc.reverifySinglePluginTargetByLink(t.Context(), "missing.plg"); !errors.Is(err, ErrPluginNotFound) {
		t.Fatalf("reverify missing link err = %v, want ErrPluginNotFound", err)
	}

	// Cancelled while waiting for pluginCheckSlot on UpdatePlugin and RemovePlugin.
	sharedSlot <- struct{}{}
	upOp, err := svc.UpdatePlugin(t.Context(), "cancellable", false)
	if err != nil {
		t.Fatalf("UpdatePlugin failed: %v", err)
	}
	if _, err := svc.CancelOperation(upOp.ID); err != nil {
		t.Fatalf("CancelOperation(update) failed: %v", err)
	}
	upDone := waitForOperationDone(t, svc, upOp.ID)
	if upDone.Status != dto.PluginOperationStatusCancelled {
		t.Fatalf("update cancel status = %q, want cancelled", upDone.Status)
	}

	rmOp, err := svc.RemovePlugin(t.Context(), "cancellable")
	if err != nil {
		t.Fatalf("RemovePlugin failed: %v", err)
	}
	if _, err := svc.CancelOperation(rmOp.ID); err != nil {
		t.Fatalf("CancelOperation(remove) failed: %v", err)
	}
	rmDone := waitForOperationDone(t, svc, rmOp.ID)
	if rmDone.Status != dto.PluginOperationStatusCancelled {
		t.Fatalf("remove cancel status = %q, want cancelled", rmDone.Status)
	}
	<-sharedSlot
}
