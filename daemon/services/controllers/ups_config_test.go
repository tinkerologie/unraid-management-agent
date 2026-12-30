package controllers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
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
	kills          int
	unkillable     bool
	exitChecks     int // process checks after "stop" until the daemon has exited
}

func (f *fakeRcApcupsd) kill() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.kills++
	if !f.unkillable {
		f.exitChecks = 0
	}
}

// processAlive mimics a daemon that outlives "rc.apcupsd stop".
func (f *fakeRcApcupsd) processAlive() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.exitChecks > 0 {
		f.exitChecks--
		return true
	}
	return f.running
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
		DaemonAlive:   e.runner.processAlive,
		KillDaemon:    e.runner.kill,
		StopTimeout:   200 * time.Millisecond,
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

		// Verify daemon lifecycle: status -> stop -> start -> status (no redundant trailing status)
		calls := env.runner.snapshotCalls()
		wantCalls := []string{"status", "stop", "start", "status"}
		if len(calls) != len(wantCalls) {
			t.Errorf("unexpected rc.apcupsd call sequence: got %v, want %v", calls, wantCalls)
		} else {
			for i := range wantCalls {
				if calls[i] != wantCalls[i] {
					t.Errorf("call[%d] = %q, want %q (all=%v)", i, calls[i], wantCalls[i], calls)
				}
			}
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
		// Disabling a running daemon should only call status -> stop (no redundant trailing status).
		calls := env.runner.snapshotCalls()
		if len(calls) != 2 || calls[0] != "status" || calls[1] != "stop" {
			t.Errorf("unexpected disable rc.apcupsd call sequence: got %v, want [status stop]", calls)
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
			DaemonAlive:   func() bool { return false },
			KillDaemon:    func() {},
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
			DaemonAlive:   func() bool { return false },
			KillDaemon:    func() {},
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

	t.Run("rc.6 symlink failure aborts in pre-flight without stopping daemon or modifying files", func(t *testing.T) {
		env := newUPSTestEnv(t, true, false, true, false)
		env.runner.running = true
		// Place a symlink at rc.6 so pre-flight rejects before touching daemon or disk.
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
			t.Errorf("dynamix.apcupsd.cfg must not be created on rc.6 pre-flight failure, statErr=%v", statErr)
		}
		gotConf, _ := os.ReadFile(env.confPath)
		if string(gotConf) != sampleApcupsdConf {
			t.Errorf("apcupsd.conf must remain untouched after rc.6 pre-flight failure")
		}
		if !env.runner.isRunning() {
			t.Errorf("running daemon must not be stopped on rc.6 pre-flight failure")
		}
		if calls := env.runner.snapshotCalls(); len(calls) != 0 {
			t.Errorf("expected zero rc.apcupsd invocations on rc.6 pre-flight failure, got %v", calls)
		}
	})

	t.Run("rc.6 write failure rolls back newly created cfg and apcupsd.conf and restarts daemon", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("read-only directory permission check is bypassed when running as root")
		}
		env := newUPSTestEnv(t, true, false, true, true)
		env.runner.running = true

		// Make rc.6 directory read-only so pre-flight read succeeds, but atomic temp file creation in step 3 fails.
		rc6Dir := filepath.Dir(env.rc6Path)
		if err := os.Chmod(rc6Dir, 0o555); err != nil {
			t.Fatalf("chmod rc.6 dir: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(rc6Dir, 0o755) })

		enabled := true
		killUPS := true
		battery := 20
		_, err := env.controller(nil).UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{
			Enabled:      &enabled,
			KillUPS:      &killUPS,
			BatteryLevel: &battery,
		})
		if err == nil {
			t.Fatalf("expected error when rc.6 cannot be written")
		}
		if _, statErr := os.Stat(env.pluginCfgPath); !os.IsNotExist(statErr) {
			t.Errorf("newly created dynamix.apcupsd.cfg must be removed on rc.6 rollback, statErr=%v", statErr)
		}
		gotConf, _ := os.ReadFile(env.confPath)
		if string(gotConf) != sampleApcupsdConf {
			t.Errorf("apcupsd.conf not restored after rc.6 write failure")
		}
		if !env.runner.isRunning() {
			t.Errorf("previously running daemon must be restarted after rc.6 write rollback")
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

func TestPatchRc6Killpower(t *testing.T) {
	realUnraidRc6 := strings.Join([]string{
		"#!/bin/sh",
		"# Unraid shutdown script; apccontrol may be hooked by dynamix.apcupsd",
		`if [ -x /sbin/poweroff ]; then`,
		`  cmd="/sbin/poweroff"`,
		`  echo "Powering off with $cmd"`,
		"fi",
		"# /sbin/poweroff",
		"exec /sbin/poweroff",
		"  run /sbin/poweroff",
		"",
	}, "\n")

	wantEnabled := strings.Join([]string{
		"#!/bin/sh",
		"# Unraid shutdown script; apccontrol may be hooked by dynamix.apcupsd",
		`if [ -x /sbin/poweroff ]; then`,
		`  cmd="/sbin/poweroff"`,
		`  echo "Powering off with $cmd"`,
		"fi",
		"# /sbin/poweroff",
		"exec /sbin/poweroff",
		"  run /etc/apcupsd/apccontrol killpower; /sbin/poweroff",
		"",
	}, "\n")

	t.Run("rewrites only direct Unraid run /sbin/poweroff while ignoring comments, tests, assignments, and exec", func(t *testing.T) {
		got, changed := patchRc6Killpower([]byte(realUnraidRc6), true)
		if !changed {
			t.Fatalf("expected changed=true when enabling killpower")
		}
		if string(got) != wantEnabled {
			t.Errorf("patched rc.6 mismatch:\ngot:\n%s\nwant:\n%s", string(got), wantEnabled)
		}

		// Idempotency: applying enable twice must not double-insert apccontrol killpower.
		gotAgain, changedAgain := patchRc6Killpower(got, true)
		if changedAgain {
			t.Errorf("expected changed=false on second enable")
		}
		if string(gotAgain) != wantEnabled {
			t.Errorf("idempotent enable altered content:\n%s", string(gotAgain))
		}

		// Disabling cleanly restores "  run /sbin/poweroff" without touching other lines.
		restored, changedDisable := patchRc6Killpower(got, false)
		if !changedDisable {
			t.Fatalf("expected changed=true when disabling killpower")
		}
		if string(restored) != realUnraidRc6 {
			t.Errorf("restored rc.6 mismatch:\ngot:\n%s\nwant:\n%s", string(restored), realUnraidRc6)
		}
	})

	t.Run("preserves CRLF, trailing newline absence, flags, and leaves partial path matches untouched", func(t *testing.T) {
		input := "#!/bin/sh\r\n/sbin/poweroff.bak\r\n  /sbin/poweroff -d -f"
		want := "#!/bin/sh\r\n/sbin/poweroff.bak\r\n  /etc/apcupsd/apccontrol killpower; /sbin/poweroff -d -f"

		got, changed := patchRc6Killpower([]byte(input), true)
		if !changed || string(got) != want {
			t.Fatalf("enable CRLF mismatch: changed=%v\ngot:  %q\nwant: %q", changed, string(got), want)
		}

		restored, changedDisable := patchRc6Killpower(got, false)
		if !changedDisable || string(restored) != input {
			t.Fatalf("disable CRLF mismatch: changed=%v\ngot:  %q\nwant: %q", changedDisable, string(restored), input)
		}
	})

	t.Run("does not modify commented killpower lines on disable", func(t *testing.T) {
		input := "#!/bin/sh\n# /etc/apcupsd/apccontrol killpower; /sbin/poweroff\n  run /sbin/poweroff\n"
		got, changed := patchRc6Killpower([]byte(input), false)
		if changed || string(got) != input {
			t.Errorf("expected commented killpower line to stay untouched: changed=%v got=%q", changed, string(got))
		}
	})
}

func TestValidateUPSDirectiveValue(t *testing.T) {
	validValues := []string{
		"940-0625A",
		"M-04-02-2000",
		"/dev/ttyUSB0",
		"/dev/ttyS0",
		"192.168.1.10:3551",
		"ups.local:3551",
		"[::1]:3551",
		"192.168.1.10:161:APC:private",
		"192.168.1.10:apc:secret_pass.123",
	}
	for _, val := range validValues {
		t.Run("valid/"+val, func(t *testing.T) {
			if err := validateUPSDirectiveValue("device", val, maxUPSDeviceLength); err != nil {
				t.Errorf("validateUPSDirectiveValue(%q) unexpected error: %v", val, err)
			}
		})
	}

	invalidCases := []struct {
		name  string
		value string
	}{
		{name: "command substitution", value: "$(id)"},
		{name: "backticks", value: "`reboot`"},
		{name: "inline space and hash", value: "940-0625A #x"},
		{name: "embedded hash", value: "940-0625A#x"},
		{name: "semicolon", value: "foo;bar"},
		{name: "pipe", value: "foo|bar"},
		{name: "ampersand", value: "foo&bar"},
		{name: "dollar variable", value: "$HOME"},
		{name: "space", value: "foo bar"},
		{name: "tab", value: "foo\tbar"},
		{name: "nbsp unicode space", value: "foo\u00a0bar"},
		{name: "unicode line separator U+2028", value: "foo\u2028bar"},
		{name: "unicode paragraph separator U+2029", value: "foo\u2029bar"},
		{name: "LF", value: "foo\nbar"},
		{name: "CR", value: "foo\rbar"},
		{name: "NUL", value: "foo\x00bar"},
		{name: "DEL", value: "foo\x7fbar"},
		{name: "C1 control NEL", value: "foo\u0085bar"},
		{name: "double quote", value: `foo"bar`},
		{name: "single quote", value: `foo'bar`},
		{name: "backslash", value: `foo\bar`},
		{name: "invalid UTF-8", value: "foo\xffbar"},
	}
	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			err := validateUPSDirectiveValue("device", tc.value, maxUPSDeviceLength)
			if !errors.Is(err, ErrInvalidRequest) {
				t.Errorf("validateUPSDirectiveValue(%q) err = %v, want ErrInvalidRequest", tc.value, err)
			}
		})
	}
}

func TestSplitApcupsdDirective_InlineComments(t *testing.T) {
	tests := []struct {
		line    string
		wantKey string
		wantVal string
	}{
		{line: "UPSCABLE usb # default", wantKey: "UPSCABLE", wantVal: "usb"},
		{line: "UPSCABLE usb\t# tabbed comment", wantKey: "UPSCABLE", wantVal: "usb"},
		{line: "DEVICE # empty device", wantKey: "DEVICE", wantVal: ""},
		{line: "DEVICE   # spaced empty", wantKey: "DEVICE", wantVal: ""},
		{line: "UPSNAME MyUPS#1", wantKey: "UPSNAME", wantVal: "MyUPS#1"},
		{line: "UPSNAME MyUPS#1 # trailing comment", wantKey: "UPSNAME", wantVal: "MyUPS#1"},
		{line: "BATTERYLEVEL 15 # percent", wantKey: "BATTERYLEVEL", wantVal: "15"},
		{line: "DEVICE", wantKey: "DEVICE", wantVal: ""},
	}
	for _, tc := range tests {
		key, val := splitApcupsdDirective(tc.line)
		if key != tc.wantKey || val != tc.wantVal {
			t.Errorf("splitApcupsdDirective(%q) = (%q, %q), want (%q, %q)", tc.line, key, val, tc.wantKey, tc.wantVal)
		}
	}

	// Verify end-to-end parsing in mergeUPSConfig treats "UPSCABLE usb # default" as usb, not custom.
	conf := []byte("## apcupsd.conf v1.1 ##\nUPSCABLE usb # default\nUPSTYPE usb # default\nDEVICE # none\nUPSNAME Lab#1 # main\n")
	cfg := mergeUPSConfig(conf, true, nil, false)
	if cfg.UPSCable != "usb" || cfg.CustomUPSCable != "" {
		t.Errorf("got cable=%q custom=%q, want usb / empty", cfg.UPSCable, cfg.CustomUPSCable)
	}
	if cfg.UPSType != "usb" || cfg.Device != "" {
		t.Errorf("got type=%q device=%q, want usb / empty", cfg.UPSType, cfg.Device)
	}
	if cfg.UPSName != "Lab#1" {
		t.Errorf("got ups_name=%q, want Lab#1", cfg.UPSName)
	}
}

func TestMergeUPSConfig_ClearsStaleDeviceWhenUPSTypeUSB(t *testing.T) {
	t.Run("dynamix.apcupsd.cfg UPSTYPE=usb without DEVICE key clears stale apcupsd.conf DEVICE", func(t *testing.T) {
		conf := []byte("## apcupsd.conf v1.1 ##\nUPSCABLE smart\nUPSTYPE apcsmart\nDEVICE /dev/ttyS0\n")
		dynCfg := []byte("SERVICE=\"enable\"\nUPSCABLE=\"usb\"\nUPSTYPE=\"usb\"\n")

		cfg := mergeUPSConfig(conf, true, dynCfg, true)
		if cfg.UPSType != "usb" {
			t.Errorf("UPSType = %q, want usb", cfg.UPSType)
		}
		if cfg.Device != "" {
			t.Errorf("Device = %q, want empty string when UPSType is usb", cfg.Device)
		}
	})

	t.Run("apcupsd.conf UPSTYPE=usb with stale DEVICE also clears Device", func(t *testing.T) {
		conf := []byte("## apcupsd.conf v1.1 ##\nUPSCABLE usb\nUPSTYPE usb\nDEVICE /dev/ttyS0\n")

		cfg := mergeUPSConfig(conf, true, nil, false)
		if cfg.UPSType != "usb" || cfg.Device != "" {
			t.Errorf("got type=%q device=%q, want usb / empty", cfg.UPSType, cfg.Device)
		}
	})
}

func TestUPSConfigController_RollbackGivesEachCommandIndependentTimeout(t *testing.T) {
	env := newUPSTestEnv(t, true, true, true, true)
	env.runner.running = true

	var mu sync.Mutex
	var startCount int
	var rollbackDeadlines []time.Duration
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
				mu.Unlock()
				return "Starting apcupsd... Failed.\n", errors.New("exit status 1")
			}
		}
		isRollbackPhase := startCount >= 1
		mu.Unlock()

		if isRollbackPhase {
			if ctx.Err() != nil {
				t.Errorf("rollback command %q received canceled context: %v", action, ctx.Err())
			}
			deadline, ok := ctx.Deadline()
			if !ok {
				t.Errorf("rollback command %q missing per-command deadline", action)
			} else {
				remaining := time.Until(deadline)
				mu.Lock()
				rollbackDeadlines = append(rollbackDeadlines, remaining)
				mu.Unlock()
			}
		}
		return origExec(ctx, cmd, args...)
	}

	ctrl := NewUPSConfigController(UPSConfigOptions{
		PluginCfgPath: env.pluginCfgPath,
		ConfPath:      env.confPath,
		RcScriptPath:  env.rcScriptPath,
		Rc6Path:       env.rc6Path,
		DaemonAlive:   func() bool { return false },
		KillDaemon:    func() {},
		ExecOutput:    execFn,
		Now:           func() time.Time { return env.now },
	})

	// Supply a caller context with a short 2-second deadline to ensure rollback
	// commands each get their own full apcupsdCommandTimeout (~20s), NOT inherited from caller.
	shortCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	battery := 33
	_, err := ctrl.UpdateUPSConfig(shortCtx, &dto.UPSConfigUpdateRequest{
		BatteryLevel: &battery,
	})
	if err == nil {
		t.Fatalf("expected error on start failure")
	}
	if len(rollbackDeadlines) < 3 {
		t.Fatalf("expected at least 3 rollback commands (stop, start, status), got %d", len(rollbackDeadlines))
	}
	for i, rem := range rollbackDeadlines {
		if rem < 15*time.Second {
			t.Errorf("rollback command[%d] deadline remaining = %v, expected independent ~%v budget", i, rem, apcupsdCommandTimeout)
		}
	}
}

func TestUPSConfigController_ModbusAllowsEmptyDevice(t *testing.T) {
	env := newUPSTestEnv(t, true, false, true, true)
	ctrl := env.controller(nil)

	upsType, device, enabled := "modbus", "", false
	for _, req := range []*dto.UPSConfigUpdateRequest{
		{UPSType: &upsType, Device: &device},
		{Enabled: &enabled},
	} {
		got, err := ctrl.UpdateUPSConfig(context.Background(), req)
		if err != nil {
			t.Fatalf("UpdateUPSConfig(%+v) error = %v", req, err)
		}
		if got.UPSType != "modbus" || got.Device != "" {
			t.Errorf("got ups_type=%q device=%q, want modbus with an empty device", got.UPSType, got.Device)
		}
	}
}

func TestMaskUPSDevice(t *testing.T) {
	tests := []struct {
		name    string
		upsType string
		device  string
		want    string
	}{
		{name: "empty", upsType: "pcnet", device: "", want: ""},
		{name: "pcnet ipv4 without port", upsType: "pcnet", device: "192.168.1.10:apc:secretpass", want: "192.168.1.10:apc:[REDACTED]"},
		{name: "pcnet ipv4 with port", upsType: "pcnet", device: "192.168.1.10:apc:secretpass:3052", want: "192.168.1.10:apc:[REDACTED]:3052"},
		{name: "pcnet ipv6 without port", upsType: "pcnet", device: "[2001:db8::1]:apc:secretpass", want: "[2001:db8::1]:apc:[REDACTED]"},
		{name: "pcnet ipv6 with port", upsType: "pcnet", device: "[::1]:apc:secretpass:3052", want: "[::1]:apc:[REDACTED]:3052"},
		{name: "pcnet passphrase containing colons", upsType: "pcnet", device: "192.168.1.10:apc:sec:ret:pass", want: "192.168.1.10:apc:[REDACTED]"},
		{name: "pcnet non-port fourth segment masked", upsType: "pcnet", device: "192.168.1.10:apc:sec:ret", want: "192.168.1.10:apc:[REDACTED]"},
		{name: "pcnet fewer than 3 segments", upsType: "pcnet", device: "192.168.1.10:apc", want: "192.168.1.10:apc"},
		{name: "snmp v1/v2c ipv4", upsType: "snmp", device: "192.168.1.10:161:APC:private", want: "192.168.1.10:161:APC:[REDACTED]"},
		{name: "snmp v1/v2c ipv6", upsType: "snmp", device: "[2001:db8::10]:161:APC:private", want: "[2001:db8::10]:161:APC:[REDACTED]"},
		{name: "snmp v3 multi-segment", upsType: "snmp", device: "192.168.1.10:161:APC:v3user:SHA:authpass:AES:privpass", want: "192.168.1.10:161:APC:[REDACTED]"},
		{name: "snmp fewer than 4 segments", upsType: "snmp", device: "192.168.1.10:161:APC", want: "192.168.1.10:161:APC"},
		{name: "ipv6 only bracket host", upsType: "snmp", device: "[2001:db8::10]", want: "[2001:db8::10]"},
		{name: "non-secret net unchanged", upsType: "net", device: "192.168.1.10:3551", want: "192.168.1.10:3551"},
		{name: "non-secret apcsmart unchanged", upsType: "apcsmart", device: "/dev/ttyS0", want: "/dev/ttyS0"},
		{name: "non-secret usb unchanged", upsType: "usb", device: "", want: ""},
		{name: "non-secret dumb unchanged", upsType: "dumb", device: "/dev/ttyS1", want: "/dev/ttyS1"},
		{name: "non-secret modbus unchanged", upsType: "modbus", device: "/dev/ttyUSB0", want: "/dev/ttyUSB0"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := maskUPSDevice(tc.upsType, tc.device); got != tc.want {
				t.Errorf("maskUPSDevice(%q, %q) = %q, want %q", tc.upsType, tc.device, got, tc.want)
			}
		})
	}
}

func TestUPSConfigController_CredentialMaskingAndRoundTrip(t *testing.T) {
	t.Run("pcnet and snmp credentials are masked on Get and Update while preserved on disk", func(t *testing.T) {
		env := newUPSTestEnv(t, true, true, true, true)
		env.runner.running = true
		ctrl := env.controller(nil)

		upsType := "pcnet"
		pcnetDev := "192.168.1.10:apc:testpassphrase:3052"
		updated, err := ctrl.UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{
			UPSType: &upsType,
			Device:  &pcnetDev,
		})
		if err != nil {
			t.Fatalf("UpdateUPSConfig(pcnet) error = %v", err)
		}
		if updated.Device != "192.168.1.10:apc:[REDACTED]:3052" {
			t.Fatalf("UpdateUPSConfig Device = %q, want masked", updated.Device)
		}

		// Disk retains the raw secret.
		confRaw, _ := os.ReadFile(env.confPath)
		if !strings.Contains(string(confRaw), "DEVICE "+pcnetDev) {
			t.Fatalf("apcupsd.conf missing real secret:\n%s", string(confRaw))
		}
		cfgRaw, _ := os.ReadFile(env.pluginCfgPath)
		if !strings.Contains(string(cfgRaw), `DEVICE="`+pcnetDev+`"`) {
			t.Fatalf("dynamix.apcupsd.cfg missing real secret:\n%s", string(cfgRaw))
		}

		// GetUPSConfig returns masked credential.
		got, err := ctrl.GetUPSConfig(context.Background())
		if err != nil {
			t.Fatalf("GetUPSConfig error = %v", err)
		}
		if got.Device != "192.168.1.10:apc:[REDACTED]:3052" {
			t.Fatalf("GetUPSConfig Device = %q, want masked", got.Device)
		}

		// Partial update omitting device preserves the real secret on disk.
		battery := 22
		updated, err = ctrl.UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{
			BatteryLevel: &battery,
		})
		if err != nil {
			t.Fatalf("partial UpdateUPSConfig error = %v", err)
		}
		if updated.Device != "192.168.1.10:apc:[REDACTED]:3052" {
			t.Fatalf("partial UpdateUPSConfig Device = %q, want masked", updated.Device)
		}
		confRaw, _ = os.ReadFile(env.confPath)
		if !strings.Contains(string(confRaw), "DEVICE "+pcnetDev) {
			t.Fatalf("partial update lost real secret:\n%s", string(confRaw))
		}

		// GET-modify-PUT round-trip echoing the exact masked value preserves real secret on disk.
		echoMasked := got.Device
		minutes := 6
		updated, err = ctrl.UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{
			UPSType: &upsType,
			Device:  &echoMasked,
			Minutes: &minutes,
		})
		if err != nil {
			t.Fatalf("round-trip UpdateUPSConfig error = %v", err)
		}
		if updated.Device != "192.168.1.10:apc:[REDACTED]:3052" {
			t.Fatalf("round-trip Device = %q, want masked", updated.Device)
		}
		confRaw, _ = os.ReadFile(env.confPath)
		if !strings.Contains(string(confRaw), "DEVICE "+pcnetDev) {
			t.Fatalf("round-trip lost real secret on disk:\n%s", string(confRaw))
		}

		// Bogus [REDACTED] value that does not match current masked device is rejected with ErrInvalidRequest.
		bogus := "192.168.1.99:apc:[REDACTED]:3052"
		if _, err := ctrl.UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{
			Device: &bogus,
		}); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("bogus [REDACTED] err = %v, want ErrInvalidRequest", err)
		}

		// Switching ups_type while echoing old [REDACTED] is also rejected.
		snmpType := "snmp"
		if _, err := ctrl.UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{
			UPSType: &snmpType,
			Device:  &echoMasked,
		}); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("type-change with [REDACTED] err = %v, want ErrInvalidRequest", err)
		}

		// Setting a new SNMP secret succeeds and returns masked community.
		snmpDev := "[2001:db8::2]:161:APC:myCommunity:v3auth"
		updated, err = ctrl.UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{
			UPSType: &snmpType,
			Device:  &snmpDev,
		})
		if err != nil {
			t.Fatalf("UpdateUPSConfig(snmp) error = %v", err)
		}
		if updated.Device != "[2001:db8::2]:161:APC:[REDACTED]" {
			t.Fatalf("snmp masked Device = %q", updated.Device)
		}
		confRaw, _ = os.ReadFile(env.confPath)
		if !strings.Contains(string(confRaw), "DEVICE "+snmpDev) {
			t.Fatalf("apcupsd.conf missing real snmp secret:\n%s", string(confRaw))
		}
	})
}

func TestUPSConfigController_StatusErrorsAndContextCancellation(t *testing.T) {
	t.Run("pre-canceled context aborts GetUPSConfig and UpdateUPSConfig without touching daemon", func(t *testing.T) {
		env := newUPSTestEnv(t, true, true, true, true)
		env.runner.running = true
		ctrl := env.controller(nil)

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		if _, err := ctrl.GetUPSConfig(canceledCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("GetUPSConfig(canceled) err = %v, want context.Canceled", err)
		}
		battery := 25
		if _, err := ctrl.UpdateUPSConfig(canceledCtx, &dto.UPSConfigUpdateRequest{BatteryLevel: &battery}); !errors.Is(err, context.Canceled) {
			t.Fatalf("UpdateUPSConfig(canceled) err = %v, want context.Canceled", err)
		}
		if calls := env.runner.snapshotCalls(); len(calls) != 0 {
			t.Errorf("expected zero rc.apcupsd calls on canceled context, got %v", calls)
		}
	})

	t.Run("context canceled while waiting for controller mutex aborts without stopping daemon", func(t *testing.T) {
		env := newUPSTestEnv(t, true, true, true, true)
		env.runner.running = true
		ctrl := env.controller(nil)

		// Hold c.mu so the update call blocks waiting for the lock.
		ctrl.mu.Lock()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		battery := 30
		go func() {
			_, err := ctrl.UpdateUPSConfig(ctx, &dto.UPSConfigUpdateRequest{BatteryLevel: &battery})
			done <- err
		}()

		time.Sleep(15 * time.Millisecond)
		cancel()
		ctrl.mu.Unlock()

		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("UpdateUPSConfig err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("UpdateUPSConfig did not finish after lock release")
		}
		if calls := env.runner.snapshotCalls(); len(calls) != 0 {
			t.Errorf("canceled waiter must not invoke rc.apcupsd, got calls=%v", calls)
		}
		if !env.runner.isRunning() {
			t.Errorf("daemon must remain running when waiter was canceled")
		}
	})

	t.Run("status execution errors abort UpdateUPSConfig before stopping daemon or editing files", func(t *testing.T) {
		statusErrCases := []struct {
			name string
			exec func(ctx context.Context, cmd string, args ...string) (string, error)
		}{
			{
				name: "context canceled during status",
				exec: func(_ context.Context, _ string, _ ...string) (string, error) {
					return "", context.Canceled
				},
			},
			{
				name: "permission denied during status",
				exec: func(_ context.Context, _ string, _ ...string) (string, error) {
					return "", os.ErrPermission
				},
			},
			{
				name: "unexpected non-zero exit code 2 from status",
				exec: func(ctx context.Context, _ string, _ ...string) (string, error) {
					_, err := lib.ExecCommandOutputWithContext(ctx, "/bin/sh", "-c", "exit 2")
					return "syntax error\n", err
				},
			},
			{
				name: "generic error without stopped output",
				exec: func(_ context.Context, _ string, _ ...string) (string, error) {
					return "unexpected failure\n", errors.New("boom")
				},
			},
		}

		for _, tc := range statusErrCases {
			t.Run(tc.name, func(t *testing.T) {
				env := newUPSTestEnv(t, true, true, true, true)
				var calls []string
				ctrl := NewUPSConfigController(UPSConfigOptions{
					PluginCfgPath: env.pluginCfgPath,
					ConfPath:      env.confPath,
					RcScriptPath:  env.rcScriptPath,
					Rc6Path:       env.rc6Path,
					DaemonAlive:   func() bool { return false },
					KillDaemon:    func() {},
					ExecOutput: func(ctx context.Context, cmd string, args ...string) (string, error) {
						if len(args) > 0 {
							calls = append(calls, args[0])
						}
						return tc.exec(ctx, cmd, args...)
					},
					Now: func() time.Time { return env.now },
				})

				if _, err := ctrl.GetUPSConfig(context.Background()); err == nil {
					t.Errorf("GetUPSConfig() expected status error, got nil")
				}

				battery := 25
				if _, err := ctrl.UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{BatteryLevel: &battery}); err == nil {
					t.Fatalf("UpdateUPSConfig() expected status error, got nil")
				}
				for _, c := range calls {
					if c == "stop" || c == "start" {
						t.Errorf("must not call %q after status error; calls=%v", c, calls)
					}
				}
				gotConf, _ := os.ReadFile(env.confPath)
				if string(gotConf) != sampleApcupsdConf {
					t.Errorf("apcupsd.conf modified despite status error")
				}
			})
		}
	})

	t.Run("real ExitError exit code 1 and exit 0 with stopped text are recognized as stopped", func(t *testing.T) {
		env := newUPSTestEnv(t, true, true, true, true)
		ctrl := NewUPSConfigController(UPSConfigOptions{
			PluginCfgPath: env.pluginCfgPath,
			ConfPath:      env.confPath,
			RcScriptPath:  env.rcScriptPath,
			Rc6Path:       env.rc6Path,
			DaemonAlive:   func() bool { return false },
			KillDaemon:    func() {},
			ExecOutput: func(ctx context.Context, _ string, _ ...string) (string, error) {
				return lib.ExecCommandOutputWithContext(ctx, "/bin/sh", "-c", "exit 1")
			},
			Now: func() time.Time { return env.now },
		})
		running, err := ctrl.queryDaemonRunning(context.Background())
		if err != nil || running {
			t.Fatalf("exit code 1 => running=%v err=%v, want false, nil", running, err)
		}

		env.runner.statusOutput = "apcupsd is stopped\n"
		running, err = env.controller(nil).queryDaemonRunning(context.Background())
		if err != nil || running {
			t.Fatalf("stopped output => running=%v err=%v, want false, nil", running, err)
		}
	})
}

func TestUPSConfigController_CanceledStopRecovery(t *testing.T) {
	t.Run("canceled stop after daemon died restarts apcupsd with non-canceled context", func(t *testing.T) {
		env := newUPSTestEnv(t, true, true, true, true)
		env.runner.running = true

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var sawRecoveryStart bool
		var recoveryCtxErr error
		origExec := env.runner.exec
		ctrl := NewUPSConfigController(UPSConfigOptions{
			PluginCfgPath: env.pluginCfgPath,
			ConfPath:      env.confPath,
			RcScriptPath:  env.rcScriptPath,
			Rc6Path:       env.rc6Path,
			DaemonAlive:   func() bool { return false },
			KillDaemon:    func() {},
			ExecOutput: func(execCtx context.Context, cmd string, args ...string) (string, error) {
				if len(args) > 0 && args[0] == "stop" {
					// Simulate rc.apcupsd stop killing the daemon, then caller canceling before exit.
					env.runner.mu.Lock()
					env.runner.running = false
					env.runner.mu.Unlock()
					cancel()
					return "Stopping apcupsd...\n", context.Canceled
				}
				if len(args) > 0 && args[0] == "start" {
					sawRecoveryStart = true
					recoveryCtxErr = execCtx.Err()
				}
				return origExec(execCtx, cmd, args...)
			},
			Now: func() time.Time { return env.now },
		})

		battery := 30
		_, err := ctrl.UpdateUPSConfig(ctx, &dto.UPSConfigUpdateRequest{BatteryLevel: &battery})
		if err == nil {
			t.Fatalf("expected error on canceled stop")
		}
		if !strings.Contains(err.Error(), "previously running daemon restarted") {
			t.Errorf("expected recovery restart confirmation, got: %v", err)
		}
		if !sawRecoveryStart {
			t.Errorf("expected recovery start to be invoked")
		}
		if recoveryCtxErr != nil {
			t.Errorf("recovery start received canceled context: %v", recoveryCtxErr)
		}
		if !env.runner.isRunning() {
			t.Errorf("daemon must be left running after canceled-stop recovery")
		}
		gotConf, _ := os.ReadFile(env.confPath)
		if string(gotConf) != sampleApcupsdConf {
			t.Errorf("apcupsd.conf must stay untouched on stop failure")
		}
	})

	t.Run("failed stop where daemon is still running does not restart redundantly", func(t *testing.T) {
		env := newUPSTestEnv(t, true, true, true, true)
		env.runner.running = true
		env.runner.failStop = errors.New("stop permission error")

		battery := 30
		_, err := env.controller(nil).UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{BatteryLevel: &battery})
		if err == nil {
			t.Fatalf("expected error on failed stop")
		}
		if !strings.Contains(err.Error(), "daemon still running") {
			t.Errorf("expected daemon still running note, got: %v", err)
		}
		for _, c := range env.runner.snapshotCalls() {
			if c == "start" {
				t.Errorf("should not call start when daemon is still running; calls=%v", env.runner.snapshotCalls())
			}
		}
	})

	t.Run("failed stop where daemon died and recovery restart fails reports recovery failure", func(t *testing.T) {
		env := newUPSTestEnv(t, true, true, true, true)
		env.runner.running = true
		env.runner.failStart = errors.New("usb unplugged")

		origExec := env.runner.exec
		ctrl := NewUPSConfigController(UPSConfigOptions{
			PluginCfgPath: env.pluginCfgPath,
			ConfPath:      env.confPath,
			RcScriptPath:  env.rcScriptPath,
			Rc6Path:       env.rc6Path,
			DaemonAlive:   func() bool { return false },
			KillDaemon:    func() {},
			ExecOutput: func(execCtx context.Context, cmd string, args ...string) (string, error) {
				if len(args) > 0 && args[0] == "stop" {
					env.runner.mu.Lock()
					env.runner.running = false
					env.runner.mu.Unlock()
					return "", errors.New("stop interrupted")
				}
				return origExec(execCtx, cmd, args...)
			},
			Now: func() time.Time { return env.now },
		})

		battery := 30
		_, err := ctrl.UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{BatteryLevel: &battery})
		if err == nil || !strings.Contains(err.Error(), "recovery restart failed") {
			t.Fatalf("err = %v, want recovery restart failed", err)
		}
	})
}

func TestPatchRc6Killpower_CommentsAndNonInvocations(t *testing.T) {
	t.Run("inline comment mentioning apccontrol does not skip inserting killpower and is preserved", func(t *testing.T) {
		input := "#!/bin/sh\n/sbin/poweroff # apccontrol hook\n"
		want := "#!/bin/sh\n/etc/apcupsd/apccontrol killpower; /sbin/poweroff # apccontrol hook\n"

		got, changed := patchRc6Killpower([]byte(input), true)
		if !changed || string(got) != want {
			t.Fatalf("enable mismatch: changed=%v\ngot:  %q\nwant: %q", changed, string(got), want)
		}

		restored, changedDisable := patchRc6Killpower(got, false)
		if !changedDisable || string(restored) != input {
			t.Fatalf("disable mismatch: changed=%v\ngot:  %q\nwant: %q", changedDisable, string(restored), input)
		}
	})

	t.Run("test check and variable/echo mentions of apccontrol do not skip inserting hook", func(t *testing.T) {
		input := strings.Join([]string{
			"#!/bin/sh",
			`if [ -x /etc/apcupsd/apccontrol ]; then`,
			`  HOOK="/etc/apcupsd/apccontrol killpower"`,
			`  echo "/etc/apcupsd/apccontrol killpower"`,
			`  test -x /etc/apcupsd/apccontrol`,
			`fi`,
			`  run /sbin/poweroff # halt system`,
			"",
		}, "\n")
		want := strings.Join([]string{
			"#!/bin/sh",
			`if [ -x /etc/apcupsd/apccontrol ]; then`,
			`  HOOK="/etc/apcupsd/apccontrol killpower"`,
			`  echo "/etc/apcupsd/apccontrol killpower"`,
			`  test -x /etc/apcupsd/apccontrol`,
			`fi`,
			`  run /etc/apcupsd/apccontrol killpower; /sbin/poweroff # halt system`,
			"",
		}, "\n")

		got, changed := patchRc6Killpower([]byte(input), true)
		if !changed || string(got) != want {
			t.Fatalf("enable mismatch: changed=%v\ngot:\n%s\nwant:\n%s", changed, string(got), want)
		}

		restored, changedDisable := patchRc6Killpower(got, false)
		if !changedDisable || string(restored) != input {
			t.Fatalf("disable mismatch: changed=%v\ngot:\n%s\nwant:\n%s", changedDisable, string(restored), input)
		}
	})

	t.Run("real conditional apccontrol killpower invocation is detected and skipped", func(t *testing.T) {
		input := "#!/bin/sh\n[ -x /etc/apcupsd/apccontrol ] && /etc/apcupsd/apccontrol killpower\n/sbin/poweroff\n"
		got, changed := patchRc6Killpower([]byte(input), true)
		if changed || string(got) != input {
			t.Fatalf("expected existing killpower invocation to prevent duplicate: changed=%v got=%q", changed, string(got))
		}
	})

	t.Run("disable leaves inline comment containing killpower string untouched", func(t *testing.T) {
		input := "#!/bin/sh\necho done # /etc/apcupsd/apccontrol killpower; /sbin/poweroff\n"
		got, changed := patchRc6Killpower([]byte(input), false)
		if changed || string(got) != input {
			t.Fatalf("expected inline comment untouched on disable: changed=%v got=%q", changed, string(got))
		}
	})

	t.Run("empty rc.6 and rc.6 without poweroff are no-ops", func(t *testing.T) {
		if got, changed := patchRc6Killpower(nil, true); changed || len(got) != 0 {
			t.Errorf("empty rc.6 => changed=%v got=%q", changed, string(got))
		}
		noPoweroff := "#!/bin/sh\necho bye\n"
		if got, changed := patchRc6Killpower([]byte(noPoweroff), true); changed || string(got) != noPoweroff {
			t.Errorf("no poweroff => changed=%v got=%q", changed, string(got))
		}
	})

	t.Run("shell comment and word tokenizer handle single quotes, double quotes, escapes, and assignments", func(t *testing.T) {
		code, comment := splitShellInlineComment(`echo 'not # a comment' \#escaped; /etc/apcupsd/apccontrol killpower # real comment`)
		if comment != "# real comment" {
			t.Errorf("comment = %q, want # real comment", comment)
		}
		if !hasRc6KillpowerInvocation(code) {
			t.Errorf("expected killpower invocation detected in %q", code)
		}
		if hasRc6KillpowerInvocation(`echo 'a;b' "c;d" \; && 1BAD=val echo ok`) {
			t.Errorf("unexpected killpower match")
		}
		if isShellAssignmentWord("1BAD=val") || isShellAssignmentWord("NOEQ") || !isShellAssignmentWord("FOO_1=bar") {
			t.Errorf("unexpected isShellAssignmentWord behavior")
		}
		if isValidPortSegment("") || isValidPortSegment("0") || isValidPortSegment("70000") || !isValidPortSegment("3052") {
			t.Errorf("unexpected isValidPortSegment behavior")
		}
	})
}

func TestPatchApcupsdConf_PreservesInlineCommentsAndEdgeCases(t *testing.T) {
	orig := strings.Join([]string{
		"## apcupsd.conf v1.1 ##",
		"UPSCABLE usb\t# cable type",
		"UPSTYPE apcsmart # driver",
		"DEVICE /dev/ttyS0 # serial device",
		"BATTERYLEVEL 15 # percent",
		"BATTERYLEVEL 99 # duplicate to drop",
		"MINUTES 10   # runtime limit",
		"TIMEOUT 0 # disabled",
		"CUSTOM_KEEP foo # untouched comment",
		"",
	}, "\n")

	target := &dto.UPSConfig{
		UPSCable:     "usb",
		UPSType:      "usb",
		Device:       "",
		BatteryLevel: 20,
		Minutes:      5,
		Timeout:      30,
	}

	got := string(patchApcupsdConf([]byte(orig), target))
	wantLines := []string{
		"UPSCABLE usb\t# cable type",
		"UPSTYPE usb # driver",
		"DEVICE # serial device",
		"BATTERYLEVEL 20 # percent",
		"MINUTES 5   # runtime limit",
		"TIMEOUT 30 # disabled",
		"CUSTOM_KEEP foo # untouched comment",
		"NISIP 0.0.0.0",
	}
	for _, want := range wantLines {
		if !strings.Contains(got, want) {
			t.Errorf("patched apcupsd.conf missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "duplicate to drop") {
		t.Errorf("duplicate BATTERYLEVEL line was not deduplicated:\n%s", got)
	}

	// Verify CRLF without trailing newline appends missing keys cleanly.
	crlfOrig := "UPSCABLE usb\r\nUPSTYPE usb"
	crlfGot := string(patchApcupsdConf([]byte(crlfOrig), target))
	if !strings.Contains(crlfGot, "\r\nDEVICE\r\n") || !strings.Contains(crlfGot, "\r\nNISIP 0.0.0.0\r\n") {
		t.Errorf("CRLF patch mismatch: %q", crlfGot)
	}
}

func TestUPSConfigController_DefaultsParsersAndErrorPaths(t *testing.T) {
	t.Run("NewUPSConfigController fills defaults and SetOnUpdatedIfNil does not overwrite", func(t *testing.T) {
		ctrl := NewUPSConfigController(UPSConfigOptions{})
		if ctrl.pluginCfgPath == "" || ctrl.confPath == "" || ctrl.rcScriptPath == "" || ctrl.rc6Path == "" || ctrl.execOutput == nil || ctrl.now == nil {
			t.Fatalf("expected all zero-value options to be defaulted: %+v", ctrl)
		}
		called := 0
		ctrl.SetOnUpdatedIfNil(func() { called = 1 })
		ctrl.SetOnUpdatedIfNil(func() { called = 2 })
		ctrl.onUpdated()
		if called != 1 {
			t.Errorf("SetOnUpdatedIfNil overwrote existing callback: called=%d, want 1", called)
		}
	})

	t.Run("nil context is accepted by GetUPSConfig and UpdateUPSConfig", func(t *testing.T) {
		env := newUPSTestEnv(t, true, true, true, true)
		env.runner.running = true
		ctrl := env.controller(nil)

		if _, err := ctrl.GetUPSConfig(nil); err != nil {
			t.Fatalf("GetUPSConfig(nil) error = %v", err)
		}
		mins := 9
		timeout := 45
		kill := false
		if _, err := ctrl.UpdateUPSConfig(nil, &dto.UPSConfigUpdateRequest{
			Minutes: &mins,
			Timeout: &timeout,
			KillUPS: &kill,
		}); err != nil {
			t.Fatalf("UpdateUPSConfig(nil) error = %v", err)
		}
	})

	t.Run("directory and oversized file errors in readRegularFileOptional and Get/Update", func(t *testing.T) {
		dir := t.TempDir()
		if _, _, _, err := readRegularFileOptional(dir, 1024); err == nil {
			t.Errorf("expected error for directory")
		}
		bigPath := filepath.Join(dir, "big.conf")
		if err := os.WriteFile(bigPath, []byte(strings.Repeat("a", 64)), 0o644); err != nil {
			t.Fatalf("write big file: %v", err)
		}
		if _, _, _, err := readRegularFileOptional(bigPath, 16); err == nil {
			t.Errorf("expected error for oversized file")
		}

		// Directory as pluginCfgPath causes GetUPSConfig and UpdateUPSConfig to fail cleanly.
		env := newUPSTestEnv(t, true, false, true, true)
		if err := os.MkdirAll(env.pluginCfgPath, 0o755); err != nil {
			t.Fatalf("mkdir cfg dir: %v", err)
		}
		if _, err := env.controller(nil).GetUPSConfig(context.Background()); err == nil {
			t.Errorf("expected GetUPSConfig error when pluginCfgPath is directory")
		}
		b := true
		if _, err := env.controller(nil).UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{Enabled: &b}); err == nil {
			t.Errorf("expected UpdateUPSConfig error when pluginCfgPath is directory")
		}

		// Directory as rcScriptPath returns ErrUnavailable on Update and (false, nil) on queryDaemonRunning.
		env2 := newUPSTestEnv(t, true, true, false, true)
		if err := os.MkdirAll(env2.rcScriptPath, 0o755); err != nil {
			t.Fatalf("mkdir rc dir: %v", err)
		}
		ctrl2 := env2.controller(nil)
		if running, err := ctrl2.queryDaemonRunning(context.Background()); err != nil || running {
			t.Errorf("queryDaemonRunning on dir = (%v, %v), want (false, nil)", running, err)
		}
		if _, err := ctrl2.UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{Enabled: &b}); !errors.Is(err, ErrUnavailable) {
			t.Errorf("UpdateUPSConfig with dir rcScriptPath err = %v, want ErrUnavailable", err)
		}

		// Directory as confPath fails UpdateUPSConfig before touching daemon.
		env3 := newUPSTestEnv(t, false, true, true, true)
		if err := os.MkdirAll(env3.confPath, 0o755); err != nil {
			t.Fatalf("mkdir conf dir: %v", err)
		}
		if _, err := env3.controller(nil).UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{Enabled: &b}); err == nil {
			t.Errorf("expected UpdateUPSConfig error when confPath is directory")
		}
	})

	t.Run("step 1 and step 2 atomic write failures roll back and restart daemon", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("read-only directory permission check is bypassed when running as root")
		}
		// Step 1 failure: apcupsd.conf directory read-only.
		env1 := newUPSTestEnv(t, true, true, true, true)
		env1.runner.running = true
		confDir := filepath.Dir(env1.confPath)
		if err := os.Chmod(confDir, 0o555); err != nil {
			t.Fatalf("chmod conf dir: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(confDir, 0o755) })
		battery := 18
		if _, err := env1.controller(nil).UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{BatteryLevel: &battery}); err == nil {
			t.Errorf("expected step 1 write failure")
		}
		if !env1.runner.isRunning() {
			t.Errorf("daemon must be restarted after step 1 failure")
		}

		// Step 2 failure: dynamix.apcupsd.cfg directory read-only.
		env2 := newUPSTestEnv(t, true, true, true, true)
		env2.runner.running = true
		cfgDir := filepath.Dir(env2.pluginCfgPath)
		if err := os.Chmod(cfgDir, 0o555); err != nil {
			t.Fatalf("chmod cfg dir: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(cfgDir, 0o755) })
		if _, err := env2.controller(nil).UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{BatteryLevel: &battery}); err == nil {
			t.Errorf("expected step 2 write failure")
		}
		if !env2.runner.isRunning() {
			t.Errorf("daemon must be restarted after step 2 failure")
		}
		gotConf, _ := os.ReadFile(env2.confPath)
		if string(gotConf) != sampleApcupsdConf {
			t.Errorf("apcupsd.conf not restored after step 2 failure")
		}
	})

	t.Run("patchDynamixApcupsdCfg and parseDynamixCfg handle comments, duplicates, CRLF, and malformed lines", func(t *testing.T) {
		raw := "# comment\r\n; semicolon\r\nMALFORMED_LINE\r\n=emptykey\r\nSERVICE='enable'\r\nSERVICE=\"disable\"\r\nEXTRA=\"keep\""
		parsed := parseDynamixCfg([]byte(raw))
		if parsed["EXTRA"] != "keep" || parsed["SERVICE"] != "disable" {
			t.Errorf("parseDynamixCfg got %v", parsed)
		}
		patched := string(patchDynamixApcupsdCfg([]byte(raw), &dto.UPSConfig{
			Enabled:      true,
			UPSCable:     "usb",
			UPSType:      "usb",
			BatteryLevel: 10,
			Minutes:      10,
			Timeout:      0,
		}))
		if strings.Count(patched, "SERVICE=") != 1 {
			t.Errorf("expected duplicate SERVICE deduplicated:\n%s", patched)
		}
		if !strings.Contains(patched, "\r\nKILLUPS=\"no\"\r\n") {
			t.Errorf("expected CRLF appended keys:\n%q", patched)
		}
	})

	t.Run("lockConfigPathsDeterministic ignores empty and duplicate paths", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "a.conf")
		unlock := lockConfigPathsDeterministic("", p, p)
		unlock()
	})

	t.Run("computeTargetUPSConfig validates corrupted pre-existing values", func(t *testing.T) {
		b := true
		neg := -1
		cases := []struct {
			name    string
			current dto.UPSConfig
		}{
			{name: "invalid existing ups_cable", current: dto.UPSConfig{UPSCable: "bogus", UPSType: "usb"}},
			{name: "invalid existing ups_type", current: dto.UPSConfig{UPSCable: "usb", UPSType: "bogus"}},
			{name: "invalid existing custom cable", current: dto.UPSConfig{UPSCable: "custom", CustomUPSCable: "bad;cable", UPSType: "usb"}},
			{name: "invalid existing device", current: dto.UPSConfig{UPSCable: "usb", UPSType: "net", Device: "bad;dev"}},
			{name: "invalid existing battery_level", current: dto.UPSConfig{UPSCable: "usb", UPSType: "usb", BatteryLevel: 200}},
			{name: "invalid existing minutes", current: dto.UPSConfig{UPSCable: "usb", UPSType: "usb", Minutes: -1}},
			{name: "invalid existing timeout", current: dto.UPSConfig{UPSCable: "usb", UPSType: "usb", Timeout: -1}},
			{name: "invalid existing override", current: dto.UPSConfig{UPSCable: "usb", UPSType: "usb", OverrideUPSCapacity: &neg}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := computeTargetUPSConfig(&tc.current, &dto.UPSConfigUpdateRequest{Enabled: &b}); !errors.Is(err, ErrInvalidRequest) {
					t.Errorf("err = %v, want ErrInvalidRequest", err)
				}
			})
		}
	})

	t.Run("rollback records stop error when post-start stop fails and daemon stays running", func(t *testing.T) {
		env := newUPSTestEnv(t, true, true, true, true)
		env.runner.running = true

		var startCount int
		origExec := env.runner.exec
		ctrl := NewUPSConfigController(UPSConfigOptions{
			PluginCfgPath: env.pluginCfgPath,
			ConfPath:      env.confPath,
			RcScriptPath:  env.rcScriptPath,
			Rc6Path:       env.rc6Path,
			DaemonAlive:   func() bool { return false },
			KillDaemon:    func() {},
			ExecOutput: func(ctx context.Context, cmd string, args ...string) (string, error) {
				if len(args) > 0 && args[0] == "start" {
					startCount++
					if startCount == 1 {
						// Fail start (say output says Failed) while leaving running=true so rollback stop fails too.
						env.runner.mu.Lock()
						env.runner.running = true
						env.runner.failStop = errors.New("cannot stop")
						env.runner.mu.Unlock()
						return "Starting apcupsd... Failed.\n", nil
					}
				}
				return origExec(ctx, cmd, args...)
			},
			Now: func() time.Time { return env.now },
		})

		battery := 25
		_, err := ctrl.UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{BatteryLevel: &battery})
		if err == nil || !strings.Contains(err.Error(), "stop apcupsd") {
			t.Fatalf("err = %v, want rollback incomplete mentioning stop apcupsd", err)
		}
	})
}

func TestUPSConfigController_WaitsForDaemonExit(t *testing.T) {
	t.Run("disable reports stopped only after the process has exited", func(t *testing.T) {
		env := newUPSTestEnv(t, true, true, true, true)
		env.runner.running = true
		env.runner.exitChecks = 2
		got, err := env.controller(nil).UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{Enabled: boolPtr(false)})
		if err != nil || got.Running {
			t.Fatalf("got %+v, err = %v, want stopped", got, err)
		}
		if env.runner.exitChecks != 0 || env.runner.kills != 0 {
			t.Errorf("process checks left = %d, kills = %d, want 0", env.runner.exitChecks, env.runner.kills)
		}
	})

	t.Run("a daemon that ignores the stop signal is killed and restarted", func(t *testing.T) {
		env := newUPSTestEnv(t, true, true, true, true)
		env.runner.running = true
		env.runner.exitChecks = 1 << 30
		battery := 30
		got, err := env.controller(nil).UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{BatteryLevel: &battery})
		if err != nil || !got.Running || env.runner.kills != 1 {
			t.Fatalf("got %+v, err = %v, kills = %d", got, err, env.runner.kills)
		}
	})

	t.Run("a daemon that cannot be killed fails the update and changes nothing", func(t *testing.T) {
		env := newUPSTestEnv(t, true, true, true, true)
		env.runner.running = true
		env.runner.exitChecks = 1 << 30
		env.runner.unkillable = true
		_, err := env.controller(nil).UpdateUPSConfig(context.Background(), &dto.UPSConfigUpdateRequest{Enabled: boolPtr(false)})
		if err == nil || !strings.Contains(err.Error(), "daemon still running") {
			t.Fatalf("err = %v, want daemon still running", err)
		}
		if calls := env.runner.snapshotCalls(); slices.Contains(calls, "start") {
			t.Errorf("started a second daemon: %v", calls)
		}
		if cfg, _ := os.ReadFile(env.pluginCfgPath); string(cfg) != sampleDynamixApcupsdCfg {
			t.Error("dynamix.apcupsd.cfg changed")
		}
	})
}

func TestHostProcessIDsSkipsContainers(t *testing.T) {
	root := t.TempDir()
	for dir, proc := range map[string][2]string{
		"1":  {"init", "mnt:[1]"},
		"10": {"apcupsd", "mnt:[1]"},
		"20": {"apcupsd", "mnt:[2]"},
		"30": {"sshd", "mnt:[1]"},
	} {
		if err := os.MkdirAll(filepath.Join(root, dir, "ns"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, dir, "comm"), []byte(proc[0]+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(proc[1], filepath.Join(root, dir, "ns", "mnt")); err != nil {
			t.Fatal(err)
		}
	}
	if got := hostProcessIDs(root, "apcupsd"); !slices.Equal(got, []int{10}) {
		t.Errorf("got %v, want [10]", got)
	}
}

func TestUPSConfigController_InterruptedStopRestartsDaemon(t *testing.T) {
	env := newUPSTestEnv(t, true, true, true, true)
	env.runner.running = true
	ctrl := env.controller(nil)
	ctrl.execOutput = func(ctx context.Context, cmd string, args ...string) (string, error) {
		if args[0] != "stop" {
			return env.runner.exec(ctx, cmd, args...)
		}
		// The signal was sent, but the script was interrupted and the daemon needs
		// a moment to exit.
		env.runner.mu.Lock()
		defer env.runner.mu.Unlock()
		env.runner.running = false
		env.runner.exitChecks = 2
		return "", context.DeadlineExceeded
	}
	battery := 30
	_, err := ctrl.UpdateUPSConfig(t.Context(), &dto.UPSConfigUpdateRequest{BatteryLevel: &battery})
	if err == nil || !strings.Contains(err.Error(), "previously running daemon restarted") || !env.runner.isRunning() {
		t.Fatalf("err = %v, running = %v, want the daemon restarted", err, env.runner.isRunning())
	}
}
