package controllers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

const (
	maxUPSConfigFileSize  = 4 * 1024 * 1024 // 4 MiB
	apcupsdCommandTimeout = 20 * time.Second
	apcupsdStopTimeout    = 10 * time.Second

	defaultUPSCable     = "usb"
	defaultUPSType      = "usb"
	defaultBatteryLevel = 10
	defaultMinutes      = 10
	defaultTimeout      = 0
	defaultNISIP        = "0.0.0.0"

	maxCustomUPSCableLength = 40
	maxUPSDeviceLength      = 200

	defaultApcupsdConfMode os.FileMode = 0o644
	defaultApcupsdCfgMode  os.FileMode = 0o600
	defaultRc6FileMode     os.FileMode = 0o755
	rc6PoweroffCmd                     = "/sbin/poweroff"
	rc6KillpowerCmd                    = "/etc/apcupsd/apccontrol killpower; /sbin/poweroff"
	rc6ApccontrolName                  = "apccontrol"
	rc6KillpowerArg                    = "killpower"
	upsDeviceRedacted                  = "[REDACTED]"
)

var validUPSCables = map[string]bool{
	"usb":    true,
	"simple": true,
	"smart":  true,
	"ether":  true,
	"custom": true,
}

var validUPSTypes = map[string]bool{
	"usb":      true,
	"apcsmart": true,
	"net":      true,
	"snmp":     true,
	"dumb":     true,
	"pcnet":    true,
	"modbus":   true,
}

// UPSConfigOptions configures a UPSConfigController.
// Zero-value fields default to production Unraid paths and command execution.
type UPSConfigOptions struct {
	PluginCfgPath string
	ConfPath      string
	RcScriptPath  string
	Rc6Path       string
	ExecOutput    func(ctx context.Context, cmd string, args ...string) (string, error)
	DaemonAlive   func() bool // whether an apcupsd process exists on the host
	KillDaemon    func()      // kills that process
	StopTimeout   time.Duration
	Now           func() time.Time
	OnUpdated     func()
}

// UPSConfigController manages reading and persistently updating Unraid's
// built-in apcupsd UPS daemon configuration with transactional rollback.
type UPSConfigController struct {
	mu            sync.Mutex
	pluginCfgPath string
	confPath      string
	rcScriptPath  string
	rc6Path       string
	execOutput    func(ctx context.Context, cmd string, args ...string) (string, error)
	daemonAlive   func() bool
	killDaemon    func()
	stopTimeout   time.Duration
	now           func() time.Time
	onUpdated     func()
}

// NewUPSConfigController creates a new UPSConfigController using the provided
// options or Unraid production defaults for zero values.
func NewUPSConfigController(opts UPSConfigOptions) *UPSConfigController {
	pluginCfgPath := opts.PluginCfgPath
	if pluginCfgPath == "" {
		pluginCfgPath = constants.ApcupsdPluginCfg
	}
	confPath := opts.ConfPath
	if confPath == "" {
		confPath = constants.ApcupsdConfPath
	}
	rcScriptPath := opts.RcScriptPath
	if rcScriptPath == "" {
		rcScriptPath = constants.ApcupsdRcScript
	}
	rc6Path := opts.Rc6Path
	if rc6Path == "" {
		rc6Path = constants.Rc6ShutdownScript
	}
	execFn := opts.ExecOutput
	if execFn == nil {
		execFn = lib.ExecCommandOutputWithContext
	}
	daemonAlive := opts.DaemonAlive
	if daemonAlive == nil {
		daemonAlive = func() bool { return len(hostProcessIDs("/proc", "apcupsd")) > 0 }
	}
	killDaemon := opts.KillDaemon
	if killDaemon == nil {
		killDaemon = func() {
			for _, pid := range hostProcessIDs("/proc", "apcupsd") {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	}
	stopTimeout := opts.StopTimeout
	if stopTimeout <= 0 {
		stopTimeout = apcupsdStopTimeout
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &UPSConfigController{
		pluginCfgPath: pluginCfgPath,
		confPath:      confPath,
		rcScriptPath:  rcScriptPath,
		rc6Path:       rc6Path,
		execOutput:    execFn,
		daemonAlive:   daemonAlive,
		killDaemon:    killDaemon,
		stopTimeout:   stopTimeout,
		now:           nowFn,
		onUpdated:     opts.OnUpdated,
	}
}

// SetOnUpdatedIfNil installs a post-mutation callback (such as UPS collector
// refresh) if none was explicitly provided in options.
func (c *UPSConfigController) SetOnUpdatedIfNil(fn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.onUpdated == nil {
		c.onUpdated = fn
	}
}

// GetUPSConfig reads and merges dynamix.apcupsd.cfg, apcupsd.conf, Unraid
// defaults, and live apcupsd running status. Returns ErrUnavailable if neither
// configuration file exists.
func (c *UPSConfigController) GetUPSConfig(ctx context.Context) (*dto.UPSConfig, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	confBytes, confExists, _, err := readRegularFileOptional(c.confPath, maxUPSConfigFileSize)
	if err != nil {
		return nil, fmt.Errorf("failed to read apcupsd.conf: %w", err)
	}

	cfgBytes, cfgExists, _, err := readRegularFileOptional(c.pluginCfgPath, maxUPSConfigFileSize)
	if err != nil {
		return nil, fmt.Errorf("failed to read dynamix.apcupsd.cfg: %w", err)
	}

	if !confExists && !cfgExists {
		return nil, fmt.Errorf("%w: apcupsd configuration not found", ErrUnavailable)
	}

	cfg := mergeUPSConfig(confBytes, confExists, cfgBytes, cfgExists)
	running, err := c.queryDaemonRunning(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to check apcupsd status: %w", err)
	}
	cfg.Running = running
	cfg.Device = maskUPSDevice(cfg.UPSType, cfg.Device)
	cfg.Timestamp = c.now().UTC()
	return cfg, nil
}

type upsFileBackup struct {
	path             string
	existed          bool
	origBytes        []byte
	mode             os.FileMode
	tolerateChmodErr bool
}

// UpdateUPSConfig validates and transactionally applies a partial update to
// Unraid's built-in apcupsd configuration (apcupsd.conf, dynamix.apcupsd.cfg,
// rc.6 killpower hook, and rc.apcupsd daemon lifecycle), rolling back all
// modified files and restarting a previously running daemon on any failure.
func (c *UPSConfigController) UpdateUPSConfig(ctx context.Context, req *dto.UPSConfigUpdateRequest) (*dto.UPSConfig, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateUPSConfigRequest(req); err != nil {
		return nil, err
	}

	c.mu.Lock()
	var onUpdated func()

	updated, err := func() (*dto.UPSConfig, error) {
		defer func() {
			onUpdated = c.onUpdated
			c.mu.Unlock()
		}()

		if err := ctx.Err(); err != nil {
			return nil, err
		}

		unlockPaths := lockConfigPathsDeterministic(c.confPath, c.pluginCfgPath, c.rc6Path)
		defer unlockPaths()

		// Verify required native apcupsd infrastructure before touching daemon or disk.
		confBytes, confExists, confMode, err := readRegularFileOptional(c.confPath, maxUPSConfigFileSize)
		if err != nil {
			return nil, fmt.Errorf("failed to read apcupsd.conf: %w", err)
		}
		if !confExists {
			return nil, fmt.Errorf("%w: native apcupsd.conf not found at %s", ErrUnavailable, c.confPath)
		}
		if confMode == 0 {
			confMode = defaultApcupsdConfMode
		}

		rcInfo, rcErr := os.Stat(c.rcScriptPath)
		if rcErr != nil {
			if os.IsNotExist(rcErr) {
				return nil, fmt.Errorf("%w: apcupsd init script not found at %s", ErrUnavailable, c.rcScriptPath)
			}
			return nil, fmt.Errorf("%w: unable to access apcupsd init script: %v", ErrUnavailable, rcErr)
		}
		if rcInfo.IsDir() {
			return nil, fmt.Errorf("%w: apcupsd init script path is a directory", ErrUnavailable)
		}

		cfgBytes, cfgExists, cfgMode, err := readRegularFileOptional(c.pluginCfgPath, maxUPSConfigFileSize)
		if err != nil {
			return nil, fmt.Errorf("failed to read dynamix.apcupsd.cfg: %w", err)
		}
		if cfgMode == 0 {
			cfgMode = defaultApcupsdCfgMode
		}

		// Pre-flight rc.6 before stopping the daemon so symlink/non-regular/oversized
		// errors abort without disrupting a running apcupsd instance.
		rc6Bytes, rc6Exists, rc6Mode, err := readRegularFileOptional(c.rc6Path, maxUPSConfigFileSize)
		if err != nil {
			return nil, fmt.Errorf("failed to read rc.6: %w", err)
		}
		if rc6Mode == 0 {
			rc6Mode = defaultRc6FileMode
		}

		current := mergeUPSConfig(confBytes, true, cfgBytes, cfgExists)
		target, err := computeTargetUPSConfig(current, req)
		if err != nil {
			return nil, err
		}

		wasRunning, err := c.queryDaemonRunning(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to check apcupsd status before applying configuration: %w", err)
		}
		if wasRunning {
			if stopErr := c.stopDaemon(ctx); stopErr != nil {
				rbCtx := context.WithoutCancel(ctx)
				stillRunning, statusErr := c.queryDaemonRunning(rbCtx)
				if statusErr == nil && stillRunning {
					return nil, fmt.Errorf("failed to stop apcupsd before applying configuration: %w (daemon still running)", stopErr)
				}
				if restartErr := c.startAndVerifyDaemon(rbCtx); restartErr != nil {
					return nil, fmt.Errorf("failed to stop apcupsd before applying configuration: %w (recovery restart failed: %v)", stopErr, restartErr)
				}
				return nil, fmt.Errorf("failed to stop apcupsd before applying configuration: %w (previously running daemon restarted)", stopErr)
			}
		}

		var (
			rollbackStack  []upsFileBackup
			startAttempted bool
		)

		rollback := func(cause error) error {
			// Pass a non-canceled context directly; stopDaemon, queryDaemonRunning, and
			// startAndVerifyDaemon each enforce their own per-command timeout.
			rbCtx := context.WithoutCancel(ctx)

			var rollbackErrs []string

			if startAttempted {
				if stopErr := c.stopDaemon(rbCtx); stopErr != nil {
					running, statusErr := c.queryDaemonRunning(rbCtx)
					if statusErr != nil || running {
						rollbackErrs = append(rollbackErrs, fmt.Sprintf("stop apcupsd: %v", stopErr))
					}
				}
			}

			for i := len(rollbackStack) - 1; i >= 0; i-- {
				b := rollbackStack[i]
				if !b.existed {
					if remErr := os.Remove(b.path); remErr != nil && !os.IsNotExist(remErr) {
						rollbackErrs = append(rollbackErrs, fmt.Sprintf("remove %s: %v", b.path, remErr))
					}
				} else {
					if restErr := writeUPSFileAtomic(b.path, b.origBytes, b.mode, b.tolerateChmodErr); restErr != nil {
						rollbackErrs = append(rollbackErrs, fmt.Sprintf("restore %s: %v", b.path, restErr))
					}
				}
			}

			if wasRunning {
				if startErr := c.startAndVerifyDaemon(rbCtx); startErr != nil {
					rollbackErrs = append(rollbackErrs, fmt.Sprintf("restart previously running apcupsd: %v", startErr))
				}
			}

			if len(rollbackErrs) > 0 {
				return fmt.Errorf("%w (rollback incomplete: %s)", cause, strings.Join(rollbackErrs, "; "))
			}
			return fmt.Errorf("%w (changes rolled back)", cause)
		}

		// Step 1: Atomically update apcupsd.conf.
		patchedConf := patchApcupsdConf(confBytes, target)
		if err := writeUPSFileAtomic(c.confPath, patchedConf, confMode, false); err != nil {
			return nil, rollback(fmt.Errorf("failed to write apcupsd.conf: %w", err))
		}
		rollbackStack = append(rollbackStack, upsFileBackup{
			path:             c.confPath,
			existed:          true,
			origBytes:        confBytes,
			mode:             confMode,
			tolerateChmodErr: false,
		})

		// Step 2: Atomically update dynamix.apcupsd.cfg (creating parent dir if needed).
		if err := os.MkdirAll(filepath.Dir(c.pluginCfgPath), 0o750); err != nil {
			return nil, rollback(fmt.Errorf("failed to create dynamix.apcupsd config directory: %w", err))
		}
		patchedCfg := patchDynamixApcupsdCfg(cfgBytes, target)
		if err := writeUPSFileAtomic(c.pluginCfgPath, patchedCfg, cfgMode, true); err != nil {
			return nil, rollback(fmt.Errorf("failed to write dynamix.apcupsd.cfg: %w", err))
		}
		rollbackStack = append(rollbackStack, upsFileBackup{
			path:             c.pluginCfgPath,
			existed:          cfgExists,
			origBytes:        cfgBytes,
			mode:             cfgMode,
			tolerateChmodErr: true,
		})

		// Step 3: Atomically update rc.6 killpower hook when present.
		if rc6Exists {
			patchedRc6, changed := patchRc6Killpower(rc6Bytes, target.Enabled && target.KillUPS)
			if changed {
				if err := writeUPSFileAtomic(c.rc6Path, patchedRc6, rc6Mode, false); err != nil {
					return nil, rollback(fmt.Errorf("failed to write rc.6: %w", err))
				}
				rollbackStack = append(rollbackStack, upsFileBackup{
					path:             c.rc6Path,
					existed:          true,
					origBytes:        rc6Bytes,
					mode:             rc6Mode,
					tolerateChmodErr: false,
				})
			}
		}

		// Step 4: Start apcupsd when enabled and verify it is actually running.
		if target.Enabled {
			startAttempted = true
			if err := c.startAndVerifyDaemon(ctx); err != nil {
				return nil, rollback(fmt.Errorf("failed to start apcupsd: %w", err))
			}
		}

		refreshed := mergeUPSConfig(patchedConf, true, patchedCfg, true)
		refreshed.Running = target.Enabled
		refreshed.Device = maskUPSDevice(refreshed.UPSType, refreshed.Device)
		refreshed.Timestamp = c.now().UTC()
		return refreshed, nil
	}()

	if err != nil {
		return nil, err
	}
	if onUpdated != nil {
		onUpdated()
	}
	return updated, nil
}

func validateUPSConfigRequest(req *dto.UPSConfigUpdateRequest) error {
	if req == nil || !req.HasUpdates() {
		return fmt.Errorf("%w: at least one field must be provided", ErrInvalidRequest)
	}

	if req.UPSCable != nil && !validUPSCables[*req.UPSCable] {
		return fmt.Errorf("%w: invalid ups_cable %q (must be one of usb, simple, smart, ether, custom)", ErrInvalidRequest, *req.UPSCable)
	}
	if req.UPSType != nil && !validUPSTypes[*req.UPSType] {
		return fmt.Errorf("%w: invalid ups_type %q (must be one of usb, apcsmart, net, snmp, dumb, pcnet, modbus)", ErrInvalidRequest, *req.UPSType)
	}
	if req.BatteryLevel != nil && (*req.BatteryLevel < 0 || *req.BatteryLevel > 100) {
		return fmt.Errorf("%w: battery_level must be between 0 and 100", ErrInvalidRequest)
	}
	if req.Minutes != nil && *req.Minutes < 0 {
		return fmt.Errorf("%w: minutes must be >= 0", ErrInvalidRequest)
	}
	if req.Timeout != nil && *req.Timeout < 0 {
		return fmt.Errorf("%w: timeout must be >= 0", ErrInvalidRequest)
	}
	if req.OverrideUPSCapacity.Set && req.OverrideUPSCapacity.Value != nil && *req.OverrideUPSCapacity.Value < 0 {
		return fmt.Errorf("%w: override_ups_capacity must be >= 0", ErrInvalidRequest)
	}
	if req.CustomUPSCable != nil && *req.CustomUPSCable != "" {
		if err := validateUPSDirectiveValue("custom_ups_cable", *req.CustomUPSCable, maxCustomUPSCableLength); err != nil {
			return err
		}
	}
	if req.Device != nil && *req.Device != "" {
		if err := validateUPSDirectiveValue("device", *req.Device, maxUPSDeviceLength); err != nil {
			return err
		}
	}
	return nil
}

func validateUPSDirectiveValue(field, value string, maxLen int) error {
	if len(value) > maxLen {
		return fmt.Errorf("%w: %s exceeds maximum length of %d characters", ErrInvalidRequest, field, maxLen)
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("%w: %s contains invalid UTF-8", ErrInvalidRequest, field)
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return fmt.Errorf("%w: %s contains disallowed control character", ErrInvalidRequest, field)
		}
		if unicode.IsSpace(r) || r == '\u2028' || r == '\u2029' {
			return fmt.Errorf("%w: %s must not contain whitespace", ErrInvalidRequest, field)
		}
		switch r {
		case '#', '"', '\'', '\\', '`', '$', ';', '|', '&':
			return fmt.Errorf("%w: %s contains disallowed character %q", ErrInvalidRequest, field, r)
		}
	}
	return nil
}

func computeTargetUPSConfig(current *dto.UPSConfig, req *dto.UPSConfigUpdateRequest) (*dto.UPSConfig, error) {
	target := *current
	if current.OverrideUPSCapacity != nil {
		v := *current.OverrideUPSCapacity
		target.OverrideUPSCapacity = &v
	}

	if req.Enabled != nil {
		target.Enabled = *req.Enabled
	}
	if req.UPSCable != nil {
		target.UPSCable = *req.UPSCable
	}
	if req.CustomUPSCable != nil {
		target.CustomUPSCable = *req.CustomUPSCable
	}
	if req.UPSType != nil {
		target.UPSType = *req.UPSType
	}
	if req.Device != nil {
		target.Device = *req.Device
	}
	if req.OverrideUPSCapacity.Set {
		if req.OverrideUPSCapacity.Value == nil {
			target.OverrideUPSCapacity = nil
		} else {
			v := *req.OverrideUPSCapacity.Value
			target.OverrideUPSCapacity = &v
		}
	}
	if req.BatteryLevel != nil {
		target.BatteryLevel = *req.BatteryLevel
	}
	if req.Minutes != nil {
		target.Minutes = *req.Minutes
	}
	if req.Timeout != nil {
		target.Timeout = *req.Timeout
	}
	if req.KillUPS != nil {
		target.KillUPS = *req.KillUPS
	}

	// Cross-field clearing rules matching Unraid WebGUI behavior.
	if target.UPSCable != "custom" {
		target.CustomUPSCable = ""
	}
	if target.UPSType == "usb" {
		target.Device = ""
	}

	// Preserve existing unmasked device credentials on GET-modify-PUT round-trips
	// when the caller echoes back the exact masked value; reject any other use of
	// the [REDACTED] placeholder so it is never written to apcupsd.conf.
	if req.Device != nil && target.UPSType != "usb" && strings.Contains(*req.Device, upsDeviceRedacted) {
		if current.UPSType == target.UPSType &&
			current.Device != "" &&
			!strings.Contains(current.Device, upsDeviceRedacted) &&
			*req.Device == maskUPSDevice(target.UPSType, current.Device) {
			target.Device = current.Device
		} else {
			return nil, fmt.Errorf("%w: device must not contain %s placeholder", ErrInvalidRequest, upsDeviceRedacted)
		}
	}

	// Cross-field validation on merged state.
	if !validUPSCables[target.UPSCable] {
		return nil, fmt.Errorf("%w: invalid effective ups_cable %q", ErrInvalidRequest, target.UPSCable)
	}
	if !validUPSTypes[target.UPSType] {
		return nil, fmt.Errorf("%w: invalid effective ups_type %q", ErrInvalidRequest, target.UPSType)
	}
	if target.UPSCable == "custom" {
		if strings.TrimSpace(target.CustomUPSCable) == "" {
			return nil, fmt.Errorf("%w: custom_ups_cable is required when ups_cable is \"custom\"", ErrInvalidRequest)
		}
		if err := validateUPSDirectiveValue("custom_ups_cable", target.CustomUPSCable, maxCustomUPSCableLength); err != nil {
			return nil, err
		}
	}
	if target.UPSType != "usb" {
		// An empty DEVICE makes apcupsd autodetect a MODBUS UPS over USB.
		if strings.TrimSpace(target.Device) == "" && target.UPSType != "modbus" {
			return nil, fmt.Errorf("%w: device is required when ups_type is %q", ErrInvalidRequest, target.UPSType)
		}
		if err := validateUPSDirectiveValue("device", target.Device, maxUPSDeviceLength); err != nil {
			return nil, err
		}
	}
	if target.BatteryLevel < 0 || target.BatteryLevel > 100 {
		return nil, fmt.Errorf("%w: battery_level must be between 0 and 100", ErrInvalidRequest)
	}
	if target.Minutes < 0 {
		return nil, fmt.Errorf("%w: minutes must be >= 0", ErrInvalidRequest)
	}
	if target.Timeout < 0 {
		return nil, fmt.Errorf("%w: timeout must be >= 0", ErrInvalidRequest)
	}
	if target.OverrideUPSCapacity != nil && *target.OverrideUPSCapacity < 0 {
		return nil, fmt.Errorf("%w: override_ups_capacity must be >= 0", ErrInvalidRequest)
	}

	return &target, nil
}

func lockConfigPathsDeterministic(paths ...string) func() {
	type lockTarget struct {
		key  string
		path string
	}
	seen := make(map[string]bool, len(paths))
	targets := make([]lockTarget, 0, len(paths))
	for _, p := range paths {
		if p == "" {
			continue
		}
		key := lib.ConfigFileLockKey(p)
		if seen[key] {
			continue
		}
		seen[key] = true
		targets = append(targets, lockTarget{key: key, path: p})
	}
	sort.Slice(targets, func(i, j int) bool {
		return targets[i].key < targets[j].key
	})

	unlocks := make([]func(), 0, len(targets))
	for _, t := range targets {
		unlocks = append(unlocks, lib.LockConfigFilePath(t.path))
	}
	return func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}
}

func maskUPSDevice(upsType, device string) string {
	if device == "" {
		return ""
	}
	switch upsType {
	case "pcnet":
		// apcupsd pcnet format: ipaddr:username:passphrase[:port] (with optional [ipv6])
		fields := splitUPSDeviceFields(device)
		if len(fields) < 3 {
			return device
		}
		if len(fields) == 4 && isValidPortSegment(fields[3]) {
			return strings.Join([]string{fields[0], fields[1], upsDeviceRedacted, fields[3]}, ":")
		}
		return strings.Join([]string{fields[0], fields[1], upsDeviceRedacted}, ":")
	case "snmp":
		// apcupsd snmp format: hostname:port:vendor:community[...] (with optional [ipv6])
		fields := splitUPSDeviceFields(device)
		if len(fields) < 4 {
			return device
		}
		return strings.Join([]string{fields[0], fields[1], fields[2], upsDeviceRedacted}, ":")
	default:
		return device
	}
}

func splitUPSDeviceFields(device string) []string {
	if strings.HasPrefix(device, "[") {
		if closeIdx := strings.IndexByte(device, ']'); closeIdx > 0 {
			host := device[:closeIdx+1]
			rest := device[closeIdx+1:]
			if rest == "" {
				return []string{host}
			}
			if strings.HasPrefix(rest, ":") {
				return append([]string{host}, strings.Split(rest[1:], ":")...)
			}
		}
	}
	return strings.Split(device, ":")
}

func isValidPortSegment(seg string) bool {
	if seg == "" {
		return false
	}
	port, err := strconv.Atoi(seg)
	return err == nil && port >= 1 && port <= 65535
}

// queryDaemonRunning asks rc.apcupsd, which only looks for the PID file, and then
// checks for the process: "rc.apcupsd stop" deletes the file of a live daemon.
func (c *UPSConfigController) queryDaemonRunning(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	info, err := os.Stat(c.rcScriptPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("unable to stat %s: %w", c.rcScriptPath, err)
	}
	if info.IsDir() {
		return false, nil
	}
	cmdCtx, cancel := context.WithTimeout(ctx, apcupsdCommandTimeout)
	defer cancel()

	out, err := c.execOutput(cmdCtx, c.rcScriptPath, "status")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		if cmdErr := cmdCtx.Err(); cmdErr != nil {
			return false, cmdErr
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
			errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
			return false, err
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code := exitErr.ExitCode()
			if code == 1 || code == 3 {
				return c.daemonAlive(), nil
			}
			return false, fmt.Errorf("rc.apcupsd status exited with code %d: %w", code, err)
		}
		lower := strings.ToLower(out)
		if strings.Contains(lower, "not running") || strings.Contains(lower, "stopped") {
			return c.daemonAlive(), nil
		}
		return false, fmt.Errorf("rc.apcupsd status failed: %w", err)
	}
	lower := strings.ToLower(out)
	if strings.Contains(lower, "not running") || strings.Contains(lower, "stopped") {
		return c.daemonAlive(), nil
	}
	return true, nil
}

func (c *UPSConfigController) stopDaemon(ctx context.Context) error {
	// Always finish a stop once it has begun: an interrupted one could leave a
	// daemon that exits after the recovery check has seen it running.
	cmdCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), apcupsdCommandTimeout)
	defer cancel()

	_, err := c.execOutput(cmdCtx, c.rcScriptPath, "stop")
	if err != nil {
		c.waitForDaemonExit(c.stopTimeout)
		return fmt.Errorf("rc.apcupsd stop failed: %w", err)
	}
	// The script exits 0 after 0.1 s even if the daemon has not exited yet. Kill a
	// daemon that ignores the signal: if it exited later, nothing would restart it.
	if c.waitForDaemonExit(c.stopTimeout) {
		return nil
	}
	logger.Warning("UPS: apcupsd did not stop within %v, killing it", c.stopTimeout)
	c.killDaemon()
	if !c.waitForDaemonExit(c.stopTimeout) {
		return errors.New("apcupsd did not exit after it was killed")
	}
	return nil
}

// waitForDaemonExit ignores request cancellation because the daemon has already
// been told to stop.
func (c *UPSConfigController) waitForDaemonExit(timeout time.Duration) bool {
	for deadline := time.Now().Add(timeout); c.daemonAlive(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			return false
		}
	}
	return true
}

// hostProcessIDs lists the processes with the given name that share init's mount
// namespace. Containers never do, even with --pid=host.
func hostProcessIDs(root, name string) []int {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	host, err := os.Readlink(filepath.Join(root, "1", "ns", "mnt"))
	if err != nil {
		return nil
	}
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		comm, err := os.ReadFile(filepath.Join(dir, "comm")) // #nosec G304 -- fixed /proc path with a numeric PID
		if err != nil || strings.TrimSpace(string(comm)) != name {
			continue
		}
		if ns, err := os.Readlink(filepath.Join(dir, "ns", "mnt")); err == nil && ns == host {
			pids = append(pids, pid)
		}
	}
	return pids
}

func (c *UPSConfigController) startAndVerifyDaemon(ctx context.Context) error {
	cmdCtx, cancel := context.WithTimeout(ctx, apcupsdCommandTimeout)
	defer cancel()

	out, err := c.execOutput(cmdCtx, c.rcScriptPath, "start")
	if err != nil {
		return fmt.Errorf("rc.apcupsd start failed: %w", err)
	}
	if strings.Contains(strings.ToLower(out), "failed") {
		return fmt.Errorf("rc.apcupsd start reported failure: %s", strings.TrimSpace(out))
	}
	running, statusErr := c.queryDaemonRunning(ctx)
	if statusErr != nil {
		return fmt.Errorf("failed to verify apcupsd status after start: %w", statusErr)
	}
	if !running {
		return fmt.Errorf("apcupsd is not running after rc.apcupsd start")
	}
	return nil
}

func readRegularFileOptional(path string, maxSize int64) ([]byte, bool, os.FileMode, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, 0, nil
		}
		return nil, false, 0, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, false, 0, fmt.Errorf("refusing to access symlink: %s", path)
	}
	if info.IsDir() {
		return nil, false, 0, fmt.Errorf("path is a directory: %s", path)
	}
	if !info.Mode().IsRegular() {
		return nil, false, 0, fmt.Errorf("refusing to access non-regular file: %s", path)
	}

	// #nosec G304 -- path is a controller-configured Unraid apcupsd file verified via Lstat
	f, err := os.Open(path)
	if err != nil {
		return nil, false, 0, err
	}
	defer func() {
		_ = f.Close()
	}()

	stat, err := f.Stat()
	if err != nil {
		return nil, false, 0, err
	}
	if !os.SameFile(info, stat) {
		return nil, false, 0, fmt.Errorf("file changed during open: %s", path)
	}
	if !stat.Mode().IsRegular() {
		return nil, false, 0, fmt.Errorf("refusing to read non-regular file: %s", path)
	}
	if stat.Size() > maxSize {
		return nil, false, 0, fmt.Errorf("file exceeds maximum size of %d bytes: %s", maxSize, path)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return nil, false, 0, err
	}
	if int64(len(data)) > maxSize {
		return nil, false, 0, fmt.Errorf("file exceeds maximum size of %d bytes: %s", maxSize, path)
	}

	return data, true, stat.Mode().Perm(), nil
}

func writeUPSFileAtomic(path string, data []byte, mode os.FileMode, tolerateChmodErr bool) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".upscfg.tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		if !tolerateChmodErr {
			_ = tmp.Close()
			return fmt.Errorf("chmod %o failed: %w", mode, err)
		}
		logger.Debug("UPSConfig: Unable to set file mode %o on %s (tolerable on FAT32): %v", mode, tmpPath, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false

	if err := syncUPSParentDir(dir); err != nil {
		logger.Debug("UPSConfig: Unable to sync directory %s (tolerable on unsupported filesystems): %v", dir, err)
	}
	return nil
}

func syncUPSParentDir(dir string) error {
	// #nosec G304 -- dir is filepath.Dir of a validated apcupsd config path
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

func patchApcupsdConf(orig []byte, target *dto.UPSConfig) []byte {
	defaultEOL := "\n"
	if bytes.Contains(orig, []byte("\r\n")) {
		defaultEOL = "\r\n"
	}

	cableDirective := target.UPSCable
	if target.UPSCable == "custom" {
		cableDirective = target.CustomUPSCable
	}

	orderedKeys := []string{"UPSCABLE", "UPSTYPE", "DEVICE", "BATTERYLEVEL", "MINUTES", "TIMEOUT"}
	updates := map[string]string{
		"UPSCABLE":     cableDirective,
		"UPSTYPE":      target.UPSType,
		"DEVICE":       target.Device,
		"BATTERYLEVEL": strconv.Itoa(target.BatteryLevel),
		"MINUTES":      strconv.Itoa(target.Minutes),
		"TIMEOUT":      strconv.Itoa(target.Timeout),
	}

	lines := splitTextLines(orig)
	var out bytes.Buffer
	out.Grow(len(orig) + 128)

	written := make(map[string]bool, len(updates))
	hasNISIP := false

	for _, line := range lines {
		trimmed := strings.TrimSpace(line.raw)
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			key, _, commentSuffix := splitApcupsdDirectiveParts(trimmed)
			if key == "NISIP" {
				hasNISIP = true
			}
			if val, managed := updates[key]; managed {
				if written[key] {
					continue
				}
				out.WriteString(key)
				if val != "" {
					out.WriteByte(' ')
					out.WriteString(val)
				}
				out.WriteString(commentSuffix)
				out.WriteString(line.eol)
				written[key] = true
				continue
			}
		}
		out.WriteString(line.raw)
		out.WriteString(line.eol)
	}

	appendLine := func(key, val string) {
		if out.Len() > 0 {
			b := out.Bytes()
			if b[len(b)-1] != '\n' {
				out.WriteString(defaultEOL)
			}
		}
		out.WriteString(key)
		if val != "" {
			out.WriteByte(' ')
			out.WriteString(val)
		}
		out.WriteString(defaultEOL)
	}

	for _, key := range orderedKeys {
		if !written[key] {
			appendLine(key, updates[key])
		}
	}
	if !hasNISIP {
		appendLine("NISIP", defaultNISIP)
	}

	return out.Bytes()
}

func patchDynamixApcupsdCfg(orig []byte, target *dto.UPSConfig) []byte {
	defaultEOL := "\n"
	if bytes.Contains(orig, []byte("\r\n")) {
		defaultEOL = "\r\n"
	}

	serviceVal := "disable"
	if target.Enabled {
		serviceVal = "enable"
	}
	killUPSVal := "no"
	if target.KillUPS {
		killUPSVal = "yes"
	}
	overrideVal := ""
	if target.OverrideUPSCapacity != nil {
		overrideVal = strconv.Itoa(*target.OverrideUPSCapacity)
	}

	orderedKeys := []string{
		"SERVICE",
		"UPSCABLE",
		"CUSTOMUPSCABLE",
		"UPSTYPE",
		"DEVICE",
		"OVERRIDE_UPS_CAPACITY",
		"BATTERYLEVEL",
		"MINUTES",
		"TIMEOUT",
		"KILLUPS",
	}
	updates := map[string]string{
		"SERVICE":               serviceVal,
		"UPSCABLE":              target.UPSCable,
		"CUSTOMUPSCABLE":        target.CustomUPSCable,
		"UPSTYPE":               target.UPSType,
		"DEVICE":                target.Device,
		"OVERRIDE_UPS_CAPACITY": overrideVal,
		"BATTERYLEVEL":          strconv.Itoa(target.BatteryLevel),
		"MINUTES":               strconv.Itoa(target.Minutes),
		"TIMEOUT":               strconv.Itoa(target.Timeout),
		"KILLUPS":               killUPSVal,
	}

	lines := splitTextLines(orig)
	var out bytes.Buffer
	out.Grow(len(orig) + 256)

	written := make(map[string]bool, len(updates))
	for _, line := range lines {
		if key, ok := parseDynamixLineKey(line.raw); ok {
			if val, managed := updates[key]; managed {
				if written[key] {
					continue
				}
				out.WriteString(key)
				out.WriteString(`="`)
				out.WriteString(val)
				out.WriteByte('"')
				out.WriteString(line.eol)
				written[key] = true
				continue
			}
		}
		out.WriteString(line.raw)
		out.WriteString(line.eol)
	}

	for _, key := range orderedKeys {
		if written[key] {
			continue
		}
		if out.Len() > 0 {
			b := out.Bytes()
			if b[len(b)-1] != '\n' {
				out.WriteString(defaultEOL)
			}
		}
		out.WriteString(key)
		out.WriteString(`="`)
		out.WriteString(updates[key])
		out.WriteByte('"')
		out.WriteString(defaultEOL)
	}

	return out.Bytes()
}

func matchRc6PoweroffLine(raw string) (int, bool) {
	i := 0
	for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t') {
		i++
	}
	rest := raw[i:]
	if rest == "" || rest[0] == '#' {
		return -1, false
	}

	// Accept Unraid's "run /sbin/poweroff" wrapper in addition to standalone "/sbin/poweroff".
	if strings.HasPrefix(rest, "run") && len(rest) > 3 && (rest[3] == ' ' || rest[3] == '\t') {
		i += 3
		for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t') {
			i++
		}
		rest = raw[i:]
	}

	if !strings.HasPrefix(rest, rc6PoweroffCmd) {
		return -1, false
	}
	after := rest[len(rc6PoweroffCmd):]
	if after != "" && after[0] != ' ' && after[0] != '\t' {
		return -1, false
	}
	return i, true
}

func splitShellInlineComment(raw string) (string, string) {
	inSingle := false
	inDouble := false
	escaped := false

	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && !inSingle {
			escaped = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if ch == '#' && !inSingle && !inDouble {
			if i == 0 || raw[i-1] == ' ' || raw[i-1] == '\t' ||
				raw[i-1] == ';' || raw[i-1] == '&' || raw[i-1] == '|' ||
				raw[i-1] == '(' || raw[i-1] == ')' {
				return raw[:i], raw[i:]
			}
		}
	}
	return raw, ""
}

func splitShellCommandSegments(code string) []string {
	var segments []string
	start := 0
	inSingle := false
	inDouble := false
	escaped := false

	for i := 0; i < len(code); i++ {
		ch := code[i]
		if escaped {
			escaped = false
			continue
		}
		if ch == '\\' && !inSingle {
			escaped = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if !inSingle && !inDouble && (ch == ';' || ch == '&' || ch == '|') {
			segments = append(segments, code[start:i])
			start = i + 1
		}
	}
	if start <= len(code) {
		segments = append(segments, code[start:])
	}
	return segments
}

func tokenizeShellWords(segment string) []string {
	var words []string
	var cur strings.Builder
	inToken := false
	inSingle := false
	inDouble := false
	escaped := false

	for i := 0; i < len(segment); i++ {
		ch := segment[i]
		if escaped {
			cur.WriteByte(ch)
			inToken = true
			escaped = false
			continue
		}
		if ch == '\\' && !inSingle {
			escaped = true
			inToken = true
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			inToken = true
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			inToken = true
			continue
		}
		if !inSingle && !inDouble && (ch == ' ' || ch == '\t') {
			if inToken {
				words = append(words, cur.String())
				cur.Reset()
				inToken = false
			}
			continue
		}
		cur.WriteByte(ch)
		inToken = true
	}
	if inToken {
		words = append(words, cur.String())
	}
	return words
}

func isShellAssignmentWord(word string) bool {
	eq := strings.IndexByte(word, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		ch := word[i]
		isLetter := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_'
		isDigit := ch >= '0' && ch <= '9'
		if !isLetter && (i == 0 || !isDigit) {
			return false
		}
	}
	return true
}

func hasRc6KillpowerInvocation(code string) bool {
	for _, seg := range splitShellCommandSegments(code) {
		words := tokenizeShellWords(seg)
		idx := 0
		for idx < len(words) {
			w := words[idx]
			switch w {
			case "if", "elif", "then", "else", "do", "!", "run", "exec":
				idx++
				continue
			}
			if isShellAssignmentWord(w) {
				idx++
				continue
			}
			break
		}
		if idx >= len(words) {
			continue
		}
		cmd := words[idx]
		if cmd == rc6ApccontrolName || strings.HasSuffix(cmd, "/"+rc6ApccontrolName) {
			for _, arg := range words[idx+1:] {
				if arg == rc6KillpowerArg {
					return true
				}
			}
		}
	}
	return false
}

func patchRc6Killpower(orig []byte, enableKillpower bool) ([]byte, bool) {
	lines := splitTextLines(orig)
	if len(lines) == 0 {
		return orig, false
	}

	if enableKillpower {
		for _, line := range lines {
			code, _ := splitShellInlineComment(line.raw)
			if strings.TrimSpace(code) == "" {
				continue
			}
			if hasRc6KillpowerInvocation(code) {
				return orig, false
			}
		}

		var out bytes.Buffer
		out.Grow(len(orig) + 64)
		changed := false
		for _, line := range lines {
			if idx, ok := matchRc6PoweroffLine(line.raw); ok {
				out.WriteString(line.raw[:idx])
				out.WriteString(rc6KillpowerCmd)
				out.WriteString(line.raw[idx+len(rc6PoweroffCmd):])
				out.WriteString(line.eol)
				changed = true
				continue
			}
			out.WriteString(line.raw)
			out.WriteString(line.eol)
		}
		if !changed {
			return orig, false
		}
		return out.Bytes(), true
	}

	var out bytes.Buffer
	out.Grow(len(orig))
	changed := false
	for _, line := range lines {
		code, comment := splitShellInlineComment(line.raw)
		if strings.TrimSpace(code) != "" && strings.Contains(code, rc6KillpowerCmd) {
			replaced := strings.ReplaceAll(code, rc6KillpowerCmd, rc6PoweroffCmd)
			if replaced != code {
				changed = true
			}
			out.WriteString(replaced)
			out.WriteString(comment)
			out.WriteString(line.eol)
			continue
		}
		out.WriteString(line.raw)
		out.WriteString(line.eol)
	}
	if !changed {
		return orig, false
	}
	return out.Bytes(), true
}

func mergeUPSConfig(confBytes []byte, confExists bool, cfgBytes []byte, cfgExists bool) *dto.UPSConfig {
	cfg := &dto.UPSConfig{
		Enabled:      false,
		UPSCable:     defaultUPSCable,
		UPSType:      defaultUPSType,
		Device:       "",
		BatteryLevel: defaultBatteryLevel,
		Minutes:      defaultMinutes,
		Timeout:      defaultTimeout,
		KillUPS:      false,
	}

	if confExists {
		confMap := parseApcupsdConf(confBytes)
		if v, ok := confMap["UPSCABLE"]; ok && v != "" {
			if validUPSCables[v] && v != "custom" {
				cfg.UPSCable = v
				cfg.CustomUPSCable = ""
			} else {
				cfg.UPSCable = "custom"
				cfg.CustomUPSCable = v
			}
		}
		if v, ok := confMap["UPSTYPE"]; ok && v != "" {
			cfg.UPSType = v
		}
		if v, ok := confMap["DEVICE"]; ok {
			cfg.Device = v
		}
		if v, ok := confMap["BATTERYLEVEL"]; ok {
			if n, err := strconv.Atoi(v); err == nil {
				cfg.BatteryLevel = n
			}
		}
		if v, ok := confMap["MINUTES"]; ok {
			if n, err := strconv.Atoi(v); err == nil {
				cfg.Minutes = n
			}
		}
		if v, ok := confMap["TIMEOUT"]; ok {
			if n, err := strconv.Atoi(v); err == nil {
				cfg.Timeout = n
			}
		}
		cfg.NISIP = confMap["NISIP"]
		cfg.NetServer = confMap["NETSERVER"]
		cfg.UPSName = confMap["UPSNAME"]
		cfg.ModelName = confMap["MODELNAME"]
	}

	if cfgExists {
		iniMap := parseDynamixCfg(cfgBytes)
		if v, ok := iniMap["SERVICE"]; ok {
			cfg.Enabled = strings.EqualFold(v, "enable")
		}
		if v, ok := iniMap["UPSCABLE"]; ok && v != "" {
			cfg.UPSCable = v
			if v != "custom" {
				cfg.CustomUPSCable = ""
			}
		}
		if v, ok := iniMap["CUSTOMUPSCABLE"]; ok {
			if cfg.UPSCable == "custom" {
				cfg.CustomUPSCable = v
			} else {
				cfg.CustomUPSCable = ""
			}
		}
		if v, ok := iniMap["UPSTYPE"]; ok && v != "" {
			cfg.UPSType = v
		}
		if v, ok := iniMap["DEVICE"]; ok {
			cfg.Device = v
		}
		if v, ok := iniMap["OVERRIDE_UPS_CAPACITY"]; ok {
			if strings.TrimSpace(v) == "" {
				cfg.OverrideUPSCapacity = nil
			} else if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 {
				cfg.OverrideUPSCapacity = &n
			}
		}
		if v, ok := iniMap["BATTERYLEVEL"]; ok {
			if n, err := strconv.Atoi(v); err == nil {
				cfg.BatteryLevel = n
			}
		}
		if v, ok := iniMap["MINUTES"]; ok {
			if n, err := strconv.Atoi(v); err == nil {
				cfg.Minutes = n
			}
		}
		if v, ok := iniMap["TIMEOUT"]; ok {
			if n, err := strconv.Atoi(v); err == nil {
				cfg.Timeout = n
			}
		}
		if v, ok := iniMap["KILLUPS"]; ok {
			cfg.KillUPS = strings.EqualFold(v, "yes")
		}
		if cfg.ModelName == "" {
			if v, ok := iniMap["MODELNAME"]; ok && v != "" {
				cfg.ModelName = v
			}
		}
	}

	if cfg.UPSCable != "custom" {
		cfg.CustomUPSCable = ""
	}
	if cfg.UPSType == "usb" {
		cfg.Device = ""
	}

	return cfg
}

func parseApcupsdConf(data []byte) map[string]string {
	out := make(map[string]string)
	for _, line := range splitTextLines(data) {
		trimmed := strings.TrimSpace(line.raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		key, val := splitApcupsdDirective(trimmed)
		if key != "" {
			out[key] = val
		}
	}
	return out
}

func splitApcupsdDirective(trimmed string) (string, string) {
	key, val, _ := splitApcupsdDirectiveParts(trimmed)
	return key, val
}

func splitApcupsdDirectiveParts(trimmed string) (string, string, string) {
	idx := strings.IndexAny(trimmed, " \t")
	if idx < 0 {
		return trimmed, "", ""
	}
	key := trimmed[:idx]
	rest := trimmed[idx:]
	for i := 1; i < len(rest); i++ {
		if rest[i] == '#' && (rest[i-1] == ' ' || rest[i-1] == '\t') {
			wsStart := i
			for wsStart > 0 && (rest[wsStart-1] == ' ' || rest[wsStart-1] == '\t') {
				wsStart--
			}
			return key, strings.TrimSpace(rest[:wsStart]), rest[wsStart:]
		}
	}
	return key, strings.TrimSpace(rest), ""
}

func parseDynamixLineKey(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
		return "", false
	}
	key, _, ok := strings.Cut(trimmed, "=")
	if !ok {
		return "", false
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return "", false
	}
	return key, true
}

func parseDynamixCfg(data []byte) map[string]string {
	out := make(map[string]string)
	for _, line := range splitTextLines(data) {
		trimmed := strings.TrimSpace(line.raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}
		key, val, ok := strings.Cut(trimmed, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		val = strings.TrimSpace(val)
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		out[key] = val
	}
	return out
}

type textLine struct {
	raw string
	eol string
}

func splitTextLines(data []byte) []textLine {
	if len(data) == 0 {
		return nil
	}
	var lines []textLine
	start := 0
	for i := 0; i < len(data); i++ {
		if data[i] == '\n' {
			if i > start && data[i-1] == '\r' {
				lines = append(lines, textLine{
					raw: string(data[start : i-1]),
					eol: "\r\n",
				})
			} else {
				lines = append(lines, textLine{
					raw: string(data[start:i]),
					eol: "\n",
				})
			}
			start = i + 1
		}
	}
	if start < len(data) {
		lines = append(lines, textLine{
			raw: string(data[start:]),
			eol: "",
		})
	}
	return lines
}
