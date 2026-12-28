package controllers

import (
	"context"
	"fmt"
	"regexp"
	"sync"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/plugininventory"
)

// Unraid 7.4+ validates a newer candidate by downloading its full archive
// during `plugin check`, so budgets allow for large downloads.
const (
	// PluginRefreshWriteTimeout is the response write deadline for transports
	// that run a forced check inside one request, which outlives the server-wide
	// HTTP WriteTimeout.
	PluginRefreshWriteTimeout = constants.PluginCheckTimeout + 30*time.Second

	pluginDownloadBudget = 3 * time.Minute
	pluginTargetTimeout  = 60 * time.Second
	pluginCheckCooldown  = 6 * time.Hour
)

var (
	pluginCheckExec     = runPluginCheck
	pluginCheckSlot     = make(chan struct{}, 1)
	pluginCheckFilename = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*\.plg$`)
	// pluginCheckCooldowns records each target's last clean check. Guarded by
	// pluginCheckCooldownsMu so mutations running with an injected test slot
	// can safely clear cooldowns without racing package-level checks.
	pluginCheckCooldownsMu sync.Mutex
	pluginCheckCooldowns   = map[string]pluginCooldown{}
)

// ClearPluginCheckCooldown removes a cached update-check cooldown entry for the
// given runtime .plg link so subsequent scheduled checks re-evaluate it cleanly.
func ClearPluginCheckCooldown(link string) {
	if link == "" {
		return
	}
	pluginCheckCooldownsMu.Lock()
	delete(pluginCheckCooldowns, link)
	pluginCheckCooldownsMu.Unlock()
}

type pluginCooldown struct {
	version   string
	checkedAt time.Time
}

// PluginController refreshes and reads update metadata for installed plugins.
type PluginController struct {
	resolve func(context.Context) (*dto.PluginList, error)
	targets func(context.Context) ([]plugininventory.CheckTarget, error)
	now     func() time.Time
}

// NewPluginController creates a controller for the native Plugin Manager cache.
func NewPluginController() *PluginController {
	resolver := plugininventory.NewResolver()
	return &PluginController{resolve: resolver.Resolve, targets: resolver.CheckTargets, now: time.Now}
}

// CheckPluginUpdates forces a refresh of every target's cached metadata and
// returns installable updates.
func (pc *PluginController) CheckPluginUpdates(parentCtx context.Context) ([]dto.PluginInfo, error) {
	return pc.checkPluginUpdates(parentCtx, false)
}

// CheckPluginUpdatesScheduled refreshes like CheckPluginUpdates, but skips
// targets with a pending update or failed validation whose installed version
// was checked cleanly within the cooldown, so each cycle does not re-download
// their archives.
func (pc *PluginController) CheckPluginUpdatesScheduled(parentCtx context.Context) ([]dto.PluginInfo, error) {
	return pc.checkPluginUpdates(parentCtx, true)
}

// Checks share one slot because the native command writes to a shared cache.
func (pc *PluginController) checkPluginUpdates(parentCtx context.Context, scheduled bool) ([]dto.PluginInfo, error) {
	ctx, cancel := context.WithTimeout(parentCtx, constants.PluginCheckTimeout)
	defer cancel()

	select {
	case pluginCheckSlot <- struct{}{}:
		defer func() { <-pluginCheckSlot }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	targets, err := pc.targets(ctx)
	if err != nil {
		return nil, err
	}
	// Reserve time for reading native metadata after network checks finish.
	downloadCtx, cancelDownloads := context.WithTimeout(ctx, pluginDownloadBudget)
	refreshErr := refreshPluginTargets(downloadCtx, targets, pluginTargetTimeout, scheduled, pc.now)
	cancelDownloads()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if refreshErr != nil {
		return nil, refreshErr
	}
	list, err := pc.resolve(ctx)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	available := make([]dto.PluginInfo, 0, list.UpdatesAvailable)
	for _, plugin := range list.Plugins {
		if plugin.UpdateAvailable {
			available = append(available, plugin)
		}
	}
	return available, nil
}

// Check only valid registered plugins. The native checkall command also prunes
// dangling runtime registrations, which is outside an agent refresh.
func refreshPluginTargets(ctx context.Context, targets []plugininventory.CheckTarget, targetTimeout time.Duration, scheduled bool, now func() time.Time) error {
	var firstFailure error
	checked := false
	for _, target := range targets {
		if ctx.Err() != nil {
			break
		}
		if !pluginCheckFilename.MatchString(target.Link) {
			continue
		}
		if scheduled && coolingDown(target, now()) {
			// Its cached state comes from a clean check, so it counts as fresh.
			logger.Debug("Plugin: skipping %q, checked within %v", target.Link, pluginCheckCooldown)
			checked = true
			continue
		}
		// Match the native checkall command's serial execution of plugin hooks.
		// A rejected candidate still counts as a successful native check when
		// the manager publishes a validation marker and exits successfully.
		checkCtx, cancel := context.WithTimeout(ctx, targetTimeout)
		_, err := pluginCheckExec(checkCtx, constants.PluginBin, "check", target.Link)
		cancel()
		if err != nil {
			logger.Warning("Plugin: update check failed for %q: %v", target.Link, err)
			if firstFailure == nil {
				firstFailure = fmt.Errorf("check %q: %w", target.Link, err)
			}
			continue
		}
		pluginCheckCooldownsMu.Lock()
		pluginCheckCooldowns[target.Link] = pluginCooldown{version: target.Version, checkedAt: now()}
		pluginCheckCooldownsMu.Unlock()
		checked = true
	}
	if checked {
		return nil
	}
	if firstFailure != nil {
		return fmt.Errorf("plugin refresh failed: %w", firstFailure)
	}
	return ctx.Err()
}

// coolingDown reports whether a pending target's installed version was checked
// cleanly within the cooldown. Up-to-date and unchecked targets never cool down.
func coolingDown(target plugininventory.CheckTarget, now time.Time) bool {
	if !target.Pending() {
		return false
	}
	pluginCheckCooldownsMu.Lock()
	last, ok := pluginCheckCooldowns[target.Link]
	pluginCheckCooldownsMu.Unlock()
	return ok && last.version == target.Version && now.Sub(last.checkedAt) < pluginCheckCooldown
}
