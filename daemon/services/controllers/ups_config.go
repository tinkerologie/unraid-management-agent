package controllers

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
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
	rc6ApccontrolSubstring             = "apccontrol"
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
	cfg.Running = c.isRunning(ctx)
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

		wasRunning := c.isRunning(ctx)
		if wasRunning {
			if err := c.stopDaemon(ctx); err != nil {
				return nil, fmt.Errorf("failed to stop apcupsd before applying configuration: %w", err)
			}
		}

		var (
			rollbackStack  []upsFileBackup
			startAttempted bool
		)

		rollback := func(cause error) error {
			// Pass a non-canceled context directly; stopDaemon, isRunning, and
			// startAndVerifyDaemon each enforce their own per-command timeout.
			rbCtx := context.WithoutCancel(ctx)

			var rollbackErrs []string

			if startAttempted {
				if stopErr := c.stopDaemon(rbCtx); stopErr != nil && c.isRunning(rbCtx) {
					rollbackErrs = append(rollbackErrs, fmt.Sprintf("stop apcupsd: %v", stopErr))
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
		if strings.TrimSpace(target.Device) == "" {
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

func (c *UPSConfigController) isRunning(ctx context.Context) bool {
	info, err := os.Stat(c.rcScriptPath)
	if err != nil || info.IsDir() {
		return false
	}
	cmdCtx, cancel := context.WithTimeout(ctx, apcupsdCommandTimeout)
	defer cancel()

	out, err := c.execOutput(cmdCtx, c.rcScriptPath, "status")
	if err != nil {
		return false
	}
	lower := strings.ToLower(out)
	if strings.Contains(lower, "not running") || strings.Contains(lower, "stopped") {
		return false
	}
	return true
}

func (c *UPSConfigController) stopDaemon(ctx context.Context) error {
	cmdCtx, cancel := context.WithTimeout(ctx, apcupsdCommandTimeout)
	defer cancel()

	_, err := c.execOutput(cmdCtx, c.rcScriptPath, "stop")
	if err != nil {
		return fmt.Errorf("rc.apcupsd stop failed: %w", err)
	}
	return nil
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
	if !c.isRunning(ctx) {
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
			key, _ := splitApcupsdDirective(trimmed)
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

func patchRc6Killpower(orig []byte, enableKillpower bool) ([]byte, bool) {
	lines := splitTextLines(orig)
	if len(lines) == 0 {
		return orig, false
	}

	if enableKillpower {
		for _, line := range lines {
			trimmed := strings.TrimSpace(line.raw)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			if strings.Contains(line.raw, rc6ApccontrolSubstring) {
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
		trimmed := strings.TrimSpace(line.raw)
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") && strings.Contains(line.raw, rc6KillpowerCmd) {
			replaced := strings.ReplaceAll(line.raw, rc6KillpowerCmd, rc6PoweroffCmd)
			if replaced != line.raw {
				changed = true
			}
			out.WriteString(replaced)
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
	idx := strings.IndexAny(trimmed, " \t")
	if idx < 0 {
		return trimmed, ""
	}
	key := trimmed[:idx]
	rest := trimmed[idx:]
	for i := 1; i < len(rest); i++ {
		if rest[i] == '#' && (rest[i-1] == ' ' || rest[i-1] == '\t') {
			rest = rest[:i]
			break
		}
	}
	return key, strings.TrimSpace(rest)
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
