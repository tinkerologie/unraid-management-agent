package controllers

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/plugininventory"
)

// cooldownHarness drives scheduled and forced refreshes against a fake clock,
// fake inventory and fake native check command.
type cooldownHarness struct {
	t       *testing.T
	now     time.Time
	targets []plugininventory.CheckTarget
	failing map[string]bool
	checked []string
	step    time.Duration // clock advance per native check
	pc      *PluginController
}

func newCooldownHarness(t *testing.T, targets ...plugininventory.CheckTarget) *cooldownHarness {
	t.Helper()
	originalExec, originalCooldowns := pluginCheckExec, pluginCheckCooldowns
	pluginCheckCooldowns = map[string]pluginCooldown{}
	t.Cleanup(func() { pluginCheckExec, pluginCheckCooldowns = originalExec, originalCooldowns })

	h := &cooldownHarness{t: t, now: time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC), targets: targets, failing: map[string]bool{}}
	pluginCheckExec = func(_ context.Context, _ string, args ...string) (string, error) {
		h.checked = append(h.checked, args[1])
		h.now = h.now.Add(h.step)
		if h.failing[args[1]] {
			return "", errors.New("fixture check failed")
		}
		return "", nil
	}
	h.pc = &PluginController{
		targets: func(context.Context) ([]plugininventory.CheckTarget, error) { return slices.Clone(h.targets), nil },
		resolve: func(context.Context) (*dto.PluginList, error) {
			return &dto.PluginList{UpdatesAvailable: 1, Plugins: []dto.PluginInfo{
				{Name: "pending", UpdateAvailable: true, UpdateStatus: "update_available"},
			}}, nil
		},
		now: func() time.Time { return h.now },
	}
	return h
}

func (h *cooldownHarness) run(scheduled bool) []string {
	h.t.Helper()
	h.checked = nil
	var err error
	var updates []dto.PluginInfo
	if scheduled {
		updates, err = h.pc.CheckPluginUpdatesScheduled(h.t.Context())
	} else {
		updates, err = h.pc.CheckPluginUpdates(h.t.Context())
	}
	if err != nil || len(updates) != 1 || updates[0].Name != "pending" {
		h.t.Fatalf("refresh returned %+v, %v", updates, err)
	}
	return h.checked
}

func target(link, version, status string) plugininventory.CheckTarget {
	return plugininventory.CheckTarget{Link: link, Version: version, UpdateStatus: status}
}

func TestScheduledRefreshSkipsRecentlyCheckedPendingTargets(t *testing.T) {
	h := newCooldownHarness(t,
		target("available.plg", "1", "update_available"),
		target("incompatible.plg", "1", "update_incompatible"),
		target("invalid.plg", "1", "validation_failed"),
		target("current.plg", "1", "up_to_date"),
		target("stale.plg", "1", "need_check"),
		target("none.plg", "1", "not_available"),
	)
	all := []string{"available.plg", "incompatible.plg", "invalid.plg", "current.plg", "stale.plg", "none.plg"}
	if got := h.run(true); !slices.Equal(got, all) {
		t.Fatalf("first scheduled run must check every target, got %v", got)
	}
	h.now = h.now.Add(pluginCheckCooldown - time.Minute)
	if got := h.run(true); !slices.Equal(got, []string{"current.plg", "stale.plg", "none.plg"}) {
		t.Fatalf("scheduled run inside cooldown checked %v", got)
	}
	h.now = h.now.Add(time.Minute)
	if got := h.run(true); !slices.Equal(got, all) {
		t.Fatalf("expired cooldown must recheck every target, got %v", got)
	}
}

func TestCooldownStartsWhenEachTargetFinishes(t *testing.T) {
	h := newCooldownHarness(t, target("first.plg", "1", "update_available"), target("second.plg", "1", "update_available"))
	start := h.now
	h.step = time.Hour
	h.run(true)
	h.step = 0
	// first finished at start+1h and second at start+2h, not at the run's start.
	h.now = start.Add(pluginCheckCooldown + 30*time.Minute)
	if got := h.run(true); len(got) != 0 {
		t.Fatalf("targets cooled down from the run's start, checked %v", got)
	}
	h.now = start.Add(pluginCheckCooldown + 90*time.Minute)
	if got := h.run(true); !slices.Equal(got, []string{"first.plg"}) {
		t.Fatalf("only first.plg's cooldown has expired, checked %v", got)
	}
}

func TestForcedRefreshBypassesAndRecordsCooldown(t *testing.T) {
	h := newCooldownHarness(t, target("available.plg", "1", "update_available"))
	if got := h.run(false); !slices.Equal(got, []string{"available.plg"}) {
		t.Fatalf("forced refresh checked %v", got)
	}
	if got := h.run(false); !slices.Equal(got, []string{"available.plg"}) {
		t.Fatalf("forced refresh must bypass cooldown, checked %v", got)
	}
	h.now = h.now.Add(time.Hour)
	if got := h.run(true); len(got) != 0 {
		t.Fatalf("forced refresh did not record cooldown, scheduled run checked %v", got)
	}
}

func TestCooldownInvalidatedByInstalledVersionChange(t *testing.T) {
	h := newCooldownHarness(t, target("available.plg", "1", "update_available"))
	h.run(true)
	h.targets[0].Version = "2"
	if got := h.run(true); !slices.Equal(got, []string{"available.plg"}) {
		t.Fatalf("upgraded plugin was not rechecked, checked %v", got)
	}
	if got := h.run(true); len(got) != 0 {
		t.Fatalf("new version did not enter cooldown, checked %v", got)
	}
}

func TestFailedChecksDoNotEnterCooldown(t *testing.T) {
	h := newCooldownHarness(t,
		target("failing.plg", "1", "update_available"),
		target("healthy.plg", "1", "update_available"),
	)
	h.failing["failing.plg"] = true
	h.run(true)
	if got := h.run(true); !slices.Equal(got, []string{"failing.plg"}) {
		t.Fatalf("failed target must be retried next cycle, checked %v", got)
	}
}

func TestScheduledRefreshWithAllTargetsCoolingDownStillResolves(t *testing.T) {
	h := newCooldownHarness(t, target("available.plg", "1", "update_available"), target("invalid.plg", "1", "validation_failed"))
	h.run(true)
	if got := h.run(true); len(got) != 0 {
		t.Fatalf("expected all targets skipped, checked %v", got)
	}
}

func TestPluginCheckBudgetsMatchUnraidArchiveValidation(t *testing.T) {
	if pluginTargetTimeout != 60*time.Second || pluginDownloadBudget != 3*time.Minute ||
		constants.PluginCheckTimeout != 3*time.Minute+30*time.Second || pluginCheckCooldown != 6*time.Hour {
		t.Fatalf("unexpected budgets: target=%v download=%v overall=%v cooldown=%v",
			pluginTargetTimeout, pluginDownloadBudget, constants.PluginCheckTimeout, pluginCheckCooldown)
	}
}
