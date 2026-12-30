// Package controllers provides control operations for Unraid system resources.
package controllers

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

// mdcmdExec writes a command to /proc/mdcmd directly for zero shell overhead.
// Falls back to the mdcmd binary via ExecCommand if /proc/mdcmd is unavailable.
func (c *ArrayController) mdcmdExec(args ...string) error {
	isAvailable := c.isProcMdcmdAvailable
	if isAvailable == nil {
		isAvailable = lib.IsProcMdcmdAvailable
	}
	if isAvailable() {
		writeFn := c.mdcmdWrite
		if writeFn == nil {
			writeFn = lib.MdcmdWrite
		}
		return writeFn(args...)
	}
	// Capability gate: if neither /proc/mdcmd nor the mdcmd binary is present,
	// return a clear "unavailable" error instead of a cryptic exec failure.
	if err := requireBinary("array", constants.MdcmdBin); err != nil {
		return err
	}
	logger.Debug("Array: /proc/mdcmd not available, falling back to mdcmd binary")
	exec := c.execCommand
	if exec == nil {
		exec = lib.ExecCommand
	}
	_, err := exec(constants.MdcmdBin, args...)
	return err
}

// emcmdSpin sends a disk spin-up or spin-down command via the emhttpd socket
// (primary path, matching the Unraid WebGUI mechanism). Falls back to the
// /proc/mdcmd path when the socket is unavailable so older environments keep working.
// emhttpdKey is the HTTP parameter key (e.g. "cmdSpinup"), mdcmdCmd is the legacy
// mdcmd argument (e.g. "spinup").
func (c *ArrayController) emcmdSpin(emhttpdKey, mdcmdCmd, diskName string) error {
	if strings.IndexFunc(diskName, unicode.IsSpace) >= 0 {
		return fmt.Errorf("invalid disk name %q: must not contain whitespace", diskName)
	}

	isAvailable := c.isEmhttpdAvailable
	if isAvailable == nil {
		isAvailable = lib.IsEmhttpdAvailable
	}
	if isAvailable() {
		params := map[string]string{emhttpdKey: diskName}
		readState := c.readStartState
		if readState == nil {
			readState = lib.ReadStartState
		}
		if state := readState(); state != "" {
			params["startState"] = state
		} else {
			logger.Warning("Array: could not read startState from var.ini; sending spin command without it")
		}
		reqFn := c.emhttpdRequest
		if reqFn == nil {
			reqFn = lib.EmhttpdRequest
		}
		return reqFn(params)
	}
	// Fallback: write directly to /proc/mdcmd (may fail on Unraid 7.3.x)
	logger.Debug("Array: emhttpd socket not available, falling back to /proc/mdcmd for %s %s", mdcmdCmd, diskName)
	return c.mdcmdExec(mdcmdCmd, diskName)
}

// ArrayController provides control operations for the Unraid array.
// It handles array start/stop, parity check operations, and array management commands.
type ArrayController struct {
	ctx                  *domain.Context
	isProcMdcmdAvailable func() bool
	mdcmdWrite           func(...string) error
	execCommand          func(string, ...string) ([]string, error)
	isEmhttpdAvailable   func() bool
	readStartState       func() string
	emhttpdRequest       func(map[string]string) error
}

// NewArrayController creates a new array controller with the given context.
func NewArrayController(ctx *domain.Context) *ArrayController {
	return &ArrayController{
		ctx:                  ctx,
		isProcMdcmdAvailable: lib.IsProcMdcmdAvailable,
		mdcmdWrite:           lib.MdcmdWrite,
		execCommand:          lib.ExecCommand,
		isEmhttpdAvailable:   lib.IsEmhttpdAvailable,
		readStartState:       lib.ReadStartState,
		emhttpdRequest:       lib.EmhttpdRequest,
	}
}

// StartArray starts the Unraid array.
// Uses direct /proc/mdcmd write for zero shell overhead with fallback to mdcmd binary.
func (c *ArrayController) StartArray() error {
	logger.Info("Array: Starting array...")

	// Hold the slot assignment lock while the md driver starts, so no slot
	// change can pass its stopped-array check in the meantime.
	defer lib.LockConfigFilePath(lib.EmhttpdSocket)()

	if err := c.mdcmdExec("start"); err != nil {
		logger.Error("Array: Failed to start array: %v", err)
		return fmt.Errorf("failed to start array: %w", err)
	}

	logger.Info("Array: Array started successfully")
	return nil
}

// StopArray stops the Unraid array.
// Uses direct /proc/mdcmd write for zero shell overhead with fallback to mdcmd binary.
func (c *ArrayController) StopArray() error {
	logger.Info("Array: Stopping array...")

	// Wait for a slot change in progress, but do not hold the lock during a stop
	// that may be slow: slot changes are refused until the array is stopped.
	lib.LockConfigFilePath(lib.EmhttpdSocket)()

	if err := c.mdcmdExec("stop"); err != nil {
		logger.Error("Array: Failed to stop array: %v", err)
		return fmt.Errorf("failed to stop array: %w", err)
	}

	logger.Info("Array: Array stopped successfully")
	return nil
}

// StartParityCheck starts a parity check.
// Uses direct /proc/mdcmd write for zero shell overhead with fallback to mdcmd binary.
func (c *ArrayController) StartParityCheck(correcting bool) error {
	logger.Info("Array: Starting parity check (correcting: %v)...", correcting)

	var err error
	if correcting {
		err = c.mdcmdExec("check", "CORRECT")
	} else {
		err = c.mdcmdExec("check", "NOCORRECT")
	}
	if err != nil {
		logger.Error("Array: Failed to start parity check: %v", err)
		return fmt.Errorf("failed to start parity check: %w", err)
	}

	logger.Info("Array: Parity check started successfully")
	return nil
}

// StopParityCheck stops a running parity check.
// Uses direct /proc/mdcmd write for zero shell overhead with fallback to mdcmd binary.
func (c *ArrayController) StopParityCheck() error {
	logger.Info("Array: Stopping parity check...")

	if err := c.mdcmdExec("nocheck"); err != nil {
		logger.Error("Array: Failed to stop parity check: %v", err)
		return fmt.Errorf("failed to stop parity check: %w", err)
	}

	logger.Info("Array: Parity check stopped successfully")
	return nil
}

// PauseParityCheck pauses a running parity check.
// Uses direct /proc/mdcmd write for zero shell overhead with fallback to mdcmd binary.
func (c *ArrayController) PauseParityCheck() error {
	logger.Info("Array: Pausing parity check...")

	if err := c.mdcmdExec("pause"); err != nil {
		logger.Error("Array: Failed to pause parity check: %v", err)
		return fmt.Errorf("failed to pause parity check: %w", err)
	}

	logger.Info("Array: Parity check paused successfully")
	return nil
}

// ResumeParityCheck resumes a paused parity check.
// Uses direct /proc/mdcmd write for zero shell overhead with fallback to mdcmd binary.
func (c *ArrayController) ResumeParityCheck() error {
	logger.Info("Array: Resuming parity check...")

	if err := c.mdcmdExec("resume"); err != nil {
		logger.Error("Array: Failed to resume parity check: %v", err)
		return fmt.Errorf("failed to resume parity check: %w", err)
	}

	logger.Info("Array: Parity check resumed successfully")
	return nil
}

// SpinDownDisk spins down a specific disk.
// Uses the emhttpd socket command (matching the Unraid WebGUI), falling back to
// /proc/mdcmd when the socket is unavailable.
func (c *ArrayController) SpinDownDisk(diskName string) error {
	logger.Info("Array: Spinning down disk %s...", diskName)

	if err := c.emcmdSpin("cmdSpindown", "spindown", diskName); err != nil {
		logger.Error("Array: Failed to spin down disk %s: %v", diskName, err)
		return fmt.Errorf("failed to spin down disk: %w", err)
	}

	logger.Info("Array: Disk %s spun down successfully", diskName)
	return nil
}

// SpinUpDisk spins up a specific disk.
// Uses the emhttpd socket command (matching the Unraid WebGUI), falling back to
// /proc/mdcmd when the socket is unavailable.
func (c *ArrayController) SpinUpDisk(diskName string) error {
	logger.Info("Array: Spinning up disk %s...", diskName)

	if err := c.emcmdSpin("cmdSpinup", "spinup", diskName); err != nil {
		logger.Error("Array: Failed to spin up disk %s: %v", diskName, err)
		return fmt.Errorf("failed to spin up disk: %w", err)
	}

	logger.Info("Array: Disk %s spun up successfully", diskName)
	return nil
}

// ClearDiskStats clears all array disk I/O statistics system-wide.
//
// Mechanism: issues "clearStatistics=true" via the emhttpd Unix socket — the same
// call the Unraid WebUI makes when the user clicks "Clear Stats" on the Main page
// (ArrayOperation.page → ToggleState.php → emcmd clearStatistics=true).  The
// operation is safe and reversible: statistics simply reset to zero and accumulate
// again as normal.
//
// Note: the operation clears ALL disk statistics globally; there is no per-disk
// variant exposed by the emhttpd API.
//
// Capability gate: requires the emhttpd socket (/var/run/emhttpd.socket).
func (c *ArrayController) ClearDiskStats() error {
	logger.Info("Array: Clearing disk statistics...")

	isAvailable := c.isEmhttpdAvailable
	if isAvailable == nil {
		isAvailable = lib.IsEmhttpdAvailable
	}
	if !isAvailable() {
		return fmt.Errorf("array control unavailable: emhttpd socket not found at %s", lib.EmhttpdSocket)
	}

	reqFn := c.emhttpdRequest
	if reqFn == nil {
		reqFn = lib.EmhttpdRequest
	}
	if err := reqFn(map[string]string{"clearStatistics": "true"}); err != nil {
		logger.Error("Array: Failed to clear disk statistics: %v", err)
		return fmt.Errorf("failed to clear disk statistics: %w", err)
	}

	logger.Info("Array: Disk statistics cleared successfully")
	return nil
}
