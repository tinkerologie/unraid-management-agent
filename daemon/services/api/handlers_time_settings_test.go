package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

type apiFakeEmhttpd struct {
	sockPath         string
	varIniPath       string
	identCfgPath     string
	timezonesKeyPath string

	mu           sync.Mutex
	forms        []url.Values
	applyDelay   time.Duration
	responseCode int
	responseBody string
	skipVarWrite bool
}

func newAPIFakeEmhttpd(t *testing.T, varIni, identCfg, tzTable string) *apiFakeEmhttpd {
	t.Helper()
	dir := t.TempDir()
	h := &apiFakeEmhttpd{
		varIniPath:       filepath.Join(dir, "var.ini"),
		identCfgPath:     filepath.Join(dir, "ident.cfg"),
		timezonesKeyPath: filepath.Join(dir, "timezones.key"),
		responseCode:     http.StatusOK,
	}
	if varIni != "" {
		if err := os.WriteFile(h.varIniPath, []byte(varIni), 0o600); err != nil {
			t.Fatalf("write var.ini: %v", err)
		}
	}
	if identCfg != "" {
		if err := os.WriteFile(h.identCfgPath, []byte(identCfg), 0o600); err != nil {
			t.Fatalf("write ident.cfg: %v", err)
		}
	}
	if tzTable != "" {
		if err := os.WriteFile(h.timezonesKeyPath, []byte(tzTable), 0o600); err != nil {
			t.Fatalf("write timezones.key: %v", err)
		}
	}

	sockDir, err := os.MkdirTemp("/tmp", "uma-api-emhttpd-*")
	if err != nil {
		t.Fatalf("create socket temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	h.sockPath = filepath.Join(sockDir, "emhttpd.socket")

	ln, err := net.Listen("unix", h.sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	srv := &http.Server{
		Handler:           http.HandlerFunc(h.serveHTTP),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = ln.Close()
	})
	return h
}

func (h *apiFakeEmhttpd) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("invalid form"))
		return
	}
	cloned := make(url.Values, len(r.PostForm))
	for k, v := range r.PostForm {
		cloned[k] = append([]string(nil), v...)
	}

	h.mu.Lock()
	h.forms = append(h.forms, cloned)
	delay := h.applyDelay
	code := h.responseCode
	body := h.responseBody
	skipWrite := h.skipVarWrite
	h.mu.Unlock()

	if code == http.StatusOK && body == "" && !skipWrite && cloned.Get("setDateTime") == "apply" {
		apply := func() {
			content := fmt.Sprintf(
				"csrf_token=\"%s\"\ntimeZone=\"%s\"\nUSE_NTP=\"%s\"\nNTP_SERVER1=\"%s\"\nNTP_SERVER2=\"%s\"\nNTP_SERVER3=\"%s\"\nNTP_SERVER4=\"%s\"\n",
				cloned.Get("csrf_token"),
				cloned.Get("timeZone"),
				cloned.Get("USE_NTP"),
				cloned.Get("NTP_SERVER1"),
				cloned.Get("NTP_SERVER2"),
				cloned.Get("NTP_SERVER3"),
				cloned.Get("NTP_SERVER4"),
			)
			_ = os.WriteFile(h.varIniPath, []byte(content), 0o600)
		}
		if delay > 0 {
			go func() {
				time.Sleep(delay)
				apply()
			}()
		} else {
			apply()
		}
	}

	w.WriteHeader(code)
	if body != "" {
		_, _ = w.Write([]byte(body))
	}
}

func TestTimeSettingsHTTP_GetTimeAndListTimezones(t *testing.T) {
	tzTable := "UTC|(UTC+00:00) UTC\nAmerica/New_York|(UTC-05:00) Eastern Time\n"
	varIni := "csrf_token=\"API_TOKEN_1\"\ntimeZone=\"America/New_York\"\nUSE_NTP=\"yes\"\nNTP_SERVER1=\"time.cloudflare.com\"\n"
	h := newAPIFakeEmhttpd(t, varIni, "", tzTable)

	fixedNow := time.Date(2026, 4, 12, 10, 30, 0, 0, time.UTC)
	server, _ := setupTestServer()
	server.SetSystemSettingsController(controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
		VarIniPath:        h.varIniPath,
		IdentCfgPath:      h.identCfgPath,
		TimezonesKeyPath:  h.timezonesKeyPath,
		EmhttpdSocketPath: h.sockPath,
		Now:               func() time.Time { return fixedNow },
		ListProcessNames:  func() map[string]struct{} { return map[string]struct{}{"ntpd": {}} },
	}))

	// GET /api/v1/settings/time
	req := httptest.NewRequest(http.MethodGet, "/api/v1/settings/time", nil)
	rr := httptest.NewRecorder()
	server.router.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/settings/time status = %d, want 200; body: %s", rr.Code, rr.Body.String())
	}
	var gotTime dto.SystemTime
	if err := json.Unmarshal(rr.Body.Bytes(), &gotTime); err != nil {
		t.Fatalf("decode SystemTime: %v", err)
	}
	if gotTime.CurrentTime != "2026-04-12T10:30:00Z" || gotTime.TimeZone != "America/New_York" || !gotTime.UseNTP || !gotTime.NTPRunning {
		t.Errorf("unexpected SystemTime: %+v", gotTime)
	}
	wantServers := []string{"time.cloudflare.com", "", "", ""}
	if !reflect.DeepEqual(gotTime.NTPServers, wantServers) {
		t.Errorf("NTPServers = %#v, want %#v", gotTime.NTPServers, wantServers)
	}

	// GET /api/v1/settings/timezones
	tzReq := httptest.NewRequest(http.MethodGet, "/api/v1/settings/timezones", nil)
	tzRR := httptest.NewRecorder()
	server.router.ServeHTTP(tzRR, tzReq)

	if tzRR.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/settings/timezones status = %d, want 200; body: %s", tzRR.Code, tzRR.Body.String())
	}
	var gotTZ dto.TimezoneList
	if err := json.Unmarshal(tzRR.Body.Bytes(), &gotTZ); err != nil {
		t.Fatalf("decode TimezoneList: %v", err)
	}
	if gotTZ.Count != 2 || len(gotTZ.Timezones) != 2 || gotTZ.Timezones[1].Value != "America/New_York" {
		t.Errorf("unexpected TimezoneList: %+v", gotTZ)
	}

	// GET /api/v1/settings/timezones returns 503 when unreadable
	server.SetSystemSettingsController(controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
		VarIniPath:       filepath.Join(t.TempDir(), "missing-var.ini"),
		IdentCfgPath:     filepath.Join(t.TempDir(), "missing-ident.cfg"),
		TimezonesKeyPath: filepath.Join(t.TempDir(), "missing-timezones.key"),
	}))

	unavailTZ := httptest.NewRecorder()
	server.router.ServeHTTP(unavailTZ, httptest.NewRequest(http.MethodGet, "/api/v1/settings/timezones", nil))
	if unavailTZ.Code != http.StatusServiceUnavailable {
		t.Errorf("unreadable timezones status = %d, want 503", unavailTZ.Code)
	}

	unavailTime := httptest.NewRecorder()
	server.router.ServeHTTP(unavailTime, httptest.NewRequest(http.MethodGet, "/api/v1/settings/time", nil))
	if unavailTime.Code != http.StatusServiceUnavailable {
		t.Errorf("unreadable time status = %d, want 503", unavailTime.Code)
	}
}

func TestTimeSettingsHTTP_UpdateAndCacheRefreshAndMiddleware(t *testing.T) {
	tzTable := "UTC|(UTC+00:00) UTC\nAmerica/New_York|(UTC-05:00) Eastern Time\nEurope/London|(UTC+00:00) London\n"
	varIni := "csrf_token=\"SECRET_CSRF_XYZ\"\ntimeZone=\"UTC\"\nUSE_NTP=\"yes\"\nNTP_SERVER1=\"time.cloudflare.com\"\n"

	t.Run("ADR 0005 write lock blocks unauthenticated PUT with 403 while GET remains 200", func(t *testing.T) {
		h := newAPIFakeEmhttpd(t, varIni, "", tzTable)
		lockedServer := NewServer(&domain.Context{Config: domain.Config{Port: 8043}})
		lockedServer.SetSystemSettingsController(controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
			VarIniPath:        h.varIniPath,
			TimezonesKeyPath:  h.timezonesKeyPath,
			EmhttpdSocketPath: h.sockPath,
		}))

		getRR := httptest.NewRecorder()
		lockedServer.router.ServeHTTP(getRR, httptest.NewRequest(http.MethodGet, "/api/v1/settings/time", nil))
		if getRR.Code != http.StatusOK {
			t.Fatalf("GET under write lock status = %d, want 200", getRR.Code)
		}

		putReq := httptest.NewRequest(http.MethodPut, "/api/v1/settings/time", strings.NewReader(`{"time_zone":"America/New_York"}`))
		putReq.Header.Set("Content-Type", "application/json")
		putRR := httptest.NewRecorder()
		lockedServer.router.ServeHTTP(putRR, putReq)
		if putRR.Code != http.StatusForbidden {
			t.Fatalf("PUT under write lock status = %d, want 403; body: %s", putRR.Code, putRR.Body.String())
		}
	})

	t.Run("API token enforces 401 without bearer and allows PUT with bearer", func(t *testing.T) {
		h := newAPIFakeEmhttpd(t, varIni, "", tzTable)
		authServer := NewServer(&domain.Context{Config: domain.Config{Port: 8043, APIToken: "supersecret"}})
		authServer.SetSystemSettingsController(controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
			VarIniPath:        h.varIniPath,
			TimezonesKeyPath:  h.timezonesKeyPath,
			EmhttpdSocketPath: h.sockPath,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       200 * time.Millisecond,
			ListProcessNames:  func() map[string]struct{} { return nil },
			ResetTZ:           func(_ context.Context) error { return nil },
		}))

		// No auth -> 401
		noAuthReq := httptest.NewRequest(http.MethodPut, "/api/v1/settings/time", strings.NewReader(`{"time_zone":"America/New_York"}`))
		noAuthRR := httptest.NewRecorder()
		authServer.router.ServeHTTP(noAuthRR, noAuthReq)
		if noAuthRR.Code != http.StatusUnauthorized {
			t.Fatalf("PUT without bearer status = %d, want 401", noAuthRR.Code)
		}

		// With bearer -> 200
		okReq := httptest.NewRequest(http.MethodPut, "/api/v1/settings/time", strings.NewReader(`{"time_zone":"America/New_York"}`))
		okReq.Header.Set("Authorization", "Bearer supersecret")
		okRR := httptest.NewRecorder()
		authServer.router.ServeHTTP(okRR, okReq)
		if okRR.Code != http.StatusOK {
			t.Fatalf("PUT with bearer status = %d, want 200; body: %s", okRR.Code, okRR.Body.String())
		}
	})

	t.Run("end-to-end PUT refreshes networkServicesCache immediately and preserves GET network-services", func(t *testing.T) {
		h := newAPIFakeEmhttpd(t, varIni, "", tzTable)
		h.applyDelay = 25 * time.Millisecond

		server, _ := setupTestServer()
		var resetCalls atomic.Int32
		server.SetSystemSettingsController(controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
			VarIniPath:        h.varIniPath,
			TimezonesKeyPath:  h.timezonesKeyPath,
			EmhttpdSocketPath: h.sockPath,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       300 * time.Millisecond,
			Now:               func() time.Time { return time.Date(2026, 4, 12, 9, 30, 0, 0, time.UTC) }, // 10:30 in London
			ListProcessNames:  func() map[string]struct{} { return map[string]struct{}{"ntpd": {}} },
			ResetTZ: func(_ context.Context) error {
				resetCalls.Add(1)
				return errors.New("best-effort warning")
			},
		}))

		// Seed a fresh-timestamp stale snapshot in CacheStore so TTL alone would NOT expire it.
		staleStatus := &dto.NetworkServicesStatus{
			NTP:       dto.NetworkServiceInfo{Name: "NTP", Enabled: true, Running: true, Port: 123},
			Timestamp: time.Now(),
		}
		server.SetNetworkServicesCache(staleStatus)

		refreshedStatus := &dto.NetworkServicesStatus{
			NTP:       dto.NetworkServiceInfo{Name: "NTP", Enabled: false, Running: false, Port: 123},
			Timestamp: time.Now(),
		}
		server.networkServicesStatus = func() (*dto.NetworkServicesStatus, error) {
			return refreshedStatus, nil
		}

		body := `{"time_zone":"Europe/London","use_ntp":false,"manual_date_time":"2026-04-12 10:30:00"}`
		req := httptest.NewRequest(http.MethodPut, "/api/v1/settings/time", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("PUT /api/v1/settings/time status = %d, want 200; body: %s", rr.Code, rr.Body.String())
		}

		var got dto.SystemTime
		if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if got.TimeZone != "Europe/London" || got.UseNTP {
			t.Errorf("unexpected updated SystemTime: %+v", got)
		}
		if resetCalls.Load() != 1 {
			t.Errorf("ResetTZ calls = %d, want 1", resetCalls.Load())
		}

		// CacheStore must immediately reflect refreshedStatus rather than staleStatus.
		cached := server.GetNetworkServicesCache()
		if cached == nil || cached.NTP.Enabled != false {
			t.Errorf("networkServicesCache not refreshed immediately: %+v", cached)
		}

		// GET /api/v1/settings/network-services stays backwards-compatible.
		nsRR := httptest.NewRecorder()
		server.router.ServeHTTP(nsRR, httptest.NewRequest(http.MethodGet, "/api/v1/settings/network-services", nil))
		if nsRR.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/settings/network-services status = %d, want 200", nsRR.Code)
		}
		var ns dto.NetworkServicesStatus
		if err := json.Unmarshal(nsRR.Body.Bytes(), &ns); err != nil {
			t.Fatalf("decode network-services: %v", err)
		}
		if ns.NTP.Enabled != false {
			t.Errorf("GET network-services NTP.Enabled = %v, want false", ns.NTP.Enabled)
		}
	})

	t.Run("strict JSON and error status mapping (400, 502, 503)", func(t *testing.T) {
		h := newAPIFakeEmhttpd(t, varIni, "", tzTable)
		server, _ := setupTestServer()
		server.SetSystemSettingsController(controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
			VarIniPath:        h.varIniPath,
			TimezonesKeyPath:  h.timezonesKeyPath,
			EmhttpdSocketPath: h.sockPath,
		}))

		badBodies := []string{
			`{}`,
			`{"unknown_field":"x"}`,
			`{"time_zone":"UTC"}{"extra":1}`,
			`{"time_zone":"Local"}`,
			`{"manual_date_time":"2026-04-12 10:00:00"}`,
		}
		for _, body := range badBodies {
			rr := httptest.NewRecorder()
			server.router.ServeHTTP(rr, httptest.NewRequest(http.MethodPut, "/api/v1/settings/time", strings.NewReader(body)))
			if rr.Code != http.StatusBadRequest {
				t.Errorf("body %s: status = %d, want 400; resp: %s", body, rr.Code, rr.Body.String())
			}
		}

		// emhttpd non-empty error body -> 502 without leaking csrf_token
		h.mu.Lock()
		h.responseBody = "emhttpd failure SECRET_CSRF_XYZ"
		h.mu.Unlock()
		rr502 := httptest.NewRecorder()
		server.router.ServeHTTP(rr502, httptest.NewRequest(http.MethodPut, "/api/v1/settings/time", strings.NewReader(`{"time_zone":"America/New_York"}`)))
		if rr502.Code != http.StatusBadGateway {
			t.Errorf("emhttpd error body status = %d, want 502; resp: %s", rr502.Code, rr502.Body.String())
		}
		if strings.Contains(rr502.Body.String(), "SECRET_CSRF_XYZ") {
			t.Errorf("502 response leaked csrf_token: %s", rr502.Body.String())
		}

		// empty 200 OK from emhttpd when var.ini never confirms -> 502 without ResetTZ or cache refresh
		hUnconfirmed := newAPIFakeEmhttpd(t, varIni, "", tzTable)
		hUnconfirmed.skipVarWrite = true
		var unconfirmedResetCalls, unconfirmedRefreshCalls atomic.Int32
		server.SetSystemSettingsController(controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
			VarIniPath:        hUnconfirmed.varIniPath,
			TimezonesKeyPath:  hUnconfirmed.timezonesKeyPath,
			EmhttpdSocketPath: hUnconfirmed.sockPath,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       50 * time.Millisecond,
			ResetTZ:           func(_ context.Context) error { unconfirmedResetCalls.Add(1); return nil },
		}))
		server.networkServicesStatus = func() (*dto.NetworkServicesStatus, error) {
			unconfirmedRefreshCalls.Add(1)
			return &dto.NetworkServicesStatus{Timestamp: time.Now()}, nil
		}
		rrUnconfirmed := httptest.NewRecorder()
		server.router.ServeHTTP(rrUnconfirmed, httptest.NewRequest(http.MethodPut, "/api/v1/settings/time", strings.NewReader(`{"time_zone":"America/New_York"}`)))
		if rrUnconfirmed.Code != http.StatusBadGateway {
			t.Errorf("unconfirmed var.ini status = %d, want 502; resp: %s", rrUnconfirmed.Code, rrUnconfirmed.Body.String())
		}
		if unconfirmedResetCalls.Load() != 0 {
			t.Errorf("ResetTZ calls on unconfirmed update = %d, want 0", unconfirmedResetCalls.Load())
		}
		if unconfirmedRefreshCalls.Load() != 0 {
			t.Errorf("cache refresh calls on unconfirmed update = %d, want 0", unconfirmedRefreshCalls.Load())
		}

		// missing emhttpd socket -> 503
		server.SetSystemSettingsController(controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
			VarIniPath:        h.varIniPath,
			TimezonesKeyPath:  h.timezonesKeyPath,
			EmhttpdSocketPath: filepath.Join(t.TempDir(), "missing.socket"),
		}))
		rr503 := httptest.NewRecorder()
		server.router.ServeHTTP(rr503, httptest.NewRequest(http.MethodPut, "/api/v1/settings/time", strings.NewReader(`{"time_zone":"America/New_York"}`)))
		if rr503.Code != http.StatusServiceUnavailable {
			t.Errorf("missing socket status = %d, want 503; resp: %s", rr503.Code, rr503.Body.String())
		}
	})
}

func TestAPI_SystemSettingsController_SingletonAndRaceSafe(t *testing.T) {
	server, _ := setupTestServer()
	t.Cleanup(server.Stop)

	first := server.GetSystemSettingsController()
	second := server.GetSystemSettingsController()
	if first == nil || first != second {
		t.Fatalf("expected identical non-nil controller across calls: first=%p second=%p", first, second)
	}

	// Clearing the controller and racing concurrent getters must lazily initialize
	// a single shared controller without races or duplicate allocations.
	server.SetSystemSettingsController(nil)

	const goroutines = 16
	results := make([]*controllers.SystemSettingsController, goroutines)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range goroutines {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx] = server.GetSystemSettingsController()
		}(i)
	}
	close(start)
	wg.Wait()

	if results[0] == nil {
		t.Fatal("expected non-nil lazily initialized controller")
	}
	for i := 1; i < goroutines; i++ {
		if results[i] != results[0] {
			t.Fatalf("goroutine %d got different controller pointer %p, want %p", i, results[i], results[0])
		}
	}
	if got := server.getOrDefaultSystemSettingsController(); got != results[0] {
		t.Fatalf("getOrDefaultSystemSettingsController returned %p, want %p", got, results[0])
	}
}
