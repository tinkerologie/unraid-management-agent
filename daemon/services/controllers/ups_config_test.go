package controllers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

const sampleApcupsdConf = `## apcupsd.conf v1.1 ##
# General apcupsd configuration
UPSNAME HomeUPS
UPSCABLE usb
UPSTYPE usb
DEVICE
LOCKFILE /var/lock
SCRIPTDIR /etc/apcupsd
PWRFAILDIR /etc/apcupsd
NOLOGINDIR /etc
ONBATTERYDELAY 6
BATTERYLEVEL 5
MINUTES 3
TIMEOUT 0
ANNOY 300
NETSERVER on
NISIP 127.0.0.1
NISPORT 3551
MODELNAME Smart-UPS 1500
CUSTOM_DIRECTIVE keep-me
`

const sampleDynamixApcupsdCfg = `SERVICE="enable"
UPSCABLE="custom"
CUSTOMUPSCABLE="940-0625A"
UPSTYPE="apcsmart"
DEVICE="/dev/ttyS0"
OVERRIDE_UPS_CAPACITY="1200"
BATTERYLEVEL="15"
MINUTES="8"
TIMEOUT="120"
KILLUPS="yes"
EXTRA_KEY="preserve-me"
`

const sampleRc6 = `#!/bin/sh
echo "Shutting down..."
/sbin/poweroff
`

type fakeRcApcupsd struct {
	mu             sync.Mutex
	running        bool
	calls          []string
	failStart      error
	startOutput    string
	failStop       error
	statusOutput   string
	startSilentDie bool
}

func (f *fakeRcApcupsd) exec(_ context.Context, _ string, args ...string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	action := ""
	if len(args) > 0 {
		action = args[0]
	}
	f.calls = append(f.calls, action)

	switch action {
	case "status":
		if f.statusOutput != "" {
			return f.statusOutput, nil
		}
		if f.running {
			return "apcupsd is running\n", nil
		}
		return "apcupsd is not running\n", errors.New("exit status 1")
	case "stop":
		if f.failStop != nil {
			return "Stopping apcupsd... Failed.\n", f.failStop
		}
		f.running = false
		return "Stopping apcupsd... Done.\n", nil
	case "start":
		if f.failStart != nil {
			return "Starting apcupsd... Failed.\n", f.failStart
		}
		if f.startOutput != "" {
			return f.startOutput, nil
		}
		if f.startSilentDie {
			f.running = false
			return "Starting apcupsd... Done.\n", nil
		}
		f.running = true
		return "Starting apcupsd... Done.\n", nil
	default:
		return "", errors.New("unsupported action")
	}
}

func (f *fakeRcApcupsd) snapshotCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.calls))
	copy(out, f.calls)
	return out
}

func (f *fakeRcApcupsd) isRunning() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.running
}

type upsTestEnv struct {
	dir           string
	confPath      string
	pluginCfgPath string
	rcScriptPath  string
	rc6Path       string
	runner        *fakeRcApcupsd
	now           time.Time
}

func newUPSTestEnv(t *testing.T, writeConf, writeCfg, writeRcScript, writeRc6 bool) *upsTestEnv {
	t.Helper()
	dir := t.TempDir()
	env := &upsTestEnv{
		dir:           dir,
		confPath:      filepath.Join(dir, "etc", "apcupsd", "apcupsd.conf"),
		pluginCfgPath: filepath.Join(dir, "boot", "config", "plugins", "dynamix.apcupsd", "dynamix.apcupsd.cfg"),
		rcScriptPath:  filepath.Join(dir, "etc", "rc.d", "rc.apcupsd"),
		rc6Path:       filepath.Join(dir, "etc", "rc.d", "rc.6"),
		runner:        &fakeRcApcupsd{},
		now:           time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC),
	}

	if writeConf {
		if err := os.MkdirAll(filepath.Dir(env.confPath), 0o755); err != nil {
			t.Fatalf("mkdir apcupsd.conf dir: %v", err)
		}
		if err := os.WriteFile(env.confPath, []byte(sampleApcupsdConf), 0o644); err != nil {
			t.Fatalf("write apcupsd.conf: %v", err)
		}
	}
	if writeCfg {
		if err := os.MkdirAll(filepath.Dir(env.pluginCfgPath), 0o755); err != nil {
			t.Fatalf("mkdir dynamix.apcupsd dir: %v", err)
		}
		if err := os.WriteFile(env.pluginCfgPath, []byte(sampleDynamixApcupsdCfg), 0o600); err != nil {
			t.Fatalf("write dynamix.apcupsd.cfg: %v", err)
		}
	}
	if writeRcScript {
		if err := os.MkdirAll(filepath.Dir(env.rcScriptPath), 0o755); err != nil {
			t.Fatalf("mkdir rc.d dir: %v", err)
		}
		if err := os.WriteFile(env.rcScriptPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatalf("write rc.apcupsd: %v", err)
		}
	}
	if writeRc6 {
		if err := os.MkdirAll(filepath.Dir(env.rc6Path), 0o755); err != nil {
			t.Fatalf("mkdir rc.6 dir: %v", err)
		}
		if err := os.WriteFile(env.rc6Path, []byte(sampleRc6), 0o755); err != nil {
			t.Fatalf("write rc.6: %v", err)
		}
	}
	return env
}

func (e *upsTestEnv) controller(onUpdated func()) *UPSConfigController {
	return NewUPSConfigController(UPSConfigOptions{
		PluginCfgPath: e.pluginCfgPath,
		ConfPath:      e.confPath,
		RcScriptPath:  e.rcScriptPath,
		Rc6Path:       e.rc6Path,
		ExecOutput:    e.runner.exec,
		Now:           func() time.Time { return e.now },
		OnUpdated:     onUpdated,
	})
}

func TestUPSConfigController_GetUPSConfig(t *testing.T) {
	t.Run("merges dynamix.apcupsd.cfg, apcupsd.conf, and live running status", func(t *testing.T) {
		env := newUPSTestEnv(t, true, true, true, true)
		env.runner.running = true

		got, err := env.controller(nil).GetUPSConfig(context.Background())
		if err != nil {
			t.Fatalf("GetUPSConfig() error = %v", err)
		}

		if !got.Enabled {
			t.Errorf("Enabled = false, want true")
		}
		if !got.Running {
			t.Errorf("Running = false, want true")
		}
		if got.UPSCable != "custom" {
			t.Errorf("UPSCable = %q, want custom", got.UPSCable)
		}
		if got.CustomUPSCable != "940-0625A" {
			t.Errorf("CustomUPSCable = %q, want 940-0625A", got.CustomUPSCable)
		}
		if got.UPSType != "apcsmart" {
			t.Errorf("UPSType = %q, want apcsmart", got.UPSType)
		}
		if got.Device != "/dev/ttyS0" {
			t.Errorf("Device = %q, want /dev/ttyS0", got.Device)
		}
		if got.OverrideUPSCapacity == nil || *got.OverrideUPSCapacity != 1200 {
			t.Errorf("OverrideUPSCapacity = %v, want 1200", got.OverrideUPSCapacity)
		}
		if got.BatteryLevel != 15 {
			t.Errorf("BatteryLevel = %d, want 15", got.BatteryLevel)
		}
		if got.Minutes != 8 {
			t.Errorf("Minutes = %d, want 8", got.Minutes)
		}
		if got.Timeout != 120 {
			t.Errorf("Timeout = %d, want 120", got.Timeout)
		}
		if !got.KillUPS {
			t.Errorf("KillUPS = false, want true")
		}
		if got.NISIP != "127.0.0.1" {
			t.Errorf("NISIP = %q, want 127.0.0.1", got.NISIP)
		}
		if got.NetServer != "on" {
			t.Errorf("NetServer = %q, want on", got.NetServer)
		}
		if got.UPSName != "HomeUPS" {
			t.Errorf("UPSName = %q, want HomeUPS", got.UPSName)
		}
		if got.ModelName != "Smart-UPS 1500" {
			t.Errorf("ModelName = %q, want Smart-UPS 1500", got.ModelName)
		}
		if !got.Timestamp.Equal(env.now) {
			t.Errorf("Timestamp = %v, want %v", got.Timestamp, env.now)
		}
	})

	t.Run("fresh install with only apcupsd.conf merges with Unraid defaults", func(t *testing.T) {
		env := newUPSTestEnv(t, true, false, false, false)
		// Minimal apcupsd.conf with only metadata and header to verify defaults apply.
		minimalConf := "## apcupsd.conf v1.1 ##\nNETSERVER on\nNISIP 0.0.0.0\n"
		if err := os.WriteFile(env.confPath, []byte(minimalConf), 0o644); err != nil {
			t.Fatalf("write minimal apcupsd.conf: %v", err)
		}

		got, err := env.controller(nil).GetUPSConfig(context.Background())
		if err != nil {
			t.Fatalf("GetUPSConfig() error = %v", err)
		}
		if got.Enabled || got.Running || got.KillUPS {
			t.Errorf("expected enabled=false running=false kill_ups=false, got %+v", got)
		}
		if got.UPSCable != "usb" || got.CustomUPSCable != "" || got.UPSType != "usb" || got.Device != "" {
			t.Errorf("unexpected cable/type/device defaults: %+v", got)
		}
		if got.OverrideUPSCapacity != nil {
			t.Errorf("OverrideUPSCapacity = %v, want nil", got.OverrideUPSCapacity)
		}
		if got.BatteryLevel != 10 || got.Minutes != 10 || got.Timeout != 0 {
			t.Errorf("unexpected threshold defaults: battery=%d minutes=%d timeout=%d", got.BatteryLevel, got.Minutes, got.Timeout)
		}
		if got.NISIP != "0.0.0.0" || got.NetServer != "on" {
			t.Errorf("unexpected daemon metadata: nis_ip=%q net_server=%q", got.NISIP, got.NetServer)
		}
	})

	t.Run("fresh install with custom cable in apcupsd.conf maps to ups_cable=custom", func(t *testing.T) {
		env := newUPSTestEnv(t, true, false, true, false)
		conf := "## apcupsd.conf v1.1 ##\nUPSCABLE 940-0024C\nUPSTYPE apcsmart\nDEVICE /dev/ttyS0\nBATTERYLEVEL 12\nMINUTES 7\nTIMEOUT 60\n"
		if err := os.WriteFile(env.confPath, []byte(conf), 0o644); err != nil {
			t.Fatalf("write apcupsd.conf: %v", err)
		}

		got, err := env.controller(nil).GetUPSConfig(context.Background())
		if err != nil {
			t.Fatalf("GetUPSConfig() error = %v", err)
		}
		if got.UPSCable != "custom" || got.CustomUPSCable != "940-0024C" {
			t.Errorf("got cable=%q custom=%q, want custom / 940-0024C", got.UPSCable, got.CustomUPSCable)
		}
		if got.UPSType != "apcsmart" || got.Device != "/dev/ttyS0" {
			t.Errorf("got type=%q device=%q, want apcsmart / /dev/ttyS0", got.UPSType, got.Device)
		}
		if got.BatteryLevel != 12 || got.Minutes != 7 || got.Timeout != 60 {
			t.Errorf("got thresholds %d/%d/%d, want 12/7/60", got.BatteryLevel, got.Minutes, got.Timeout)
		}
	})

	t.Run("falls back to MODELNAME in dynamix.apcupsd.cfg when absent from apcupsd.conf", func(t *testing.T) {
		env := newUPSTestEnv(t, true, true, true, false)
		if err := os.WriteFile(env.confPath, []byte("## apcupsd.conf v1.1 ##\nUPSCABLE usb\nUPSTYPE usb\n"), 0o644); err != nil {
			t.Fatalf("write apcupsd.conf: %v", err)
		}
		if err := os.WriteFile(env.pluginCfgPath, []byte("SERVICE=\"disable\"\nMODELNAME=\"Back-UPS 600\"\n"), 0o600); err != nil {
			t.Fatalf("write dynamix.apcupsd.cfg: %v", err)
		}

		got, err := env.controller(nil).GetUPSConfig(context.Background())
		if err != nil {
			t.Fatalf("GetUPSConfig() error = %v", err)
		}
		if got.ModelName != "Back-UPS 600" {
			t.Errorf("ModelName = %q, want Back-UPS 600", got.ModelName)
		}
	})

	t.Run("returns ErrUnavailable when neither config file exists", func(t *testing.T) {
		env := newUPSTestEnv(t, false, false, false, false)

		_, err := env.controller(nil).GetUPSConfig(context.Background())
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("GetUPSConfig() err = %v, want ErrUnavailable", err)
		}
	})

	t.Run("rejects symlink apcupsd.conf", func(t *testing.T) {
		env := newUPSTestEnv(t, false, false, false, false)
		if err := os.MkdirAll(filepath.Dir(env.confPath), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		target := filepath.Join(env.dir, "target.conf")
		if err := os.WriteFile(target, []byte(sampleApcupsdConf), 0o644); err != nil {
			t.Fatalf("write target: %v", err)
		}
		if err := os.Symlink(target, env.confPath); err != nil {
			t.Fatalf("symlink: %v", err)
		}

		_, err := env.controller(nil).GetUPSConfig(context.Background())
		if err == nil {
			t.Fatalf("expected error for symlink apcupsd.conf, got nil")
		}
	})
}

func TestUPSConfigController_UpdateValidationBeforeStoppingDaemon(t *testing.T) {
	strPtr := func(s string) *string { return &s }
	intPtr := func(i int) *int { return &i }
	boolPtr := func(b bool) *bool { return &b }

	tests := []struct {
		name string
		req  *dto.UPSConfigUpdateRequest
	}{
		{name: "nil request", req: nil},
		{name: "empty request", req: &dto.UPSConfigUpdateRequest{}},
		{name: "invalid ups_cable", req: &dto.UPSConfigUpdateRequest{UPSCable: strPtr("bluetooth")}},
		{name: "invalid ups_type", req: &dto.UPSConfigUpdateRequest{UPSType: strPtr("nut")}},
		{name: "negative battery_level", req: &dto.UPSConfigUpdateRequest{BatteryLevel: intPtr(-1)}},
		{name: "battery_level above 100", req: &dto.UPSConfigUpdateRequest{BatteryLevel: intPtr(101)}},
		{name: "negative minutes", req: &dto.UPSConfigUpdateRequest{Minutes: intPtr(-1)}},
		{name: "negative timeout", req: &dto.UPSConfigUpdateRequest{Timeout: intPtr(-5)}},
		{name: "negative override_ups_capacity", req: &dto.UPSConfigUpdateRequest{
			OverrideUPSCapacity: dto.NullableInt{Set: true, Value: intPtr(-10)},
		}},
		{name: "custom cable with empty custom_ups_cable", req: &dto.UPSConfigUpdateRequest{
			UPSCable:       strPtr("custom"),
			CustomUPSCable: strPtr("   "),
		}},
		{name: "custom_ups_cable over 40 chars", req: &dto.UPSConfigUpdateRequest{
			UPSCable:       strPtr("custom"),
			CustomUPSCable: strPtr(strings.Repeat("a", 41)),
		}},
		{name: "non-usb ups_type with empty device", req: &dto.UPSConfigUpdateRequest{
			UPSType: strPtr("net"),
			Device:  strPtr(""),
		}},
		{name: "device over 200 chars", req: &dto.UPSConfigUpdateRequest{
			UPSType: strPtr("net"),
			Device:  strPtr(strings.Repeat("x", 201)),
		}},
		{name: "custom_ups_cable with newline LF", req: &dto.UPSConfigUpdateRequest{
			UPSCable:       strPtr("custom"),
			CustomUPSCable: strPtr("940\nNISIP 0.0.0.0"),
		}},
		{name: "custom_ups_cable with CR", req: &dto.UPSConfigUpdateRequest{
			UPSCable:       strPtr("custom"),
			CustomUPSCable: strPtr("940\rbad"),
		}},
		{name: "custom_ups_cable with NUL", req: &dto.UPSConfigUpdateRequest{
			UPSCable:       strPtr("custom"),
			CustomUPSCable: strPtr("940\x00bad"),
		}},
		{name: "custom_ups_cable with double quote", req: &dto.UPSConfigUpdateRequest{
			UPSCable:       strPtr("custom"),
			CustomUPSCable: strPtr(`940"bad`),
		}},
		{name: "custom_ups_cable with single quote", req: &dto.UPSConfigUpdateRequest{
			UPSCable:       strPtr("custom"),
			CustomUPSCable: strPtr(`940'bad`),
		}},
		{name: "custom_ups_cable with leading hash", req: &dto.UPSConfigUpdateRequest{
			UPSCable:       strPtr("custom"),
			CustomUPSCable: strPtr("#comment"),
		}},
		{name: "device with newline LF", req: &dto.UPSConfigUpdateRequest{
			UPSType: strPtr("net"),
			Device:  strPtr("10.0.0.1:3551\nNISIP 0.0.0.0"),
		}},
		{name: "device with CR", req: &dto.UPSConfigUpdateRequest{
			UPSType: strPtr("net"),
			Device:  strPtr("10.0.0.1\r:3551"),
		}},
		{name: "device with NUL", req: &dto.UPSConfigUpdateRequest{
			UPSType: strPtr("net"),
			Device:  strPtr("10.0.0.1\x00:3551"),
		}},
		{name: "device with double quote", req: &dto.UPSConfigUpdateRequest{
			UPSType: strPtr("net"),
			Device:  strPtr(`"10.0.0.1:3551"`),
		}},
		{name: "device with single quote", req: &dto.UPSConfigUpdateRequest{
			UPSType: strPtr("net"),
			Device:  strPtr(`'10.0.0.1:3551'`),
		}},
		{name: "device with leading hash", req: &dto.UPSConfigUpdateRequest{
			UPSType: strPtr("net"),
			Device:  strPtr("  #injected"),
		}},
		{name: "device with backslash", req: &dto.UPSConfigUpdateRequest{
			UPSType: strPtr("net"),
			Device:  strPtr(`10.0.0.1\bad`),
		}},
		{name: "switching from usb to net without supplying device fails", req: &dto.UPSConfigUpdateRequest{
			UPSType: strPtr("net"),
			Enabled: boolPtr(true),
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newUPSTestEnv(t, true, false, true, true)
			env.runner.running = true

			_, err := env.controller(nil).UpdateUPSConfig(context.Background(), tc.req)
			if !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("UpdateUPSConfig() err = %v, want ErrInvalidRequest", err)
			}
			for _, call := range env.runner.snapshotCalls() {
				if call == "stop" || call == "start" {
					t.Errorf("daemon must not be stopped or started on validation error; calls = %v", env.runner.snapshotCalls())
				}
			}
			if !env.runner.isRunning() {
				t.Errorf("daemon must remain running after validation error")
			}
		})
	}
}

func TestUPSConfigController_UpdatePrerequisitesUnavailable(t *testing.T) {
	bTrue := true
	req := &dto.UPSConfigUpdateRequest{Enabled: &bTrue}

	t.Run("missing apcupsd.conf returns ErrUnavailable", func(t *testing.T) {
		env := newUPSTestEnv(t, false, true, true, true)
		_, err := env.controller(nil).UpdateUPSConfig(context.Background(), req)
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
	})

	t.Run("missing rc.apcupsd returns ErrUnavailable", func(t *testing.T) {
		env := newUPSTestEnv(t, true, true, false, true)
		_, err := env.controller(nil).UpdateUPSConfig(context.Background(), req)
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
	})
}

func TestUPSConfigController_UpdatePreservesFilesAndTogglesKillpower(t *testing.T) {
	t.Run("partial update preserves header, comments, unknown directives, existing NISIP, unknown cfg keys, and rc.6 +x", func(t *testing.T) {
		env := newUPSTestEnv(t, true, true, true, true)
		env.runner.running = true

		onUpdatedCalled := 0
		var ctrl *UPSConfigController
		ctrl = env.controller(func() {
			onUpdatedCalled++
			// Verify mutex is released before OnUpdated executes (must not deadlock).
			ctrl.SetOnUpdatedIfNil(func() {})
		})

		battery := 25
		got, err := ctrl.UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{
			BatteryLevel: &battery,
		})
		if err != nil {
			t.Fatalf("UpdateUPSConfig() error = %v", err)
		}

		if got.BatteryLevel != 25 || !got.Enabled || !got.Running || got.UPSCable != "custom" || got.CustomUPSCable != "940-0625A" {
			t.Errorf("unexpected updated config: %+v", got)
		}
		if got.OverrideUPSCapacity == nil || *got.OverrideUPSCapacity != 1200 {
			t.Errorf("omitted override_ups_capacity was not preserved: %v", got.OverrideUPSCapacity)
		}
		if onUpdatedCalled != 1 {
			t.Errorf("onUpdated called %d times, want 1", onUpdatedCalled)
		}

		confRaw, err := os.ReadFile(env.confPath)
		if err != nil {
			t.Fatalf("read apcupsd.conf: %v", err)
		}
		confStr := string(confRaw)
		for _, want := range []string{
			"## apcupsd.conf v1.1 ##",
			"# General apcupsd configuration",
			"UPSCABLE 940-0625A",
			"UPSTYPE apcsmart",
			"DEVICE /dev/ttyS0",
			"BATTERYLEVEL 25",
			"MINUTES 8",
			"TIMEOUT 120",
			"NISIP 127.0.0.1",
			"CUSTOM_DIRECTIVE keep-me",
		} {
			if !strings.Contains(confStr, want) {
				t.Errorf("apcupsd.conf missing %q:\n%s", want, confStr)
			}
		}
		if strings.Contains(confStr, "NISIP 0.0.0.0") {
			t.Errorf("existing NISIP 127.0.0.1 must not be overwritten with 0.0.0.0:\n%s", confStr)
		}

		cfgRaw, err := os.ReadFile(env.pluginCfgPath)
		if err != nil {
			t.Fatalf("read dynamix.apcupsd.cfg: %v", err)
		}
		cfgStr := string(cfgRaw)
		for _, want := range []string{
			`SERVICE="enable"`,
			`UPSCABLE="custom"`,
			`CUSTOMUPSCABLE="940-0625A"`,
			`UPSTYPE="apcsmart"`,
			`DEVICE="/dev/ttyS0"`,
			`OVERRIDE_UPS_CAPACITY="1200"`,
			`BATTERYLEVEL="25"`,
			`MINUTES="8"`,
			`TIMEOUT="120"`,
			`KILLUPS="yes"`,
			`EXTRA_KEY="preserve-me"`,
		} {
			if !strings.Contains(cfgStr, want) {
				t.Errorf("dynamix.apcupsd.cfg missing %q:\n%s", want, cfgStr)
			}
		}

		rc6Info, err := os.Stat(env.rc6Path)
		if err != nil {
			t.Fatalf("stat rc.6: %v", err)
		}
		if rc6Info.Mode().Perm() != 0o755 {
			t.Errorf("rc.6 mode = %o, want 0755", rc6Info.Mode().Perm())
		}
		rc6Raw, err := os.ReadFile(env.rc6Path)
		if err != nil {
			t.Fatalf("read rc.6: %v", err)
		}
		if !strings.Contains(string(rc6Raw), "/etc/apcupsd/apccontrol killpower; /sbin/poweroff") {
			t.Errorf("rc.6 missing killpower hook:\n%s", string(rc6Raw))
		}

		// Verify daemon lifecycle: status -> stop -> start -> status (for verify) -> status (for final read)
		calls := env.runner.snapshotCalls()
		if len(calls) < 4 || calls[0] != "status" || calls[1] != "stop" || calls[2] != "start" || calls[3] != "status" {
			t.Errorf("unexpected rc.apcupsd call sequence: %v", calls)
		}
	})

	t.Run("defaults NISIP 0.0.0.0 when absent and creates dynamix.apcupsd.cfg parent dir on fresh install", func(t *testing.T) {
		env := newUPSTestEnv(t, true, false, true, false)
		// Strip NISIP from apcupsd.conf
		confNoNIS := "## apcupsd.conf v1.1 ##\nUPSCABLE usb\nUPSTYPE usb\nDEVICE\nBATTERYLEVEL 5\nMINUTES 3\nTIMEOUT 0\n"
		if err := os.WriteFile(env.confPath, []byte(confNoNIS), 0o644); err != nil {
			t.Fatalf("write apcupsd.conf: %v", err)
		}

		enabled := true
		capVal := 800
		got, err := env.controller(nil).UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{
			Enabled:             &enabled,
			OverrideUPSCapacity: dto.NullableInt{Set: true, Value: &capVal},
		})
		if err != nil {
			t.Fatalf("UpdateUPSConfig() error = %v", err)
		}
		if !got.Enabled || !got.Running || got.NISIP != "0.0.0.0" {
			t.Errorf("unexpected config: %+v", got)
		}
		if got.OverrideUPSCapacity == nil || *got.OverrideUPSCapacity != 800 {
			t.Errorf("OverrideUPSCapacity = %v, want 800", got.OverrideUPSCapacity)
		}
		if _, err := os.Stat(env.pluginCfgPath); err != nil {
			t.Errorf("expected dynamix.apcupsd.cfg to be created: %v", err)
		}
	})

	t.Run("switching to usb clears device, switching away from custom clears custom_ups_cable, explicit null clears override, disabling removes killpower hook", func(t *testing.T) {
		env := newUPSTestEnv(t, true, true, true, true)
		env.runner.running = true
		// Pre-populate rc.6 with killpower hook
		rc6WithHook := "#!/bin/sh\necho \"Shutting down...\"\n/etc/apcupsd/apccontrol killpower; /sbin/poweroff\n"
		if err := os.WriteFile(env.rc6Path, []byte(rc6WithHook), 0o755); err != nil {
			t.Fatalf("write rc.6: %v", err)
		}

		enabled := false
		cable := "usb"
		upsType := "usb"
		got, err := env.controller(nil).UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{
			Enabled:             &enabled,
			UPSCable:            &cable,
			UPSType:             &upsType,
			OverrideUPSCapacity: dto.NullableInt{Set: true, Value: nil},
		})
		if err != nil {
			t.Fatalf("UpdateUPSConfig() error = %v", err)
		}
		if got.Enabled || got.Running {
			t.Errorf("expected enabled=false running=false, got enabled=%v running=%v", got.Enabled, got.Running)
		}
		if got.UPSCable != "usb" || got.CustomUPSCable != "" || got.UPSType != "usb" || got.Device != "" {
			t.Errorf("expected cleared custom_ups_cable and device, got %+v", got)
		}
		if got.OverrideUPSCapacity != nil {
			t.Errorf("expected nil OverrideUPSCapacity after explicit null, got %v", *got.OverrideUPSCapacity)
		}

		cfgRaw, err := os.ReadFile(env.pluginCfgPath)
		if err != nil {
			t.Fatalf("read cfg: %v", err)
		}
		for _, want := range []string{
			`SERVICE="disable"`,
			`UPSCABLE="usb"`,
			`CUSTOMUPSCABLE=""`,
			`UPSTYPE="usb"`,
			`DEVICE=""`,
			`OVERRIDE_UPS_CAPACITY=""`,
		} {
			if !strings.Contains(string(cfgRaw), want) {
				t.Errorf("dynamix.apcupsd.cfg missing %q:\n%s", want, string(cfgRaw))
			}
		}

		rc6Raw, err := os.ReadFile(env.rc6Path)
		if err != nil {
			t.Fatalf("read rc.6: %v", err)
		}
		if strings.Contains(string(rc6Raw), "apccontrol") {
			t.Errorf("expected killpower hook removed when enabled=false:\n%s", string(rc6Raw))
		}
		if !strings.Contains(string(rc6Raw), "/sbin/poweroff") {
			t.Errorf("expected /sbin/poweroff preserved:\n%s", string(rc6Raw))
		}
		rc6Info, err := os.Stat(env.rc6Path)
		if err != nil {
			t.Fatalf("stat rc.6: %v", err)
		}
		if rc6Info.Mode().Perm() != 0o755 {
			t.Errorf("rc.6 mode = %o, want 0755", rc6Info.Mode().Perm())
		}
	})
}

func TestUPSConfigController_TransactionalRollback(t *testing.T) {
	t.Run("rc.apcupsd start error restores all modified files and restarts previously running daemon", func(t *testing.T) {
		env := newUPSTestEnv(t, true, true, true, true)
		env.runner.running = true

		// Fail the first start attempt (applying new config), then succeed on rollback restart.
		var startCount int
		var mu sync.Mutex
		var calls []string
		origExec := env.runner.exec
		execFn := func(ctx context.Context, cmd string, args ...string) (string, error) {
			mu.Lock()
			action := ""
			if len(args) > 0 {
				action = args[0]
			}
			calls = append(calls, action)
			if action == "start" {
				startCount++
				if startCount == 1 {
					mu.Unlock()
					return "Starting apcupsd... Failed.\n", errors.New("exit status 1")
				}
			}
			mu.Unlock()
			return origExec(ctx, cmd, args...)
		}

		onUpdatedCalled := 0
		ctrl := NewUPSConfigController(UPSConfigOptions{
			PluginCfgPath: env.pluginCfgPath,
			ConfPath:      env.confPath,
			RcScriptPath:  env.rcScriptPath,
			Rc6Path:       env.rc6Path,
			ExecOutput:    execFn,
			Now:           func() time.Time { return env.now },
			OnUpdated:     func() { onUpdatedCalled++ },
		})

		battery := 33
		killUPS := true
		_, err := ctrl.UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{
			BatteryLevel: &battery,
			KillUPS:      &killUPS,
		})
		if err == nil {
			t.Fatalf("expected error on start failure, got nil")
		}
		if !strings.Contains(err.Error(), "changes rolled back") {
			t.Errorf("expected rollback confirmation in error, got: %v", err)
		}
		if onUpdatedCalled != 0 {
			t.Errorf("OnUpdated must not be called on failed update, called %d times", onUpdatedCalled)
		}

		// All three files must match original bytes verbatim.
		gotConf, _ := os.ReadFile(env.confPath)
		if string(gotConf) != sampleApcupsdConf {
			t.Errorf("apcupsd.conf not restored:\ngot:\n%s\nwant:\n%s", string(gotConf), sampleApcupsdConf)
		}
		gotCfg, _ := os.ReadFile(env.pluginCfgPath)
		if string(gotCfg) != sampleDynamixApcupsdCfg {
			t.Errorf("dynamix.apcupsd.cfg not restored:\ngot:\n%s\nwant:\n%s", string(gotCfg), sampleDynamixApcupsdCfg)
		}
		gotRc6, _ := os.ReadFile(env.rc6Path)
		if string(gotRc6) != sampleRc6 {
			t.Errorf("rc.6 not restored:\ngot:\n%s\nwant:\n%s", string(gotRc6), sampleRc6)
		}
		rc6Info, err := os.Stat(env.rc6Path)
		if err != nil || rc6Info.Mode().Perm() != 0o755 {
			t.Errorf("rc.6 mode after rollback = %v (err=%v), want 0755", rc6Info.Mode().Perm(), err)
		}

		// Daemon must be restarted after rollback.
		if !env.runner.isRunning() {
			t.Errorf("previously running daemon must be restarted on rollback; calls=%v", calls)
		}
		// Must have stopped after failed start before restoring files and restarting.
		// Expected: status -> stop -> start(fail) -> stop -> start(ok) -> status
		mu.Lock()
		gotCalls := append([]string(nil), calls...)
		mu.Unlock()
		wantPrefix := []string{"status", "stop", "start", "stop", "start", "status"}
		if len(gotCalls) != len(wantPrefix) {
			t.Errorf("calls = %v, want %v", gotCalls, wantPrefix)
		} else {
			for i := range wantPrefix {
				if gotCalls[i] != wantPrefix[i] {
					t.Errorf("call[%d] = %q, want %q (all=%v)", i, gotCalls[i], wantPrefix[i], gotCalls)
				}
			}
		}
	})

	t.Run("Unraid quirk: rc.apcupsd start exits 0 with Failed output removes newly created cfg and keeps stopped daemon stopped", func(t *testing.T) {
		env := newUPSTestEnv(t, true, false, true, true)
		env.runner.running = false
		env.runner.startOutput = "Starting apcupsd power management...  Failed.\n"

		enabled := true
		killUPS := true
		_, err := env.controller(nil).UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{
			Enabled: &enabled,
			KillUPS: &killUPS,
		})
		if err == nil {
			t.Fatalf("expected error when rc.apcupsd start outputs Failed with exit 0")
		}

		gotConf, _ := os.ReadFile(env.confPath)
		if string(gotConf) != sampleApcupsdConf {
			t.Errorf("apcupsd.conf not restored")
		}
		if _, statErr := os.Stat(env.pluginCfgPath); !os.IsNotExist(statErr) {
			t.Errorf("newly created dynamix.apcupsd.cfg must be removed on rollback, statErr=%v", statErr)
		}
		gotRc6, _ := os.ReadFile(env.rc6Path)
		if string(gotRc6) != sampleRc6 {
			t.Errorf("rc.6 not restored")
		}
		if env.runner.isRunning() {
			t.Errorf("previously stopped daemon must remain stopped after rollback")
		}
	})

	t.Run("Unraid quirk: rc.apcupsd start exits 0 cleanly but status reports not running triggers rollback", func(t *testing.T) {
		env := newUPSTestEnv(t, true, true, true, true)
		env.runner.running = true

		var startCount int
		var mu sync.Mutex
		origExec := env.runner.exec
		execFn := func(ctx context.Context, cmd string, args ...string) (string, error) {
			mu.Lock()
			action := ""
			if len(args) > 0 {
				action = args[0]
			}
			if action == "start" {
				startCount++
				if startCount == 1 {
					// Exit 0 with Done, but daemon does NOT stay running.
					env.runner.mu.Lock()
					env.runner.running = false
					env.runner.mu.Unlock()
					mu.Unlock()
					return "Starting apcupsd... Done.\n", nil
				}
			}
			mu.Unlock()
			return origExec(ctx, cmd, args...)
		}

		ctrl := NewUPSConfigController(UPSConfigOptions{
			PluginCfgPath: env.pluginCfgPath,
			ConfPath:      env.confPath,
			RcScriptPath:  env.rcScriptPath,
			Rc6Path:       env.rc6Path,
			ExecOutput:    execFn,
			Now:           func() time.Time { return env.now },
		})

		battery := 42
		_, err := ctrl.UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{
			BatteryLevel: &battery,
		})
		if err == nil {
			t.Fatalf("expected error when status reports not running after start")
		}
		gotConf, _ := os.ReadFile(env.confPath)
		if string(gotConf) != sampleApcupsdConf {
			t.Errorf("apcupsd.conf not restored")
		}
		if !env.runner.isRunning() {
			t.Errorf("previously running daemon must be restarted on rollback")
		}
	})

	t.Run("rc.6 symlink failure rolls back newly created cfg and apcupsd.conf and restarts daemon", func(t *testing.T) {
		env := newUPSTestEnv(t, true, false, true, false)
		env.runner.running = true
		// Place a symlink at rc.6 so step 3 fails after step 1 (apcupsd.conf) and step 2 (newly created cfg).
		if err := os.MkdirAll(filepath.Dir(env.rc6Path), 0o755); err != nil {
			t.Fatalf("mkdir rc.6 dir: %v", err)
		}
		target := filepath.Join(env.dir, "real-rc.6")
		if err := os.WriteFile(target, []byte(sampleRc6), 0o755); err != nil {
			t.Fatalf("write target rc.6: %v", err)
		}
		if err := os.Symlink(target, env.rc6Path); err != nil {
			t.Fatalf("symlink rc.6: %v", err)
		}

		enabled := true
		battery := 20
		_, err := env.controller(nil).UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{
			Enabled:      &enabled,
			BatteryLevel: &battery,
		})
		if err == nil {
			t.Fatalf("expected error when rc.6 is a symlink")
		}
		if _, statErr := os.Stat(env.pluginCfgPath); !os.IsNotExist(statErr) {
			t.Errorf("newly created dynamix.apcupsd.cfg must be removed on rc.6 rollback, statErr=%v", statErr)
		}
		gotConf, _ := os.ReadFile(env.confPath)
		if string(gotConf) != sampleApcupsdConf {
			t.Errorf("apcupsd.conf not restored after rc.6 failure")
		}
		if !env.runner.isRunning() {
			t.Errorf("previously running daemon must be restarted after rc.6 rollback")
		}
	})

	t.Run("cfg directory creation failure rolls back apcupsd.conf and restarts daemon", func(t *testing.T) {
		env := newUPSTestEnv(t, true, false, true, true)
		env.runner.running = true
		// Block parent dir creation by creating a regular file where the parent dir should be.
		parentDir := filepath.Dir(env.pluginCfgPath)
		if err := os.MkdirAll(filepath.Dir(parentDir), 0o755); err != nil {
			t.Fatalf("mkdir grandparent: %v", err)
		}
		if err := os.WriteFile(parentDir, []byte("blocker"), 0o600); err != nil {
			t.Fatalf("write blocker file: %v", err)
		}

		battery := 30
		_, err := env.controller(nil).UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{
			BatteryLevel: &battery,
		})
		if err == nil {
			t.Fatalf("expected error when cfg parent dir cannot be created")
		}
		gotConf, _ := os.ReadFile(env.confPath)
		if string(gotConf) != sampleApcupsdConf {
			t.Errorf("apcupsd.conf not restored after cfg dir failure")
		}
		if !env.runner.isRunning() {
			t.Errorf("previously running daemon must be restarted after cfg dir rollback")
		}
	})

	t.Run("reports incomplete rollback when daemon restart also fails", func(t *testing.T) {
		env := newUPSTestEnv(t, true, true, true, true)
		env.runner.running = true
		env.runner.failStart = errors.New("usb device disconnected")

		battery := 18
		_, err := env.controller(nil).UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{
			BatteryLevel: &battery,
		})
		if err == nil {
			t.Fatalf("expected error")
		}
		if !strings.Contains(err.Error(), "rollback incomplete") {
			t.Errorf("expected error to mention rollback incomplete, got: %v", err)
		}
		// Files must STILL have been restored even though daemon restart failed.
		gotConf, _ := os.ReadFile(env.confPath)
		if string(gotConf) != sampleApcupsdConf {
			t.Errorf("apcupsd.conf must still be restored when rollback restart fails")
		}
	})
}

func TestUPSConfigController_ConcurrentUpdatesSerialize(t *testing.T) {
	env := newUPSTestEnv(t, true, true, true, true)
	env.runner.running = true
	ctrl := env.controller(nil)

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		wg.Add(1)
		go func(level int) {
			defer wg.Done()
			_, err := ctrl.UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{
				BatteryLevel: &level,
			})
			errs <- err
		}(10 + i)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Errorf("concurrent update failed: %v", err)
		}
	}

	got, err := ctrl.GetUPSConfig(context.Background())
	if err != nil {
		t.Fatalf("final GetUPSConfig() error = %v", err)
	}
	if got.BatteryLevel < 10 || got.BatteryLevel > 17 {
		t.Errorf("final BatteryLevel = %d, want in [10, 17]", got.BatteryLevel)
	}
}
