package controllers

import (
	"fmt"
	"slices"
	"sync"

	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

// CPUController manages CPU scaling governor settings per cpufreq policy/core.
// It lazily records each target's pre-mutation governor immediately before the
// first successful agent write and restores only targets whose current kernel
// governor still matches the last value written by the agent.
type CPUController struct {
	mu        sync.Mutex
	available bool
	governors map[string]trackedValue[string]

	// Injectable kernel I/O helpers for deterministic unit tests.
	readGovernors       func() (map[string]string, error)
	validateGovernor    func(string) error
	writeGovernorTarget func(target, governor string) error
}

// NewCPUController creates a new CPU controller. Call Initialize() to check hardware.
func NewCPUController() *CPUController {
	return &CPUController{
		governors:           make(map[string]trackedValue[string]),
		readGovernors:       lib.ReadCPUGovernors,
		validateGovernor:    lib.ValidateCPUGovernor,
		writeGovernorTarget: lib.WriteCPUGovernorForTarget,
	}
}

func (c *CPUController) ensureInitialized() {
	if c.governors == nil {
		c.governors = make(map[string]trackedValue[string])
	}
	if c.readGovernors == nil {
		c.readGovernors = lib.ReadCPUGovernors
	}
	if c.validateGovernor == nil {
		c.validateGovernor = lib.ValidateCPUGovernor
	}
	if c.writeGovernorTarget == nil {
		c.writeGovernorTarget = lib.WriteCPUGovernorForTarget
	}
}

// Initialize checks whether CPU frequency scaling is available on this system
// without recording current governors for restore on shutdown.
func (c *CPUController) Initialize() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitialized()

	govs, err := c.readGovernors()
	if err != nil || len(govs) == 0 {
		return fmt.Errorf("cpu frequency scaling not available: %w", err)
	}
	targets := sortedMapKeys(govs)
	logger.Info("CPU controller initialized — %d cpufreq policies (first=%s: %s)",
		len(targets), targets[0], govs[targets[0]])
	c.available = true
	return nil
}

// SetGovernor validates and applies the given CPU scaling governor across all
// online cpufreq policies/cores. Each target that succeeds is tracked
// individually so a partial failure still allows Shutdown to restore targets
// that were already updated.
func (c *CPUController) SetGovernor(governor string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitialized()

	if !c.available {
		return fmt.Errorf("cpu frequency scaling is not available on this system")
	}
	if err := c.validateGovernor(governor); err != nil {
		return err
	}

	currentGovs, err := c.readGovernors()
	if err != nil || len(currentGovs) == 0 {
		return fmt.Errorf("setting cpu governor: reading cpufreq policies: %w", err)
	}

	targets := sortedMapKeys(currentGovs)
	for _, target := range targets {
		orig := currentGovs[target]
		if err := c.writeGovernorTarget(target, governor); err != nil {
			return fmt.Errorf("setting cpu governor on %s: %w", target, err)
		}
		state := c.governors[target]
		if state.recordWrite(orig, orig != "", governor) {
			c.governors[target] = state
		}
	}

	logger.Info("CPU governor set to %s across %d policies", governor, len(targets))
	return nil
}

// Shutdown restores the pre-mutation CPU scaling governor per policy/core only
// for targets this controller modified whose current kernel governor still
// equals the last value written by the agent.
func (c *CPUController) Shutdown() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitialized()

	if !c.available || len(c.governors) == 0 {
		return
	}

	tracked := c.governors
	c.governors = make(map[string]trackedValue[string])

	currentGovs, err := c.readGovernors()
	if err != nil {
		logger.Error("CPU control: failed to read current governors during shutdown, skipping restore: %v", err)
		return
	}

	restored := 0
	for _, target := range sortedMapKeys(tracked) {
		state := tracked[target]
		if !state.modified || state.original == "" {
			continue
		}
		cur, ok := currentGovs[target]
		if !ok {
			logger.Warning("CPU control: skipping governor restore for %s (policy no longer present)", target)
			continue
		}
		if cur != state.lastWritten {
			logger.Info("CPU control: skipping governor restore for %s (current=%s differs from last agent value=%s)",
				target, cur, state.lastWritten)
			continue
		}
		if cur == state.original {
			logger.Debug("CPU control: %s governor already at original value (%s)", target, state.original)
			continue
		}
		if err := c.writeGovernorTarget(target, state.original); err != nil {
			logger.Error("CPU control: failed to restore %s governor to %s: %v", target, state.original, err)
			continue
		}
		restored++
		logger.Info("CPU control: restored %s governor to %s", target, state.original)
	}
	logger.Info("CPU control: shutdown complete (%d policies restored)", restored)
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
