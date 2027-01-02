package controllers

import (
	"fmt"
	"sync"

	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

// CPUController manages CPU scaling governor settings.
// It lazily records the pre-mutation governor immediately before the first
// successful agent write and restores it on Shutdown only if the kernel still
// holds the last governor written by the agent.
type CPUController struct {
	mu        sync.Mutex
	available bool
	governor  trackedValue[string]

	// Injectable kernel I/O helpers for deterministic unit tests.
	readGovernor     func() (string, error)
	validateGovernor func(string) error
	writeGovernor    func(string) error
}

// NewCPUController creates a new CPU controller. Call Initialize() to check hardware.
func NewCPUController() *CPUController {
	return &CPUController{
		readGovernor:     lib.ReadCPUGovernor,
		validateGovernor: lib.ValidateCPUGovernor,
		writeGovernor:    lib.WriteCPUGovernor,
	}
}

func (c *CPUController) ensureInitialized() {
	if c.readGovernor == nil {
		c.readGovernor = lib.ReadCPUGovernor
	}
	if c.validateGovernor == nil {
		c.validateGovernor = lib.ValidateCPUGovernor
	}
	if c.writeGovernor == nil {
		c.writeGovernor = lib.WriteCPUGovernor
	}
}

// Initialize checks whether CPU frequency scaling is available on this system
// without recording the current governor for restore on shutdown.
func (c *CPUController) Initialize() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitialized()

	gov, err := c.readGovernor()
	if err != nil {
		return fmt.Errorf("cpu frequency scaling not available: %w", err)
	}
	logger.Info("CPU controller initialized — current governor: %s", gov)
	c.available = true
	return nil
}

// SetGovernor validates and applies the given CPU scaling governor to all cores.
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

	var orig string
	var origErr error
	if !c.governor.modified {
		orig, origErr = c.readGovernor()
	}

	if err := c.writeGovernor(governor); err != nil {
		return fmt.Errorf("setting cpu governor: %w", err)
	}

	if !c.governor.recordWrite(orig, origErr == nil && orig != "", governor) {
		logger.Warning("CPU control: governor set to %s, but original governor could not be read (%v); skipping restore tracking",
			governor, origErr)
	}

	logger.Info("CPU governor set to %s", governor)
	return nil
}

// Shutdown restores the pre-mutation CPU scaling governor only if this controller
// modified it and the current kernel governor still equals the last value written.
func (c *CPUController) Shutdown() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ensureInitialized()

	if !c.available || !c.governor.modified || c.governor.original == "" {
		return
	}

	state := c.governor
	c.governor = trackedValue[string]{}

	cur, err := c.readGovernor()
	if err != nil {
		logger.Error("CPU control: failed to read current governor during shutdown, skipping restore: %v", err)
		return
	}
	if cur != state.lastWritten {
		logger.Info("CPU control: skipping governor restore (current=%s differs from last agent value=%s)",
			cur, state.lastWritten)
		return
	}
	if cur == state.original {
		logger.Debug("CPU control: governor already at original value (%s)", state.original)
		return
	}
	if err := c.writeGovernor(state.original); err != nil {
		logger.Error("CPU control: failed to restore governor to %s: %v", state.original, err)
		return
	}
	logger.Info("CPU control: Shutdown complete, governor restored to %s", state.original)
}
