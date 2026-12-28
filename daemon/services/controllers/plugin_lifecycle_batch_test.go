package controllers

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

func TestPluginLifecycleUpdateAllZeroEligibleAndConcurrency(t *testing.T) {
	f := newPluginLifecycleFixture(t)
	// Up-to-date plugin (not a candidate, should not be listed in skipped).
	f.addInstalled(t, "current.plg", "current", "2026.02.01", "https://example.com/current.plg")
	f.addCandidate(t, "current.plg", "2026.02.01", "7.0.0")
	// Protected plugins with available updates -> automatically skipped.
	f.addInstalled(t, "unraid-management-agent.plg", "unraid-management-agent", "2026.01.01", "https://example.com/unraid-management-agent.plg")
	f.addCandidate(t, "unraid-management-agent.plg", "2026.02.01", "7.0.0")
	f.addInstalled(t, "dynamix.plg", "dynamix", "2026.01.01", "https://example.com/dynamix.plg")
	f.addCandidate(t, "dynamix.plg", "2026.02.01", "7.0.0")
	// Incompatible update -> skipped with OS compatibility reason.
	f.addInstalled(t, "future.plg", "future", "2026.01.01", "https://example.com/future.plg")
	f.addCandidate(t, "future.plg", "2026.03.01", "8.0.0")
	// Validation failed -> skipped with validation message.
	f.addInstalled(t, "broken.plg", "broken", "2026.01.01", "https://example.com/broken.plg")
	f.addInvalidMarker(t, "broken.plg", "2026.03.01", "checksum mismatch")

	runnerCalled := false
	svc := NewPluginLifecycleService(PluginLifecycleOptions{
		Resolver: &f.resolver,
		Slot:     make(chan struct{}, 1),
		LookupIP: publicLookup,
		Runner: func(_ context.Context, _ func(string, bool), _ string, _ ...string) error {
			runnerCalled = true
			return nil
		},
	})
	t.Cleanup(svc.Close)

	res, err := svc.UpdateAllPlugins(t.Context())
	if err != nil {
		t.Fatalf("UpdateAllPlugins failed: %v", err)
	}
	if res.Started {
		t.Fatalf("expected Started=false when zero plugins are eligible, got op=%+v", res.Operation)
	}
	if runnerCalled {
		t.Fatal("runner must not be called when zero plugins are eligible")
	}
	if list := svc.ListOperations(); list.TotalCount != 0 {
		t.Fatalf("expected 0 tracked operations for no-op update-all, got %d", list.TotalCount)
	}
	if len(res.Skipped) != 4 {
		t.Fatalf("skipped len = %d, want 4 (%+v)", len(res.Skipped), res.Skipped)
	}

	byName := make(map[string]dto.PluginOperationItem, len(res.Skipped))
	for _, item := range res.Skipped {
		if item.Status != dto.PluginBatchItemStatusSkipped {
			t.Fatalf("item %q status = %q, want skipped", item.Name, item.Status)
		}
		if item.Reason == "" {
			t.Fatalf("item %q missing skip reason", item.Name)
		}
		byName[item.Name] = item
	}
	if !strings.Contains(strings.ToLower(byName["unraid-management-agent"].Reason), "protected") {
		t.Fatalf("unraid-management-agent reason = %q, want protected reason", byName["unraid-management-agent"].Reason)
	}
	if !strings.Contains(strings.ToLower(byName["dynamix"].Reason), "protected") {
		t.Fatalf("dynamix reason = %q, want protected reason", byName["dynamix"].Reason)
	}
	if !strings.Contains(strings.ToLower(byName["future"].Reason), "incompatible") {
		t.Fatalf("future reason = %q, want incompatible reason", byName["future"].Reason)
	}
	if !strings.Contains(byName["broken"].Reason, "checksum mismatch") {
		t.Fatalf("broken reason = %q, want validation summary included", byName["broken"].Reason)
	}

	// Even when zero plugins are eligible, an active mutation still yields OperationInProgressError.
	started := make(chan struct{})
	release := make(chan struct{})
	svc2 := NewPluginLifecycleService(PluginLifecycleOptions{
		Resolver:         &f.resolver,
		Slot:             make(chan struct{}, 1),
		LookupIP:         publicLookup,
		DownloadManifest: newTestManifestDownloader(t),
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
	t.Cleanup(svc2.Close)

	active, err := svc2.InstallPlugin(t.Context(), "https://example.com/hold.plg", false)
	if err != nil {
		t.Fatal(err)
	}
	<-started

	_, err = svc2.UpdateAllPlugins(t.Context())
	var conflict *OperationInProgressError
	if !errors.As(err, &conflict) || conflict.ActiveOperationID != active.ID {
		t.Fatalf("UpdateAllPlugins during active op err = %v, want OperationInProgressError(%q)", err, active.ID)
	}
	close(release)
	waitForOperationDone(t, svc2, active.ID)
}

func TestPluginLifecycleUpdateAllSequentialSuccessSkipsCooldownAndRefresh(t *testing.T) {
	f := newPluginLifecycleFixture(t)
	// Two eligible plugins (sorted by name: alpha, beta).
	f.addInstalled(t, "alpha-plugin.plg", "alpha", "2026.01.01", "https://example.com/alpha-plugin.plg")
	f.addCandidate(t, "alpha-plugin.plg", "2026.02.01", "7.0.0")
	f.addInstalled(t, "beta-plugin.plg", "beta", "2026.01.05", "https://example.com/beta-plugin.plg")
	f.addCandidate(t, "beta-plugin.plg", "2026.02.10", "7.0.0")
	// One protected plugin with an available update -> must be skipped.
	f.addInstalled(t, "unraid-management-agent.plg", "unraid-management-agent", "2026.01.01", "https://example.com/unraid-management-agent.plg")
	f.addCandidate(t, "unraid-management-agent.plg", "2026.02.01", "7.0.0")
	// One incompatible plugin -> must be skipped.
	f.addInstalled(t, "incompat.plg", "incompat", "2026.01.01", "https://example.com/incompat.plg")
	f.addCandidate(t, "incompat.plg", "2026.03.01", "9.0.0")

	// Seed stale cooldowns for the eligible plugins.
	pluginCheckCooldownsMu.Lock()
	pluginCheckCooldowns["alpha-plugin.plg"] = pluginCooldown{version: "2026.01.01", checkedAt: time.Now()}
	pluginCheckCooldowns["beta-plugin.plg"] = pluginCooldown{version: "2026.01.05", checkedAt: time.Now()}
	pluginCheckCooldownsMu.Unlock()

	hub := domain.NewEventBus(64)
	opCh := hub.Sub(constants.TopicPluginOperationUpdate.Name)
	updatesCh := hub.Sub(constants.TopicPluginUpdatesUpdate.Name)
	t.Cleanup(func() {
		hub.Unsub(opCh)
		hub.Unsub(updatesCh)
	})

	var mu sync.Mutex
	var invoked [][]string
	inFlight := 0
	maxConcurrent := 0

	svc := NewPluginLifecycleService(PluginLifecycleOptions{
		Resolver: &f.resolver,
		Hub:      hub,
		Slot:     make(chan struct{}, 1),
		Runner: func(_ context.Context, onLine func(string, bool), command string, args ...string) error {
			mu.Lock()
			inFlight++
			if inFlight > maxConcurrent {
				maxConcurrent = inFlight
			}
			call := append([]string{command}, args...)
			invoked = append(invoked, call)
			mu.Unlock()

			onLine("updating "+args[1], false)
			// Simulate the plugin updating its installed manifest to match candidate.
			switch args[1] {
			case "alpha-plugin.plg":
				f.addInstalled(t, "alpha-plugin.plg", "alpha", "2026.02.01", "https://example.com/alpha-plugin.plg")
			case "beta-plugin.plg":
				f.addInstalled(t, "beta-plugin.plg", "beta", "2026.02.10", "https://example.com/beta-plugin.plg")
			}

			mu.Lock()
			inFlight--
			mu.Unlock()
			return nil
		},
	})
	t.Cleanup(svc.Close)

	res, err := svc.UpdateAllPlugins(t.Context())
	if err != nil {
		t.Fatalf("UpdateAllPlugins failed: %v", err)
	}
	if !res.Started {
		t.Fatal("expected Started=true")
	}
	if res.Operation.Action != dto.PluginOperationActionUpdateAll {
		t.Fatalf("action = %q, want %q", res.Operation.Action, dto.PluginOperationActionUpdateAll)
	}

	done := waitForOperationDone(t, svc, res.Operation.ID)
	if done.Status != dto.PluginOperationStatusSucceeded {
		t.Fatalf("status = %q, want succeeded (err=%q)", done.Status, done.Error)
	}
	if maxConcurrent != 1 {
		t.Fatalf("maxConcurrent = %d, want 1 (sequential execution)", maxConcurrent)
	}
	wantCalls := [][]string{
		{constants.PluginBin, "update", "alpha-plugin.plg"},
		{constants.PluginBin, "update", "beta-plugin.plg"},
	}
	if len(invoked) != len(wantCalls) {
		t.Fatalf("invoked = %v, want %v", invoked, wantCalls)
	}
	for i := range wantCalls {
		if !slices.Equal(invoked[i], wantCalls[i]) {
			t.Fatalf("invoked[%d] = %v, want %v", i, invoked[i], wantCalls[i])
		}
	}

	// Verify per-plugin results: 2 skipped + 2 succeeded.
	if len(done.Results) != 4 {
		t.Fatalf("results len = %d, want 4 (%+v)", len(done.Results), done.Results)
	}
	byName := make(map[string]dto.PluginOperationItem, len(done.Results))
	for _, item := range done.Results {
		byName[item.Name] = item
	}
	if byName["alpha"].Status != dto.PluginBatchItemStatusSucceeded || byName["alpha"].PreviousVersion != "2026.01.01" || byName["alpha"].TargetVersion != "2026.02.01" {
		t.Fatalf("unexpected alpha result: %+v", byName["alpha"])
	}
	if byName["beta"].Status != dto.PluginBatchItemStatusSucceeded || byName["beta"].PreviousVersion != "2026.01.05" || byName["beta"].TargetVersion != "2026.02.10" {
		t.Fatalf("unexpected beta result: %+v", byName["beta"])
	}
	if byName["unraid-management-agent"].Status != dto.PluginBatchItemStatusSkipped {
		t.Fatalf("unexpected protected result: %+v", byName["unraid-management-agent"])
	}
	if byName["incompat"].Status != dto.PluginBatchItemStatusSkipped {
		t.Fatalf("unexpected incompat result: %+v", byName["incompat"])
	}

	// Verify cooldowns cleared.
	pluginCheckCooldownsMu.Lock()
	_, alphaStill := pluginCheckCooldowns["alpha-plugin.plg"]
	_, betaStill := pluginCheckCooldowns["beta-plugin.plg"]
	pluginCheckCooldownsMu.Unlock()
	if alphaStill || betaStill {
		t.Fatalf("expected cooldowns cleared for updated plugins (alpha=%v beta=%v)", alphaStill, betaStill)
	}

	// Verify inventory refreshed (only unraid-management-agent still has update_available).
	select {
	case msg := <-updatesCh:
		list, ok := msg.(*dto.PluginList)
		if !ok || list.UpdatesAvailable != 1 || list.Plugins[0].Name != "unraid-management-agent" {
			t.Fatalf("unexpected refreshed updates: %#v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for TopicPluginUpdatesUpdate refresh")
	}

	// Verify terminal WS event received.
	sawTerminal := false
	timeout := time.After(2 * time.Second)
	for !sawTerminal {
		select {
		case msg := <-opCh:
			ev, ok := msg.(*dto.PluginOperation)
			if ok && ev.ID == res.Operation.ID && ev.Status == dto.PluginOperationStatusSucceeded {
				sawTerminal = true
			}
		case <-timeout:
			t.Fatal("timed out waiting for terminal TopicPluginOperationUpdate")
		}
	}
}

func TestPluginLifecycleUpdateAllContinuesOnFailureAndTimeout(t *testing.T) {
	f := newPluginLifecycleFixture(t)
	// Sorted order: a-fail, b-timeout, c-ok.
	f.addInstalled(t, "a-fail.plg", "a-fail", "2026.01.01", "https://example.com/a-fail.plg")
	f.addCandidate(t, "a-fail.plg", "2026.02.01", "7.0.0")
	f.addInstalled(t, "b-timeout.plg", "b-timeout", "2026.01.01", "https://example.com/b-timeout.plg")
	f.addCandidate(t, "b-timeout.plg", "2026.02.01", "7.0.0")
	f.addInstalled(t, "c-ok.plg", "c-ok", "2026.01.01", "https://example.com/c-ok.plg")
	f.addCandidate(t, "c-ok.plg", "2026.02.01", "7.0.0")

	hub := domain.NewEventBus(32)
	updatesCh := hub.Sub(constants.TopicPluginUpdatesUpdate.Name)
	t.Cleanup(func() { hub.Unsub(updatesCh) })

	var executed []string
	svc := NewPluginLifecycleService(PluginLifecycleOptions{
		Resolver:       &f.resolver,
		Hub:            hub,
		Slot:           make(chan struct{}, 1),
		CommandTimeout: 100 * time.Millisecond,
		Runner: func(ctx context.Context, _ func(string, bool), _ string, args ...string) error {
			executed = append(executed, args[1])
			switch args[1] {
			case "a-fail.plg":
				return errors.New("exit status 1: archive download failed")
			case "b-timeout.plg":
				<-ctx.Done()
				return ctx.Err()
			case "c-ok.plg":
				f.addInstalled(t, "c-ok.plg", "c-ok", "2026.02.01", "https://example.com/c-ok.plg")
				return nil
			default:
				return nil
			}
		},
	})
	t.Cleanup(svc.Close)

	res, err := svc.UpdateAllPlugins(t.Context())
	if err != nil {
		t.Fatalf("UpdateAllPlugins failed: %v", err)
	}
	if !res.Started {
		t.Fatal("expected Started=true")
	}

	done := waitForOperationDone(t, svc, res.Operation.ID)
	if done.Status != dto.PluginOperationStatusFailed {
		t.Fatalf("status = %q, want failed", done.Status)
	}
	if !strings.Contains(done.Error, "2 of 3") || !strings.Contains(done.Error, "a-fail") || !strings.Contains(done.Error, "b-timeout") {
		t.Fatalf("error summary = %q, want 2 of 3 failures named", done.Error)
	}
	if !slices.Equal(executed, []string{"a-fail.plg", "b-timeout.plg", "c-ok.plg"}) {
		t.Fatalf("executed = %v, want all 3 attempted in order", executed)
	}
	if len(done.Results) != 3 {
		t.Fatalf("results len = %d, want 3", len(done.Results))
	}
	byName := make(map[string]dto.PluginOperationItem, 3)
	for _, r := range done.Results {
		byName[r.Name] = r
	}
	if byName["a-fail"].Status != dto.PluginBatchItemStatusFailed || !strings.Contains(byName["a-fail"].Error, "archive download failed") {
		t.Fatalf("a-fail result = %+v", byName["a-fail"])
	}
	if byName["b-timeout"].Status != dto.PluginBatchItemStatusFailed || !strings.Contains(strings.ToLower(byName["b-timeout"].Error), "timed out") {
		t.Fatalf("b-timeout result = %+v", byName["b-timeout"])
	}
	if byName["c-ok"].Status != dto.PluginBatchItemStatusSucceeded {
		t.Fatalf("c-ok result = %+v, want succeeded", byName["c-ok"])
	}

	// Verify inventory still refreshed (2 remaining outdated plugins: a-fail, b-timeout).
	select {
	case msg := <-updatesCh:
		list, ok := msg.(*dto.PluginList)
		if !ok || list.UpdatesAvailable != 2 {
			t.Fatalf("unexpected refreshed updates after partial failure: %#v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for TopicPluginUpdatesUpdate refresh")
	}
}

func TestPluginLifecycleUpdateAllCancelMidBatchStopsRemaining(t *testing.T) {
	f := newPluginLifecycleFixture(t)
	// Sorted order: p1-first, p2-slow, p3-never.
	f.addInstalled(t, "p1-first.plg", "p1-first", "2026.01.01", "https://example.com/p1-first.plg")
	f.addCandidate(t, "p1-first.plg", "2026.02.01", "7.0.0")
	f.addInstalled(t, "p2-slow.plg", "p2-slow", "2026.01.01", "https://example.com/p2-slow.plg")
	f.addCandidate(t, "p2-slow.plg", "2026.02.01", "7.0.0")
	f.addInstalled(t, "p3-never.plg", "p3-never", "2026.01.01", "https://example.com/p3-never.plg")
	f.addCandidate(t, "p3-never.plg", "2026.02.01", "7.0.0")
	// Include one skipped plugin to confirm skipped items survive mid-batch cancellation.
	f.addInstalled(t, "dynamix.plg", "dynamix", "2026.01.01", "https://example.com/dynamix.plg")
	f.addCandidate(t, "dynamix.plg", "2026.02.01", "7.0.0")

	p2Started := make(chan struct{})
	var mu sync.Mutex
	var executed []string
	svc := NewPluginLifecycleService(PluginLifecycleOptions{
		Resolver: &f.resolver,
		Slot:     make(chan struct{}, 1),
		Runner: func(ctx context.Context, _ func(string, bool), _ string, args ...string) error {
			mu.Lock()
			executed = append(executed, args[1])
			mu.Unlock()
			if args[1] == "p2-slow.plg" {
				close(p2Started)
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		},
	})
	t.Cleanup(svc.Close)

	res, err := svc.UpdateAllPlugins(t.Context())
	if err != nil {
		t.Fatalf("UpdateAllPlugins failed: %v", err)
	}
	<-p2Started

	if _, err := svc.CancelOperation(res.Operation.ID); err != nil {
		t.Fatalf("CancelOperation failed: %v", err)
	}

	done := waitForOperationDone(t, svc, res.Operation.ID)
	if done.Status != dto.PluginOperationStatusCancelled {
		t.Fatalf("status = %q, want cancelled (err=%q)", done.Status, done.Error)
	}

	mu.Lock()
	gotExecuted := slices.Clone(executed)
	mu.Unlock()
	if !slices.Equal(gotExecuted, []string{"p1-first.plg", "p2-slow.plg"}) {
		t.Fatalf("executed = %v, want p3-never skipped on cancel", gotExecuted)
	}

	// Verify dynamix skipped, p1-first succeeded, p2-slow recorded as cancelled,
	// and p3-never was never attempted.
	byName := make(map[string]dto.PluginOperationItem, len(done.Results))
	for _, r := range done.Results {
		byName[r.Name] = r
	}
	if byName["dynamix"].Status != dto.PluginBatchItemStatusSkipped {
		t.Fatalf("dynamix result = %+v, want skipped", byName["dynamix"])
	}
	if byName["p1-first"].Status != dto.PluginBatchItemStatusSucceeded {
		t.Fatalf("p1-first result = %+v, want succeeded", byName["p1-first"])
	}
	p2Result, ok := byName["p2-slow"]
	if !ok {
		t.Fatalf("expected interrupted p2-slow to be recorded in results: %+v", done.Results)
	}
	if p2Result.Status != dto.PluginBatchItemStatusCancelled ||
		p2Result.Filename != "p2-slow.plg" ||
		p2Result.PreviousVersion != "2026.01.01" ||
		p2Result.TargetVersion != "2026.02.01" ||
		!strings.Contains(strings.ToLower(p2Result.Reason), "cancelled") {
		t.Fatalf("p2-slow result = %+v, want cancelled with versions and reason", p2Result)
	}
	if _, ok := byName["p3-never"]; ok {
		t.Fatalf("p3-never should not have been attempted after cancel: %+v", byName["p3-never"])
	}
}

func TestPluginLifecycleUpdateAllRechecksEligibilityUnderSlot(t *testing.T) {
	t.Run("skips candidates that turn invalid or incompatible while waiting for slot", func(t *testing.T) {
		f := newPluginLifecycleFixture(t)
		f.addInstalled(t, "a-invalid.plg", "a-invalid", "2026.01.01", "https://example.com/a-invalid.plg")
		f.addCandidate(t, "a-invalid.plg", "2026.02.01", "7.0.0")
		f.addInstalled(t, "b-incompat.plg", "b-incompat", "2026.01.01", "https://example.com/b-incompat.plg")
		f.addCandidate(t, "b-incompat.plg", "2026.02.01", "7.0.0")
		f.addInstalled(t, "c-ok.plg", "c-ok", "2026.01.01", "https://example.com/c-ok.plg")
		f.addCandidate(t, "c-ok.plg", "2026.02.01", "7.0.0")

		sharedSlot := make(chan struct{}, 1)
		sharedSlot <- struct{}{} // Hold slot as if plugin check is running.

		var mu sync.Mutex
		var invoked []string
		svc := NewPluginLifecycleService(PluginLifecycleOptions{
			Resolver: &f.resolver,
			Slot:     sharedSlot,
			Runner: func(_ context.Context, _ func(string, bool), _ string, args ...string) error {
				mu.Lock()
				invoked = append(invoked, args[1])
				mu.Unlock()
				return nil
			},
		})
		t.Cleanup(svc.Close)

		res, err := svc.UpdateAllPlugins(t.Context())
		if err != nil {
			t.Fatalf("UpdateAllPlugins failed: %v", err)
		}
		if !res.Started {
			t.Fatal("expected Started=true")
		}

		// Mutate candidates while the worker is blocked waiting for sharedSlot.
		f.addInvalidMarker(t, "a-invalid.plg", "2026.02.01", "sha256 mismatch")
		f.addCandidate(t, "b-incompat.plg", "2026.02.01", "9.0.0")

		<-sharedSlot // Release slot so worker proceeds with fresh re-inspection.

		done := waitForOperationDone(t, svc, res.Operation.ID)
		if done.Status != dto.PluginOperationStatusSucceeded {
			t.Fatalf("status = %q, want succeeded (err=%q)", done.Status, done.Error)
		}

		mu.Lock()
		gotInvoked := slices.Clone(invoked)
		mu.Unlock()
		if !slices.Equal(gotInvoked, []string{"c-ok.plg"}) {
			t.Fatalf("invoked = %v, want only [c-ok.plg]", gotInvoked)
		}

		byName := make(map[string]dto.PluginOperationItem, len(done.Results))
		for _, r := range done.Results {
			byName[r.Name] = r
		}
		if byName["a-invalid"].Status != dto.PluginBatchItemStatusSkipped || !strings.Contains(byName["a-invalid"].Reason, "sha256 mismatch") {
			t.Fatalf("a-invalid result = %+v, want skipped with sha256 mismatch", byName["a-invalid"])
		}
		if byName["b-incompat"].Status != dto.PluginBatchItemStatusSkipped || !strings.Contains(strings.ToLower(byName["b-incompat"].Reason), "incompatible") {
			t.Fatalf("b-incompat result = %+v, want skipped with incompatible reason", byName["b-incompat"])
		}
		if byName["c-ok"].Status != dto.PluginBatchItemStatusSucceeded {
			t.Fatalf("c-ok result = %+v, want succeeded", byName["c-ok"])
		}
	})

	t.Run("completes cleanly without calling runner when all candidates become ineligible under slot", func(t *testing.T) {
		f := newPluginLifecycleFixture(t)
		f.addInstalled(t, "only.plg", "only", "2026.01.01", "https://example.com/only.plg")
		f.addCandidate(t, "only.plg", "2026.02.01", "7.0.0")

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

		res, err := svc.UpdateAllPlugins(t.Context())
		if err != nil {
			t.Fatalf("UpdateAllPlugins failed: %v", err)
		}
		if !res.Started {
			t.Fatal("expected Started=true")
		}

		f.addInvalidMarker(t, "only.plg", "2026.02.01", "corrupt archive")
		<-sharedSlot

		done := waitForOperationDone(t, svc, res.Operation.ID)
		if done.Status != dto.PluginOperationStatusSucceeded {
			t.Fatalf("status = %q, want succeeded (err=%q)", done.Status, done.Error)
		}
		if runnerCalled {
			t.Fatal("runner must not be called when zero plugins remain eligible after slot acquisition")
		}
		if len(done.Results) != 1 || done.Results[0].Name != "only" || done.Results[0].Status != dto.PluginBatchItemStatusSkipped {
			t.Fatalf("results = %+v, want [only skipped]", done.Results)
		}
	})
}

func TestPluginLifecycleUpdateAllEdgeCases(t *testing.T) {
	f := newPluginLifecycleFixture(t)
	// Protected plugin that is up-to-date must NOT be spuriously listed as skipped.
	f.addInstalled(t, "unraid-management-agent.plg", "unraid-management-agent", "2026.02.01", "https://example.com/unraid-management-agent.plg")
	f.addCandidate(t, "unraid-management-agent.plg", "2026.02.01", "7.0.0")
	// Protected plugin matched by link filename even if manifest display name differs,
	// with an incompatible candidate -> still reports protected skip reason.
	f.addInstalled(t, "dynamix.plg", "Dynamix WebGUI", "2026.01.01", "https://example.com/dynamix.plg")
	f.addCandidate(t, "dynamix.plg", "2026.03.01", "9.0.0")
	// Validation failed without a message falls back to generic validation reason.
	f.addInstalled(t, "nomsg.plg", "nomsg", "2026.01.01", "https://example.com/nomsg.plg")
	f.addInvalidMarker(t, "nomsg.plg", "2026.02.01", "")

	svc := NewPluginLifecycleService(PluginLifecycleOptions{
		Resolver: &f.resolver,
		Slot:     make(chan struct{}, 1),
	})

	res, err := svc.UpdateAllPlugins(t.Context())
	if err != nil {
		t.Fatalf("UpdateAllPlugins failed: %v", err)
	}
	if res.Started {
		t.Fatal("expected Started=false")
	}
	if len(res.Skipped) != 2 {
		t.Fatalf("skipped len = %d, want 2 (%+v)", len(res.Skipped), res.Skipped)
	}
	byName := make(map[string]dto.PluginOperationItem, 2)
	for _, item := range res.Skipped {
		byName[item.Name] = item
	}
	if _, exists := byName["unraid-management-agent"]; exists {
		t.Fatal("up-to-date protected plugin should not be listed as skipped")
	}
	if !strings.Contains(strings.ToLower(byName["Dynamix WebGUI"].Reason), "protected") {
		t.Fatalf("Dynamix WebGUI reason = %q, want protected", byName["Dynamix WebGUI"].Reason)
	}
	if !strings.Contains(strings.ToLower(byName["nomsg"].Reason), "failed validation") {
		t.Fatalf("nomsg reason = %q, want generic validation failure", byName["nomsg"].Reason)
	}

	// Closed service rejects UpdateAllPlugins with ErrServiceClosed.
	svc.Close()
	if _, err := svc.UpdateAllPlugins(t.Context()); !errors.Is(err, ErrServiceClosed) {
		t.Fatalf("closed service err = %v, want ErrServiceClosed", err)
	}
}
