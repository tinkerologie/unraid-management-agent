package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

const apiSampleApcupsdConf = `## apcupsd.conf v1.1 ##
# Stock comment
UPSNAME LabUPS
UPSCABLE usb
UPSTYPE usb
DEVICE
BATTERYLEVEL 10
MINUTES 10
TIMEOUT 0
NETSERVER on
NISIP 127.0.0.1
MODELNAME APC Back-UPS 1500
`

const apiSampleDynamixCfg = `SERVICE="enable"
UPSCABLE="usb"
CUSTOMUPSCABLE=""
UPSTYPE="usb"
DEVICE=""
OVERRIDE_UPS_CAPACITY="1000"
BATTERYLEVEL="10"
MINUTES="10"
TIMEOUT="0"
KILLUPS="no"
CUSTOM_EXTRA="keep"
`

const apiSampleRc6 = `#!/bin/sh
/sbin/poweroff
`

type apiFakeRcRunner struct {
	mu        sync.Mutex
	running   bool
	failStart error
}

func (r *apiFakeRcRunner) exec(_ context.Context, _ string, args ...string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(args) == 0 {
		return "", errors.New("missing action")
	}
	switch args[0] {
	case "status":
		if r.running {
			return "apcupsd is running\n", nil
		}
		return "apcupsd is not running\n", errors.New("exit status 1")
	case "stop":
		r.running = false
		return "Stopping apcupsd... Done.\n", nil
	case "start":
		if r.failStart != nil {
			return "Starting apcupsd... Failed.\n", r.failStart
		}
		r.running = true
		return "Starting apcupsd... Done.\n", nil
	default:
		return "", errors.New("unknown action")
	}
}

func setupUPSAPITestServer(
	t *testing.T,
	ctx *domain.Context,
	writeConf, writeCfg, writeRcScript, writeRc6 bool,
) (*Server, *apiFakeRcRunner, string) {
	t.Helper()
	dir := t.TempDir()
	confPath := filepath.Join(dir, "etc", "apcupsd", "apcupsd.conf")
	cfgPath := filepath.Join(dir, "boot", "config", "plugins", "dynamix.apcupsd", "dynamix.apcupsd.cfg")
	rcScriptPath := filepath.Join(dir, "etc", "rc.d", "rc.apcupsd")
	rc6Path := filepath.Join(dir, "etc", "rc.d", "rc.6")

	if writeConf {
		if err := os.MkdirAll(filepath.Dir(confPath), 0o755); err != nil {
			t.Fatalf("mkdir conf: %v", err)
		}
		if err := os.WriteFile(confPath, []byte(apiSampleApcupsdConf), 0o644); err != nil {
			t.Fatalf("write conf: %v", err)
		}
	}
	if writeCfg {
		if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
			t.Fatalf("mkdir cfg: %v", err)
		}
		if err := os.WriteFile(cfgPath, []byte(apiSampleDynamixCfg), 0o600); err != nil {
			t.Fatalf("write cfg: %v", err)
		}
	}
	if writeRcScript {
		if err := os.MkdirAll(filepath.Dir(rcScriptPath), 0o755); err != nil {
			t.Fatalf("mkdir rc.d: %v", err)
		}
		if err := os.WriteFile(rcScriptPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatalf("write rc.apcupsd: %v", err)
		}
	}
	if writeRc6 {
		if err := os.MkdirAll(filepath.Dir(rc6Path), 0o755); err != nil {
			t.Fatalf("mkdir rc.6: %v", err)
		}
		if err := os.WriteFile(rc6Path, []byte(apiSampleRc6), 0o755); err != nil {
			t.Fatalf("write rc.6: %v", err)
		}
	}

	runner := &apiFakeRcRunner{running: true}
	ctrl := controllers.NewUPSConfigController(controllers.UPSConfigOptions{
		PluginCfgPath: cfgPath,
		ConfPath:      confPath,
		RcScriptPath:  rcScriptPath,
		Rc6Path:       rc6Path,
		DaemonAlive:   func() bool { return false },
		KillDaemon:    func() {},
		ExecOutput:    runner.exec,
		Now:           func() time.Time { return time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC) },
	})

	server := NewServer(ctx)
	server.SetUPSConfigController(ctrl)
	t.Cleanup(func() { server.Stop() })
	return server, runner, dir
}

func TestUPSConfigHTTP_GetSuccessAndUnavailable(t *testing.T) {
	t.Run("GET returns merged config and live running state", func(t *testing.T) {
		ctx := &domain.Context{Hub: domain.NewEventBus(16)}
		server, _, _ := setupUPSAPITestServer(t, ctx, true, true, true, true)

		req := httptest.NewRequest(http.MethodGet, "/api/v1/settings/ups", nil)
		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/settings/ups status = %d, want 200; body=%s", rr.Code, rr.Body.String())
		}

		var got dto.UPSConfig
		if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if !got.Enabled || !got.Running || got.UPSCable != "usb" || got.UPSType != "usb" {
			t.Errorf("unexpected config: %+v", got)
		}
		if got.OverrideUPSCapacity == nil || *got.OverrideUPSCapacity != 1000 {
			t.Errorf("OverrideUPSCapacity = %v, want 1000", got.OverrideUPSCapacity)
		}
		if got.NISIP != "127.0.0.1" || got.NetServer != "on" || got.UPSName != "LabUPS" || got.ModelName != "APC Back-UPS 1500" {
			t.Errorf("unexpected daemon metadata: %+v", got)
		}
	})

	t.Run("GET returns 503 when neither config file exists", func(t *testing.T) {
		ctx := &domain.Context{Hub: domain.NewEventBus(16)}
		server, _, _ := setupUPSAPITestServer(t, ctx, false, false, false, false)

		req := httptest.NewRequest(http.MethodGet, "/api/v1/settings/ups", nil)
		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, req)

		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("GET /api/v1/settings/ups status = %d, want 503; body=%s", rr.Code, rr.Body.String())
		}
	})
}

func TestUPSConfigHTTP_ADR0005AuthAndWriteLock(t *testing.T) {
	t.Run("network write lock blocks PUT with 403 while GET stays 200", func(t *testing.T) {
		ctx := &domain.Context{Hub: domain.NewEventBus(16)}
		server, _, _ := setupUPSAPITestServer(t, ctx, true, true, true, true)

		getRR := httptest.NewRecorder()
		server.router.ServeHTTP(getRR, httptest.NewRequest(http.MethodGet, "/api/v1/settings/ups", nil))
		if getRR.Code != http.StatusOK {
			t.Fatalf("GET status = %d, want 200", getRR.Code)
		}

		putReq := httptest.NewRequest(http.MethodPut, "/api/v1/settings/ups", strings.NewReader(`{"battery_level":15}`))
		putReq.Header.Set("Content-Type", "application/json")
		putRR := httptest.NewRecorder()
		server.router.ServeHTTP(putRR, putReq)
		if putRR.Code != http.StatusForbidden {
			t.Fatalf("PUT without token under write lock status = %d, want 403; body=%s", putRR.Code, putRR.Body.String())
		}
	})

	t.Run("API_TOKEN enforces 401 without Bearer token and allows valid Bearer token", func(t *testing.T) {
		ctx := &domain.Context{
			Config: domain.Config{APIToken: "test-secret-token-ups"},
			Hub:    domain.NewEventBus(16),
		}
		server, _, _ := setupUPSAPITestServer(t, ctx, true, true, true, true)

		unauthReq := httptest.NewRequest(http.MethodPut, "/api/v1/settings/ups", strings.NewReader(`{"battery_level":15}`))
		unauthReq.Header.Set("Content-Type", "application/json")
		unauthRR := httptest.NewRecorder()
		server.router.ServeHTTP(unauthRR, unauthReq)
		if unauthRR.Code != http.StatusUnauthorized {
			t.Fatalf("PUT without Bearer token status = %d, want 401", unauthRR.Code)
		}

		authReq := httptest.NewRequest(http.MethodPut, "/api/v1/settings/ups", strings.NewReader(`{"battery_level":15}`))
		authReq.Header.Set("Content-Type", "application/json")
		authReq.Header.Set("Authorization", "Bearer test-secret-token-ups")
		authRR := httptest.NewRecorder()
		server.router.ServeHTTP(authRR, authReq)
		if authRR.Code != http.StatusOK {
			t.Fatalf("PUT with valid Bearer token status = %d, want 200; body=%s", authRR.Code, authRR.Body.String())
		}
	})
}

func TestUPSConfigHTTP_PutTriStateValidationAndRefresh(t *testing.T) {
	ctx := &domain.Context{
		Config: domain.Config{AllowUnauthenticatedWrites: true},
		Hub:    domain.NewEventBus(16),
	}
	server, _, _ := setupUPSAPITestServer(t, ctx, true, true, true, true)

	refreshCh := make(chan struct{}, 4)
	var refreshCount atomic.Int32
	server.upsRefreshFn = func(_ context.Context) {
		refreshCount.Add(1)
		refreshCh <- struct{}{}
	}

	// 1. Set override_ups_capacity to 950 and enable kill_ups.
	req1 := httptest.NewRequest(http.MethodPut, "/api/v1/settings/ups", strings.NewReader(`{"override_ups_capacity":950,"kill_ups":true}`))
	req1.Header.Set("Content-Type", "application/json")
	rr1 := httptest.NewRecorder()
	server.router.ServeHTTP(rr1, req1)
	if rr1.Code != http.StatusOK {
		t.Fatalf("PUT #1 status = %d, want 200; body=%s", rr1.Code, rr1.Body.String())
	}
	var got1 dto.UPSConfig
	if err := json.Unmarshal(rr1.Body.Bytes(), &got1); err != nil {
		t.Fatalf("decode PUT #1: %v", err)
	}
	if got1.OverrideUPSCapacity == nil || *got1.OverrideUPSCapacity != 950 || !got1.KillUPS {
		t.Fatalf("PUT #1 unexpected result: %+v", got1)
	}
	select {
	case <-refreshCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected async UPS collector refresh after PUT #1")
	}

	// 2. Omit override_ups_capacity -> preserves 950.
	req2 := httptest.NewRequest(http.MethodPut, "/api/v1/settings/ups", strings.NewReader(`{"battery_level":22}`))
	req2.Header.Set("Content-Type", "application/json")
	rr2 := httptest.NewRecorder()
	server.router.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusOK {
		t.Fatalf("PUT #2 status = %d, want 200; body=%s", rr2.Code, rr2.Body.String())
	}
	var got2 dto.UPSConfig
	if err := json.Unmarshal(rr2.Body.Bytes(), &got2); err != nil {
		t.Fatalf("decode PUT #2: %v", err)
	}
	if got2.OverrideUPSCapacity == nil || *got2.OverrideUPSCapacity != 950 || got2.BatteryLevel != 22 {
		t.Fatalf("PUT #2 did not preserve override_ups_capacity: %+v", got2)
	}
	select {
	case <-refreshCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected async UPS collector refresh after PUT #2")
	}

	// 3. Explicit null clears override_ups_capacity.
	req3 := httptest.NewRequest(http.MethodPut, "/api/v1/settings/ups", strings.NewReader(`{"override_ups_capacity":null}`))
	req3.Header.Set("Content-Type", "application/json")
	rr3 := httptest.NewRecorder()
	server.router.ServeHTTP(rr3, req3)
	if rr3.Code != http.StatusOK {
		t.Fatalf("PUT #3 status = %d, want 200; body=%s", rr3.Code, rr3.Body.String())
	}
	var got3 dto.UPSConfig
	if err := json.Unmarshal(rr3.Body.Bytes(), &got3); err != nil {
		t.Fatalf("decode PUT #3: %v", err)
	}
	if got3.OverrideUPSCapacity != nil {
		t.Fatalf("PUT #3 expected nil OverrideUPSCapacity, got %v", *got3.OverrideUPSCapacity)
	}
	select {
	case <-refreshCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected async UPS collector refresh after PUT #3")
	}

	// 4. Invalid payloads all return 400 Bad Request and do not trigger refresh.
	beforeCount := refreshCount.Load()
	invalidBodies := []string{
		`{}`,
		`{"unknown_field":true}`,
		`{"override_ups_capacity":-1}`,
		`{"override_ups_capacity":12.5}`,
		`{"override_ups_capacity":"1000"}`,
		`{"override_ups_capacity":true}`,
		`{"ups_cable":"invalid"}`,
		`{"ups_type":"net"}`,
		`{"ups_type":"net","device":"10.0.0.1\nNISIP 0.0.0.0"}`,
		`{"ups_cable":"custom","custom_ups_cable":"#injected"}`,
	}
	for _, body := range invalidBodies {
		req := httptest.NewRequest(http.MethodPut, "/api/v1/settings/ups", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, req)
		if rr.Code != http.StatusBadRequest {
			t.Errorf("PUT %s status = %d, want 400; body=%s", body, rr.Code, rr.Body.String())
		}
	}
	if refreshCount.Load() != beforeCount {
		t.Errorf("invalid PUT requests must not trigger UPS refresh")
	}
}

func TestUPSConfigHTTP_PutUnavailableAndRollback500(t *testing.T) {
	t.Run("PUT returns 503 when rc.apcupsd is absent", func(t *testing.T) {
		ctx := &domain.Context{
			Config: domain.Config{AllowUnauthenticatedWrites: true},
			Hub:    domain.NewEventBus(16),
		}
		server, _, _ := setupUPSAPITestServer(t, ctx, true, true, false, true)

		req := httptest.NewRequest(http.MethodPut, "/api/v1/settings/ups", strings.NewReader(`{"battery_level":15}`))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, req)
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("PUT without rc.apcupsd status = %d, want 503; body=%s", rr.Code, rr.Body.String())
		}
	})

	t.Run("PUT returns 500 with rollback details on start failure and skips refresh", func(t *testing.T) {
		ctx := &domain.Context{
			Config: domain.Config{AllowUnauthenticatedWrites: true},
			Hub:    domain.NewEventBus(16),
		}
		server, runner, _ := setupUPSAPITestServer(t, ctx, true, true, true, true)
		runner.failStart = errors.New("boom")

		var refreshed atomic.Int32
		server.upsRefreshFn = func(_ context.Context) { refreshed.Add(1) }

		req := httptest.NewRequest(http.MethodPut, "/api/v1/settings/ups", strings.NewReader(`{"battery_level":25}`))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, req)
		if rr.Code != http.StatusInternalServerError {
			t.Fatalf("PUT on start failure status = %d, want 500; body=%s", rr.Code, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), "rollback") {
			t.Errorf("expected rollback status in 500 response body, got: %s", rr.Body.String())
		}
		if refreshed.Load() != 0 {
			t.Errorf("UPS refresh must not be triggered on rollback")
		}
	})
}

func TestUPSConfigHTTP_DynamicModeTriggersUPSCollectorRefresh(t *testing.T) {
	ctx := &domain.Context{
		Config: domain.Config{AllowUnauthenticatedWrites: true},
		Hub:    domain.NewEventBus(16),
	}
	fd := newFakeDynamic()
	server := NewServerWithCollectorManager(ctx, fd)
	fd.server = server
	t.Cleanup(func() { server.Stop() })

	dir := t.TempDir()
	confPath := filepath.Join(dir, "etc", "apcupsd", "apcupsd.conf")
	cfgPath := filepath.Join(dir, "boot", "config", "plugins", "dynamix.apcupsd", "dynamix.apcupsd.cfg")
	rcScriptPath := filepath.Join(dir, "etc", "rc.d", "rc.apcupsd")
	for p, content := range map[string]string{
		confPath:     apiSampleApcupsdConf,
		cfgPath:      apiSampleDynamixCfg,
		rcScriptPath: "#!/bin/sh\nexit 0\n",
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	runner := &apiFakeRcRunner{running: true}
	server.SetUPSConfigController(controllers.NewUPSConfigController(controllers.UPSConfigOptions{
		PluginCfgPath: cfgPath,
		ConfPath:      confPath,
		RcScriptPath:  rcScriptPath,
		Rc6Path:       filepath.Join(dir, "etc", "rc.d", "rc.6"),
		DaemonAlive:   func() bool { return false },
		KillDaemon:    func() {},
		ExecOutput:    runner.exec,
	}))

	req := httptest.NewRequest(http.MethodPut, "/api/v1/settings/ups", strings.NewReader(`{"minutes":12}`))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	server.router.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("PUT status = %d, want 200; body=%s", rr.Code, rr.Body.String())
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if fd.runs.Load() > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected dynamic collector manager to run ups refresh, runs=%d", fd.runs.Load())
}

func TestUPSRefresh_StopRaceAndPanicRecovery(t *testing.T) {
	t.Run("TriggerUPSRefresh concurrent with and after Stop never panics or leaks", func(t *testing.T) {
		for range 16 {
			ctx := &domain.Context{Hub: domain.NewEventBus(16)}
			server := NewServer(ctx)

			var runs atomic.Int32
			server.upsRefreshFn = func(refreshCtx context.Context) {
				runs.Add(1)
				select {
				case <-refreshCtx.Done():
				case <-time.After(2 * time.Millisecond):
				}
			}

			var wg sync.WaitGroup
			startCh := make(chan struct{})
			for range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-startCh
					for range 10 {
						server.TriggerUPSRefresh()
					}
				}()
			}

			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startCh
				time.Sleep(time.Millisecond)
				server.Stop()
			}()

			close(startCh)
			wg.Wait()

			// Calling TriggerUPSRefresh after Stop must be a safe no-op.
			before := runs.Load()
			server.TriggerUPSRefresh()
			time.Sleep(5 * time.Millisecond)
			if got := runs.Load(); got != before {
				t.Fatalf("TriggerUPSRefresh ran after Stop(): before=%d after=%d", before, got)
			}
		}
	})

	t.Run("panic during background refresh is recovered without leaving refresh stuck", func(t *testing.T) {
		ctx := &domain.Context{Hub: domain.NewEventBus(16)}
		server := NewServer(ctx)
		t.Cleanup(func() { server.Stop() })

		var calls atomic.Int32
		secondDone := make(chan struct{}, 1)
		firstDone := make(chan struct{}, 1)

		server.upsRefreshFn = func(_ context.Context) {
			n := calls.Add(1)
			if n == 1 {
				defer func() { firstDone <- struct{}{} }()
				panic("simulated UPS collector panic")
			}
			secondDone <- struct{}{}
		}

		server.TriggerUPSRefresh()
		select {
		case <-firstDone:
		case <-time.After(2 * time.Second):
			t.Fatalf("first refresh call never executed")
		}

		// Wait briefly for the goroutine to release upsRefreshRunning.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			server.upsRefreshMu.Lock()
			running := server.upsRefreshRunning
			server.upsRefreshMu.Unlock()
			if !running {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}

		// A subsequent refresh must execute cleanly (not stuck behind upsRefreshRunning=true).
		server.TriggerUPSRefresh()
		select {
		case <-secondDone:
		case <-time.After(2 * time.Second):
			t.Fatalf("subsequent TriggerUPSRefresh did not run after panic recovery")
		}
	})
}

func TestUPSConfigHTTP_CredentialMaskingAndRoundTrip(t *testing.T) {
	ctx := &domain.Context{
		Config: domain.Config{AllowUnauthenticatedWrites: true},
		Hub:    domain.NewEventBus(16),
	}
	server, _, dir := setupUPSAPITestServer(t, ctx, true, true, true, true)
	server.upsRefreshFn = func(context.Context) {}

	confPath := filepath.Join(dir, "etc", "apcupsd", "apcupsd.conf")

	// 1. Set pcnet credential -> response masks passphrase while disk stores raw secret.
	putReq := httptest.NewRequest(http.MethodPut, "/api/v1/settings/ups", strings.NewReader(`{"ups_type":"pcnet","device":"192.168.1.10:apc:supersecret:3052"}`))
	putReq.Header.Set("Content-Type", "application/json")
	putRR := httptest.NewRecorder()
	server.router.ServeHTTP(putRR, putReq)
	if putRR.Code != http.StatusOK {
		t.Fatalf("PUT pcnet status = %d, want 200; body=%s", putRR.Code, putRR.Body.String())
	}
	if strings.Contains(putRR.Body.String(), "supersecret") {
		t.Fatalf("PUT response leaked pcnet passphrase: %s", putRR.Body.String())
	}
	var got dto.UPSConfig
	if err := json.Unmarshal(putRR.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode PUT: %v", err)
	}
	if got.Device != "192.168.1.10:apc:[REDACTED]:3052" {
		t.Fatalf("PUT masked device = %q, want 192.168.1.10:apc:[REDACTED]:3052", got.Device)
	}

	// 2. GET also returns masked device.
	getRR := httptest.NewRecorder()
	server.router.ServeHTTP(getRR, httptest.NewRequest(http.MethodGet, "/api/v1/settings/ups", nil))
	if getRR.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", getRR.Code)
	}
	if strings.Contains(getRR.Body.String(), "supersecret") {
		t.Fatalf("GET response leaked pcnet passphrase: %s", getRR.Body.String())
	}

	// 3. GET-modify-PUT round-trip echoing masked value preserves real secret on disk.
	roundTripReq := httptest.NewRequest(http.MethodPut, "/api/v1/settings/ups", strings.NewReader(`{"ups_type":"pcnet","device":"192.168.1.10:apc:[REDACTED]:3052","battery_level":18}`))
	roundTripReq.Header.Set("Content-Type", "application/json")
	roundTripRR := httptest.NewRecorder()
	server.router.ServeHTTP(roundTripRR, roundTripReq)
	if roundTripRR.Code != http.StatusOK {
		t.Fatalf("round-trip PUT status = %d, want 200; body=%s", roundTripRR.Code, roundTripRR.Body.String())
	}
	confBytes, err := os.ReadFile(confPath)
	if err != nil {
		t.Fatalf("read conf: %v", err)
	}
	if !strings.Contains(string(confBytes), "DEVICE 192.168.1.10:apc:supersecret:3052") {
		t.Fatalf("apcupsd.conf lost unmasked pcnet secret:\n%s", string(confBytes))
	}

	// 4. Bogus [REDACTED] value that does not match current masked device returns 400.
	bogusReq := httptest.NewRequest(http.MethodPut, "/api/v1/settings/ups", strings.NewReader(`{"device":"192.168.1.99:apc:[REDACTED]:3052"}`))
	bogusReq.Header.Set("Content-Type", "application/json")
	bogusRR := httptest.NewRecorder()
	server.router.ServeHTTP(bogusRR, bogusReq)
	if bogusRR.Code != http.StatusBadRequest {
		t.Fatalf("bogus [REDACTED] PUT status = %d, want 400; body=%s", bogusRR.Code, bogusRR.Body.String())
	}

	// 5. SNMP community masking.
	snmpReq := httptest.NewRequest(http.MethodPut, "/api/v1/settings/ups", strings.NewReader(`{"ups_type":"snmp","device":"192.168.1.20:161:APC:mycommunity"}`))
	snmpReq.Header.Set("Content-Type", "application/json")
	snmpRR := httptest.NewRecorder()
	server.router.ServeHTTP(snmpRR, snmpReq)
	if snmpRR.Code != http.StatusOK {
		t.Fatalf("PUT snmp status = %d, want 200; body=%s", snmpRR.Code, snmpRR.Body.String())
	}
	if strings.Contains(snmpRR.Body.String(), "mycommunity") {
		t.Fatalf("PUT response leaked snmp community: %s", snmpRR.Body.String())
	}
	var snmpGot dto.UPSConfig
	if err := json.Unmarshal(snmpRR.Body.Bytes(), &snmpGot); err != nil {
		t.Fatalf("decode snmp PUT: %v", err)
	}
	if snmpGot.Device != "192.168.1.20:161:APC:[REDACTED]" {
		t.Fatalf("snmp masked device = %q, want 192.168.1.20:161:APC:[REDACTED]", snmpGot.Device)
	}
}

func TestUPSRefresh_NilGuardsLazyControllerCoalescingAndRealCollectorStop(t *testing.T) {
	t.Run("nil server and zero server TriggerUPSRefresh are safe no-ops", func(t *testing.T) {
		var nilServer *Server
		nilServer.TriggerUPSRefresh()

		zeroServer := &Server{}
		zeroServer.TriggerUPSRefresh()
	})

	t.Run("SetUPSConfigController(nil) triggers lazy single-instance initialization", func(t *testing.T) {
		ctx := &domain.Context{Hub: domain.NewEventBus(8)}
		server := NewServer(ctx)
		t.Cleanup(server.Stop)

		server.SetUPSConfigController(nil)

		const workers = 8
		got := make([]*controllers.UPSConfigController, workers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				got[idx] = server.GetUPSConfigController()
			}(i)
		}
		close(start)
		wg.Wait()

		if got[0] == nil {
			t.Fatal("expected lazily initialized UPSConfigController")
		}
		for i := 1; i < workers; i++ {
			if got[i] != got[0] {
				t.Fatalf("worker %d got %p, want %p", i, got[i], got[0])
			}
		}
	})

	t.Run("concurrent triggers while running coalesce into one trailing pass", func(t *testing.T) {
		ctx := &domain.Context{Hub: domain.NewEventBus(8)}
		server := NewServer(ctx)
		t.Cleanup(server.Stop)

		firstStarted := make(chan struct{}, 1)
		releaseFirst := make(chan struct{})
		secondDone := make(chan struct{}, 1)
		var runs atomic.Int32

		server.upsRefreshFn = func(_ context.Context) {
			n := runs.Add(1)
			if n == 1 {
				firstStarted <- struct{}{}
				<-releaseFirst
				return
			}
			if n == 2 {
				secondDone <- struct{}{}
			}
		}

		server.TriggerUPSRefresh()
		select {
		case <-firstStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("first refresh did not start")
		}

		// Queue multiple triggers while the first run is blocked; they must coalesce into 1 trailing run.
		server.TriggerUPSRefresh()
		server.TriggerUPSRefresh()
		server.TriggerUPSRefresh()
		close(releaseFirst)

		select {
		case <-secondDone:
		case <-time.After(2 * time.Second):
			t.Fatal("coalesced trailing refresh did not run")
		}
		// Wait for goroutine to exit cleanly.
		server.upsRefreshWG.Wait()
		if got := runs.Load(); got != 2 {
			t.Errorf("runs = %d, want 2 (1 initial + 1 coalesced trailing)", got)
		}
	})

	t.Run("Server.Stop cancels real in-flight UPSCollector subprocess promptly", func(t *testing.T) {
		binDir := t.TempDir()
		markerPath := filepath.Join(binDir, "started")
		scriptPath := filepath.Join(binDir, "apcaccess")
		script := "#!/bin/sh\necho started > \"" + markerPath + "\"\nexec sleep 30\n"
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatalf("write fake apcaccess: %v", err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		ctx := &domain.Context{Hub: domain.NewEventBus(8)}
		server := NewServer(ctx)
		// Leave server.upsRefreshFn nil to exercise the real UPSCollector.CollectWithContext(s.cancelCtx) path.
		server.TriggerUPSRefresh()

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(markerPath); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := os.Stat(markerPath); err != nil {
			server.Stop()
			t.Fatalf("real UPSCollector did not launch fake apcaccess: %v", err)
		}

		stopDone := make(chan struct{})
		go func() {
			defer close(stopDone)
			server.Stop()
		}()

		select {
		case <-stopDone:
		case <-time.After(3 * time.Second):
			t.Fatal("Server.Stop() blocked on real UPSCollector subprocess instead of canceling it")
		}
	})
}
