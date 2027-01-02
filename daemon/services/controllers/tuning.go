package controllers

import (
	"fmt"
	"strconv"
	"sync"

	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

const (
	sysctlDirtyBackgroundRatio = "vm.dirty_background_ratio"
	sysctlDirtyRatio           = "vm.dirty_ratio"
	sysctlDirtyWritebackCenti  = "vm.dirty_writeback_centisecs"
	sysctlDirtyExpireCenti     = "vm.dirty_expire_centisecs"
	sysctlInotifyMaxWatches    = "fs.inotify.max_user_watches"
	sysctlInotifyMaxInstances  = "fs.inotify.max_user_instances"
	sysctlInotifyMaxEvents     = "fs.inotify.max_queued_events"
)

// trackedValue records a lazily captured pre-mutation original kernel value
// alongside the last value successfully written by the agent.
type trackedValue[T comparable] struct {
	modified    bool
	original    T
	lastWritten T
}

func (t *trackedValue[T]) recordWrite(orig T, origValid bool, written T) bool {
	if !t.modified {
		if !origValid {
			return false
		}
		t.modified = true
		t.original = orig
		t.lastWritten = written
		return true
	}
	t.lastWritten = written
	return true
}

// TuningController manages system tuning parameters (turbo boost, disk cache, inotify).
// It lazily records each parameter's pre-mutation value immediately before the first
// successful agent write and restores it on Shutdown only if the kernel still holds
// the last value written by the agent.
type TuningController struct {
	mu             sync.Mutex
	turboAvailable bool
	turbo          trackedValue[bool]
	sysctls        map[string]trackedValue[int]

	// Injectable kernel I/O helpers for deterministic unit tests.
	readTurboBoost  func() lib.TurboBoostStatus
	writeTurboBoost func(bool) error
	readSysctlInt   func(string) (int, error)
	writeSysctl     func(string, string) error
}

// NewTuningController creates a new tuning controller. Call Initialize() to detect hardware.
func NewTuningController() *TuningController {
	return &TuningController{
		sysctls:         make(map[string]trackedValue[int]),
		readTurboBoost:  lib.ReadTurboBoost,
		writeTurboBoost: lib.WriteTurboBoost,
		readSysctlInt:   lib.ReadSysctlInt,
		writeSysctl:     lib.WriteSysctl,
	}
}

func (c *TuningController) ensureInitialized() {
	if c.sysctls == nil {
		c.sysctls = make(map[string]trackedValue[int])
	}
	if c.readTurboBoost == nil {
		c.readTurboBoost = lib.ReadTurboBoost
	}
	if c.writeTurboBoost == nil {
		c.writeTurboBoost = lib.WriteTurboBoost
	}
	if c.readSysctlInt == nil {
		c.readSysctlInt = lib.ReadSysctlInt
	}
	if c.writeSysctl == nil {
		c.writeSysctl = lib.WriteSysctl
	}
}

// Initialize detects tuning capabilities without snapshotting kernel values for restore.
func (c *TuningController) Initialize() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.ensureInitialized()

	turbo := c.readTurboBoost()
	c.turboAvailable = turbo.Available
	if turbo.Available {
		logger.Info("Tuning controller: turbo boost available (%s), currently %s",
			turbo.Vendor, boolToOnOff(turbo.Enabled))
	}

	logger.Info("Tuning controller initialized")
	return nil
}

// SetTurboBoost enables or disables CPU turbo/performance boost.
func (c *TuningController) SetTurboBoost(enabled bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.ensureInitialized()

	if !c.turboAvailable {
		return fmt.Errorf("turbo/boost control is not available on this system")
	}

	var orig bool
	var origAvailable bool
	if !c.turbo.modified {
		cur := c.readTurboBoost()
		orig = cur.Enabled
		origAvailable = cur.Available
	}

	if err := c.writeTurboBoost(enabled); err != nil {
		return fmt.Errorf("setting turbo boost: %w", err)
	}

	if !c.turbo.recordWrite(orig, origAvailable, enabled) {
		logger.Warning("Tuning controller: turbo boost set to %s, but original state could not be read; skipping restore tracking",
			boolToOnOff(enabled))
	}

	logger.Info("Turbo boost set to %s", boolToOnOff(enabled))
	return nil
}

// writeTrackedSysctl captures a sysctl key's pre-mutation kernel value before the
// first successful write and records the latest agent-written value. Caller must hold c.mu.
func (c *TuningController) writeTrackedSysctl(key string, value int) error {
	c.ensureInitialized()

	state := c.sysctls[key]
	var orig int
	var origErr error
	if !state.modified {
		orig, origErr = c.readSysctlInt(key)
	}

	if err := c.writeSysctl(key, strconv.Itoa(value)); err != nil {
		return err
	}

	if state.recordWrite(orig, origErr == nil, value) {
		c.sysctls[key] = state
	} else {
		logger.Warning("Tuning controller: wrote %s=%d, but original value could not be read (%v); skipping restore tracking",
			key, value, origErr)
	}
	return nil
}

// SetDiskCache writes vm.dirty_* kernel parameters.
func (c *TuningController) SetDiskCache(bgRatio, ratio, writebackCenti, expireCenti int) error {
	if bgRatio < 0 || bgRatio > 100 {
		return fmt.Errorf("dirty_background_ratio must be 0-100, got %d", bgRatio)
	}
	if ratio < 0 || ratio > 100 {
		return fmt.Errorf("dirty_ratio must be 0-100, got %d", ratio)
	}
	if bgRatio > ratio {
		return fmt.Errorf("dirty_background_ratio (%d) must not exceed dirty_ratio (%d)", bgRatio, ratio)
	}
	if writebackCenti < 0 {
		return fmt.Errorf("dirty_writeback_centisecs must be non-negative, got %d", writebackCenti)
	}
	if expireCenti < 0 {
		return fmt.Errorf("dirty_expire_centisecs must be non-negative, got %d", expireCenti)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitialized()

	// Order writes to avoid kernel rejection: dirty_background_ratio must be <= dirty_ratio.
	// If increasing bgRatio above current dirty_ratio, write dirty_ratio first.
	currentDirtyRatio, err := c.readSysctlInt(sysctlDirtyRatio)
	if err != nil || bgRatio > currentDirtyRatio {
		// Write ratio first so bgRatio <= ratio holds at every step.
		if err := c.writeTrackedSysctl(sysctlDirtyRatio, ratio); err != nil {
			return fmt.Errorf("setting dirty_ratio: %w", err)
		}
		if err := c.writeTrackedSysctl(sysctlDirtyBackgroundRatio, bgRatio); err != nil {
			return fmt.Errorf("setting dirty_background_ratio: %w", err)
		}
	} else {
		// Write bgRatio first (safe because bgRatio <= currentDirtyRatio).
		if err := c.writeTrackedSysctl(sysctlDirtyBackgroundRatio, bgRatio); err != nil {
			return fmt.Errorf("setting dirty_background_ratio: %w", err)
		}
		if err := c.writeTrackedSysctl(sysctlDirtyRatio, ratio); err != nil {
			return fmt.Errorf("setting dirty_ratio: %w", err)
		}
	}
	if err := c.writeTrackedSysctl(sysctlDirtyWritebackCenti, writebackCenti); err != nil {
		return fmt.Errorf("setting dirty_writeback_centisecs: %w", err)
	}
	if err := c.writeTrackedSysctl(sysctlDirtyExpireCenti, expireCenti); err != nil {
		return fmt.Errorf("setting dirty_expire_centisecs: %w", err)
	}

	logger.Info("Disk cache updated: bg_ratio=%d, ratio=%d, writeback=%dcs, expire=%dcs",
		bgRatio, ratio, writebackCenti, expireCenti)
	return nil
}

// SetInotifyLimits writes inotify kernel parameters.
func (c *TuningController) SetInotifyLimits(maxWatches, maxInstances, maxEvents int) error {
	if maxWatches < 1 {
		return fmt.Errorf("max_user_watches must be positive, got %d", maxWatches)
	}
	if maxInstances < 1 {
		return fmt.Errorf("max_user_instances must be positive, got %d", maxInstances)
	}
	if maxEvents < 1 {
		return fmt.Errorf("max_queued_events must be positive, got %d", maxEvents)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitialized()

	if err := c.writeTrackedSysctl(sysctlInotifyMaxWatches, maxWatches); err != nil {
		return fmt.Errorf("setting max_user_watches: %w", err)
	}
	if err := c.writeTrackedSysctl(sysctlInotifyMaxInstances, maxInstances); err != nil {
		return fmt.Errorf("setting max_user_instances: %w", err)
	}
	if err := c.writeTrackedSysctl(sysctlInotifyMaxEvents, maxEvents); err != nil {
		return fmt.Errorf("setting max_queued_events: %w", err)
	}

	logger.Info("Inotify limits updated: watches=%d, instances=%d, events=%d",
		maxWatches, maxInstances, maxEvents)
	return nil
}

// Shutdown restores only tuning parameters that this controller modified and
// whose current kernel values still match the last value written by the agent.
func (c *TuningController) Shutdown() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitialized()

	c.restoreTurboBoostLocked()
	c.restoreDirtyRatioPairLocked()

	independentKeys := []string{
		sysctlDirtyWritebackCenti,
		sysctlDirtyExpireCenti,
		sysctlInotifyMaxWatches,
		sysctlInotifyMaxInstances,
		sysctlInotifyMaxEvents,
	}
	for _, key := range independentKeys {
		c.restoreSingleSysctlLocked(key)
	}

	logger.Info("Tuning controller: shutdown complete")
}

func (c *TuningController) restoreTurboBoostLocked() {
	if !c.turbo.modified {
		return
	}
	state := c.turbo
	c.turbo = trackedValue[bool]{}

	cur := c.readTurboBoost()
	if !cur.Available {
		logger.Warning("Tuning: skipping turbo boost restore (control no longer available)")
		return
	}
	if cur.Enabled != state.lastWritten {
		logger.Info("Tuning: skipping turbo boost restore (current=%s differs from last agent value=%s)",
			boolToOnOff(cur.Enabled), boolToOnOff(state.lastWritten))
		return
	}
	if cur.Enabled == state.original {
		logger.Debug("Tuning: turbo boost already at original value (%s)", boolToOnOff(state.original))
		return
	}
	if err := c.writeTurboBoost(state.original); err != nil {
		logger.Error("Tuning: failed to restore turbo boost: %v", err)
		return
	}
	logger.Info("Tuning: turbo boost restored to %s", boolToOnOff(state.original))
}

// evaluateSysctlRestoreLocked reads a tracked sysctl key during shutdown and reports
// its current value, whether the read succeeded, and whether it should be restored.
func (c *TuningController) evaluateSysctlRestoreLocked(key string, state trackedValue[int]) (cur int, haveCur bool, wantRestore bool) {
	if !state.modified {
		return 0, false, false
	}
	v, err := c.readSysctlInt(key)
	if err != nil {
		logger.Error("Tuning: failed to read %s during shutdown, skipping restore: %v", key, err)
		return 0, false, false
	}
	switch {
	case v != state.lastWritten:
		logger.Info("Tuning: skipping %s restore (current=%d differs from last agent value=%d)",
			key, v, state.lastWritten)
		return v, true, false
	case v == state.original:
		logger.Debug("Tuning: %s already at original value (%d)", key, state.original)
		return v, true, false
	default:
		return v, true, true
	}
}

func (c *TuningController) restoreDirtyRatioPairLocked() {
	if len(c.sysctls) == 0 {
		return
	}
	bgState := c.sysctls[sysctlDirtyBackgroundRatio]
	ratioState := c.sysctls[sysctlDirtyRatio]
	delete(c.sysctls, sysctlDirtyBackgroundRatio)
	delete(c.sysctls, sysctlDirtyRatio)

	if !bgState.modified && !ratioState.modified {
		return
	}

	curBG, haveCurBG, wantRestoreBG := c.evaluateSysctlRestoreLocked(sysctlDirtyBackgroundRatio, bgState)
	curRatio, haveCurRatio, wantRestoreRatio := c.evaluateSysctlRestoreLocked(sysctlDirtyRatio, ratioState)

	if !wantRestoreBG && !wantRestoreRatio {
		return
	}

	// Both keys are being restored: preserve dirty_background_ratio <= dirty_ratio at every write.
	if wantRestoreBG && wantRestoreRatio {
		if bgState.original > ratioState.original {
			logger.Warning("Tuning: skipping dirty ratio pair restore (original bg=%d exceeds original ratio=%d)",
				bgState.original, ratioState.original)
			return
		}
		if bgState.original > curRatio {
			if curBG > ratioState.original {
				logger.Warning("Tuning: skipping dirty ratio pair restore (current bg=%d exceeds original ratio=%d)",
					curBG, ratioState.original)
				return
			}
			if err := c.writeSysctl(sysctlDirtyRatio, strconv.Itoa(ratioState.original)); err != nil {
				logger.Error("Tuning: failed to restore %s to %d (skipping %s to preserve invariant): %v",
					sysctlDirtyRatio, ratioState.original, sysctlDirtyBackgroundRatio, err)
				return
			}
			logger.Info("Tuning: %s restored to %d", sysctlDirtyRatio, ratioState.original)

			if err := c.writeSysctl(sysctlDirtyBackgroundRatio, strconv.Itoa(bgState.original)); err != nil {
				logger.Error("Tuning: failed to restore %s to %d: %v",
					sysctlDirtyBackgroundRatio, bgState.original, err)
				return
			}
			logger.Info("Tuning: %s restored to %d", sysctlDirtyBackgroundRatio, bgState.original)
			return
		}

		if err := c.writeSysctl(sysctlDirtyBackgroundRatio, strconv.Itoa(bgState.original)); err != nil {
			logger.Error("Tuning: failed to restore %s to %d: %v",
				sysctlDirtyBackgroundRatio, bgState.original, err)
			if curBG > ratioState.original {
				logger.Warning("Tuning: skipping %s restore to %d (current %s=%d exceeds it)",
					sysctlDirtyRatio, ratioState.original, sysctlDirtyBackgroundRatio, curBG)
				return
			}
		} else {
			logger.Info("Tuning: %s restored to %d", sysctlDirtyBackgroundRatio, bgState.original)
		}

		if err := c.writeSysctl(sysctlDirtyRatio, strconv.Itoa(ratioState.original)); err != nil {
			logger.Error("Tuning: failed to restore %s to %d: %v",
				sysctlDirtyRatio, ratioState.original, err)
			return
		}
		logger.Info("Tuning: %s restored to %d", sysctlDirtyRatio, ratioState.original)
		return
	}

	// Only vm.dirty_background_ratio is being restored: verify against current vm.dirty_ratio.
	if wantRestoreBG {
		if !haveCurRatio {
			cur, err := c.readSysctlInt(sysctlDirtyRatio)
			if err != nil {
				logger.Warning("Tuning: skipping %s restore because %s could not be read: %v",
					sysctlDirtyBackgroundRatio, sysctlDirtyRatio, err)
				return
			}
			curRatio = cur
		}
		if bgState.original > curRatio {
			logger.Warning("Tuning: skipping %s restore to %d (exceeds current %s=%d)",
				sysctlDirtyBackgroundRatio, bgState.original, sysctlDirtyRatio, curRatio)
			return
		}
		if err := c.writeSysctl(sysctlDirtyBackgroundRatio, strconv.Itoa(bgState.original)); err != nil {
			logger.Error("Tuning: failed to restore %s to %d: %v",
				sysctlDirtyBackgroundRatio, bgState.original, err)
			return
		}
		logger.Info("Tuning: %s restored to %d", sysctlDirtyBackgroundRatio, bgState.original)
		return
	}

	// Only vm.dirty_ratio is being restored: verify against current vm.dirty_background_ratio.
	if !haveCurBG {
		cur, err := c.readSysctlInt(sysctlDirtyBackgroundRatio)
		if err != nil {
			logger.Warning("Tuning: skipping %s restore because %s could not be read: %v",
				sysctlDirtyRatio, sysctlDirtyBackgroundRatio, err)
			return
		}
		curBG = cur
	}
	if curBG > ratioState.original {
		logger.Warning("Tuning: skipping %s restore to %d (current %s=%d exceeds it)",
			sysctlDirtyRatio, ratioState.original, sysctlDirtyBackgroundRatio, curBG)
		return
	}
	if err := c.writeSysctl(sysctlDirtyRatio, strconv.Itoa(ratioState.original)); err != nil {
		logger.Error("Tuning: failed to restore %s to %d: %v",
			sysctlDirtyRatio, ratioState.original, err)
		return
	}
	logger.Info("Tuning: %s restored to %d", sysctlDirtyRatio, ratioState.original)
}

func (c *TuningController) restoreSingleSysctlLocked(key string) {
	if len(c.sysctls) == 0 {
		return
	}
	state, ok := c.sysctls[key]
	if !ok || !state.modified {
		return
	}
	delete(c.sysctls, key)

	if _, _, wantRestore := c.evaluateSysctlRestoreLocked(key, state); !wantRestore {
		return
	}
	if err := c.writeSysctl(key, strconv.Itoa(state.original)); err != nil {
		logger.Error("Tuning: failed to restore %s to %d: %v", key, state.original, err)
		return
	}
	logger.Info("Tuning: %s restored to %d", key, state.original)
}

func boolToOnOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}
