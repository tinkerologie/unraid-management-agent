package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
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

const apiFullSSHVarIni = `csrf_token="API_SSH_CSRF_SECRET_999"
START_PAGE="Main"
USE_SSL="no"
PORT="80"
PORTSSL="443"
USE_TELNET="yes"
PORTTELNET="23"
USE_UPNP="no"
LOCAL_TLD="local"
USE_SSH="yes"
PORTSSH="22"
`

type apiFakeSSHEmhttpd struct {
	sockPath     string
	varIniPath   string
	identCfgPath string

	mu           sync.Mutex
	forms        []url.Values
	applyDelay   time.Duration
	responseCode int
	responseBody string
	dropConn     bool
	writeOnDrop  bool
	skipVarWrite bool
}

func newAPIFakeSSHEmhttpd(t *testing.T, varIni, identCfg string) *apiFakeSSHEmhttpd {
	t.Helper()
	dir := t.TempDir()
	h := &apiFakeSSHEmhttpd{
		varIniPath:   filepath.Join(dir, "var.ini"),
		identCfgPath: filepath.Join(dir, "ident.cfg"),
		responseCode: http.StatusOK,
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

	sockDir, err := os.MkdirTemp("/tmp", "uma-api-ssh-*")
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

func (h *apiFakeSSHEmhttpd) serveHTTP(w http.ResponseWriter, r *http.Request) {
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
	drop := h.dropConn
	writeOnDrop := h.writeOnDrop
	delay := h.applyDelay
	code := h.responseCode
	body := h.responseBody
	skipWrite := h.skipVarWrite
	h.mu.Unlock()

	apply := func() {
		if cloned.Get("changePorts") != "Apply" {
			return
		}
		content := fmt.Sprintf(
			"csrf_token=\"%s\"\nSTART_PAGE=\"%s\"\nUSE_SSL=\"%s\"\nPORT=\"%s\"\nPORTSSL=\"%s\"\nUSE_TELNET=\"%s\"\nPORTTELNET=\"%s\"\nUSE_UPNP=\"%s\"\nLOCAL_TLD=\"%s\"\nUSE_SSH=\"%s\"\nPORTSSH=\"%s\"\n",
			cloned.Get("csrf_token"),
			cloned.Get("START_PAGE"),
			cloned.Get("USE_SSL"),
			cloned.Get("PORT"),
			cloned.Get("PORTSSL"),
			cloned.Get("USE_TELNET"),
			cloned.Get("PORTTELNET"),
			cloned.Get("USE_UPNP"),
			cloned.Get("LOCAL_TLD"),
			cloned.Get("USE_SSH"),
			cloned.Get("PORTSSH"),
		)
		_ = os.WriteFile(h.varIniPath, []byte(content), 0o600)
	}

	if drop {
		if writeOnDrop {
			if delay > 0 {
				go func() {
					time.Sleep(delay)
					apply()
				}()
			} else {
				apply()
			}
		}
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
				return
			}
		}
	}

	if code == http.StatusOK && body == "" && !skipWrite {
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

func TestSSHSettingsHTTP_GetSSHSettings(t *testing.T) {
	fixedNow := time.Date(2026, 4, 12, 15, 0, 0, 0, time.UTC)

	t.Run("GET returns enabled, running, port, timestamp", func(t *testing.T) {
		h := newAPIFakeSSHEmhttpd(t, apiFullSSHVarIni, "")
		server, _ := setupTestServer()
		server.SetSystemSettingsController(controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
			SSHPortTaken:      func(int) bool { return false },
			VarIniPath:        h.varIniPath,
			IdentCfgPath:      h.identCfgPath,
			EmhttpdSocketPath: h.sockPath,
			AgentPort:         8043,
			Now:               func() time.Time { return fixedNow },
			ListProcessNames:  func() map[string]struct{} { return map[string]struct{}{"sshd": {}} },
		}))

		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/settings/ssh", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/settings/ssh status = %d, want 200; body: %s", rr.Code, rr.Body.String())
		}

		var got dto.SSHSettings
		if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode SSHSettings: %v", err)
		}
		if !got.Enabled || !got.Running || got.Port != 22 || !got.Timestamp.Equal(fixedNow) {
			t.Errorf("unexpected SSHSettings: %+v", got)
		}
	})

	t.Run("GET returns 503 when both var.ini and ident.cfg are unreadable", func(t *testing.T) {
		server, _ := setupTestServer()
		server.SetSystemSettingsController(controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
			SSHPortTaken: func(int) bool { return false },
			VarIniPath:   filepath.Join(t.TempDir(), "missing-var.ini"),
			IdentCfgPath: filepath.Join(t.TempDir(), "missing-ident.cfg"),
		}))

		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/settings/ssh", nil))
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("GET unreadable status = %d, want 503; body: %s", rr.Code, rr.Body.String())
		}
	})
}

func TestSSHSettingsHTTP_MiddlewareAuthAndWriteLock(t *testing.T) {
	t.Run("ADR 0005 write lock blocks unauthenticated PUT with 403 while GET stays 200", func(t *testing.T) {
		h := newAPIFakeSSHEmhttpd(t, apiFullSSHVarIni, "")
		lockedServer := NewServer(&domain.Context{Config: domain.Config{Port: 8043}})
		lockedServer.SetSystemSettingsController(controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
			SSHPortTaken:      func(int) bool { return false },
			VarIniPath:        h.varIniPath,
			EmhttpdSocketPath: h.sockPath,
			AgentPort:         8043,
		}))

		getRR := httptest.NewRecorder()
		lockedServer.router.ServeHTTP(getRR, httptest.NewRequest(http.MethodGet, "/api/v1/settings/ssh", nil))
		if getRR.Code != http.StatusOK {
			t.Fatalf("GET under write lock status = %d, want 200", getRR.Code)
		}

		putRR := httptest.NewRecorder()
		lockedServer.router.ServeHTTP(putRR, httptest.NewRequest(http.MethodPut, "/api/v1/settings/ssh", strings.NewReader(`{"port":2222}`)))
		if putRR.Code != http.StatusForbidden {
			t.Fatalf("PUT under write lock status = %d, want 403; body: %s", putRR.Code, putRR.Body.String())
		}
	})

	t.Run("API token enforces 401 without bearer and allows PUT with bearer", func(t *testing.T) {
		h := newAPIFakeSSHEmhttpd(t, apiFullSSHVarIni, "")
		authServer := NewServer(&domain.Context{Config: domain.Config{Port: 8043, APIToken: "ssh-secret"}})
		authServer.SetSystemSettingsController(controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
			SSHPortTaken:      func(int) bool { return false },
			VarIniPath:        h.varIniPath,
			EmhttpdSocketPath: h.sockPath,
			AgentPort:         8043,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       200 * time.Millisecond,
			ListProcessNames:  func() map[string]struct{} { return map[string]struct{}{"sshd": {}} },
		}))

		noAuthRR := httptest.NewRecorder()
		authServer.router.ServeHTTP(noAuthRR, httptest.NewRequest(http.MethodPut, "/api/v1/settings/ssh", strings.NewReader(`{"port":2222}`)))
		if noAuthRR.Code != http.StatusUnauthorized {
			t.Fatalf("PUT without bearer status = %d, want 401", noAuthRR.Code)
		}

		okReq := httptest.NewRequest(http.MethodPut, "/api/v1/settings/ssh", strings.NewReader(`{"port":2222}`))
		okReq.Header.Set("Authorization", "Bearer ssh-secret")
		okRR := httptest.NewRecorder()
		authServer.router.ServeHTTP(okRR, okReq)
		if okRR.Code != http.StatusOK {
			t.Fatalf("PUT with bearer status = %d, want 200; body: %s", okRR.Code, okRR.Body.String())
		}
	})
}

func TestSSHSettingsHTTP_UpdateErrorsRecoveryAndCacheRefresh(t *testing.T) {
	t.Run("end-to-end PUT preserves Management Access fields, refreshes networkServicesCache, keeps network-services compatible", func(t *testing.T) {
		h := newAPIFakeSSHEmhttpd(t, apiFullSSHVarIni, "")
		h.applyDelay = 20 * time.Millisecond

		server, _ := setupTestServer()
		server.SetSystemSettingsController(controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
			SSHPortTaken:      func(int) bool { return false },
			VarIniPath:        h.varIniPath,
			EmhttpdSocketPath: h.sockPath,
			AgentPort:         8080,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       300 * time.Millisecond,
			ListProcessNames:  func() map[string]struct{} { return map[string]struct{}{"sshd": {}} },
		}))

		server.SetNetworkServicesCache(&dto.NetworkServicesStatus{
			SSH:       dto.NetworkServiceInfo{Name: "SSH", Enabled: true, Running: true, Port: 22},
			Timestamp: time.Now(),
		})
		server.networkServicesStatus = func() (*dto.NetworkServicesStatus, error) {
			return &dto.NetworkServicesStatus{
				SSH:       dto.NetworkServiceInfo{Name: "SSH", Enabled: true, Running: true, Port: 2222},
				Timestamp: time.Now(),
			}, nil
		}

		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, httptest.NewRequest(http.MethodPut, "/api/v1/settings/ssh", strings.NewReader(`{"port":2222}`)))
		if rr.Code != http.StatusOK {
			t.Fatalf("PUT /api/v1/settings/ssh status = %d, want 200; body: %s", rr.Code, rr.Body.String())
		}

		var got dto.SSHSettings
		if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode SSHSettings: %v", err)
		}
		if !got.Enabled || !got.Running || got.Port != 2222 {
			t.Errorf("unexpected updated SSHSettings: %+v", got)
		}

		cached := server.GetNetworkServicesCache()
		if cached == nil || cached.SSH.Port != 2222 {
			t.Errorf("networkServicesCache not refreshed immediately: %+v", cached)
		}

		nsRR := httptest.NewRecorder()
		server.router.ServeHTTP(nsRR, httptest.NewRequest(http.MethodGet, "/api/v1/settings/network-services", nil))
		if nsRR.Code != http.StatusOK {
			t.Fatalf("GET /api/v1/settings/network-services status = %d, want 200", nsRR.Code)
		}
		var ns dto.NetworkServicesStatus
		if err := json.Unmarshal(nsRR.Body.Bytes(), &ns); err != nil {
			t.Fatalf("decode network-services: %v", err)
		}
		if ns.SSH.Port != 2222 {
			t.Errorf("GET network-services SSH.Port = %d, want 2222", ns.SSH.Port)
		}
	})

	t.Run("strict JSON, 400 validation, 409 conflicts, 502 error/redaction, 503 preflight", func(t *testing.T) {
		h := newAPIFakeSSHEmhttpd(t, apiFullSSHVarIni, "")
		server, _ := setupTestServer()
		server.SetSystemSettingsController(controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
			SSHPortTaken:      func(int) bool { return false },
			VarIniPath:        h.varIniPath,
			EmhttpdSocketPath: h.sockPath,
			AgentPort:         8080,
		}))

		// 400 Bad Request
		for _, body := range []string{`{}`, `{"unknown":1}`, `{"port":2222}{"extra":1}`, `{"port":0}`, `{"port":65536}`} {
			rr := httptest.NewRecorder()
			server.router.ServeHTTP(rr, httptest.NewRequest(http.MethodPut, "/api/v1/settings/ssh", strings.NewReader(body)))
			if rr.Code != http.StatusBadRequest {
				t.Errorf("body %s: status = %d, want 400; resp: %s", body, rr.Code, rr.Body.String())
			}
		}

		// 409 Conflict (HTTP 80, Telnet 23, Agent 8080)
		for _, body := range []string{`{"port":80}`, `{"port":23}`, `{"port":8080}`} {
			rr := httptest.NewRecorder()
			server.router.ServeHTTP(rr, httptest.NewRequest(http.MethodPut, "/api/v1/settings/ssh", strings.NewReader(body)))
			if rr.Code != http.StatusConflict {
				t.Errorf("conflict body %s: status = %d, want 409; resp: %s", body, rr.Code, rr.Body.String())
			}
		}

		// 502 Bad Gateway without leaking csrf_token
		h.mu.Lock()
		h.responseBody = "emhttpd error API_SSH_CSRF_SECRET_999"
		h.mu.Unlock()
		rr502 := httptest.NewRecorder()
		server.router.ServeHTTP(rr502, httptest.NewRequest(http.MethodPut, "/api/v1/settings/ssh", strings.NewReader(`{"port":2222}`)))
		if rr502.Code != http.StatusBadGateway {
			t.Errorf("emhttpd error body status = %d, want 502; resp: %s", rr502.Code, rr502.Body.String())
		}
		if strings.Contains(rr502.Body.String(), "API_SSH_CSRF_SECRET_999") {
			t.Errorf("502 response leaked csrf_token: %s", rr502.Body.String())
		}

		// 502 Bad Gateway when emhttpd returns empty 200 OK but var.ini never updates
		hUnconfirmed := newAPIFakeSSHEmhttpd(t, apiFullSSHVarIni, "")
		hUnconfirmed.skipVarWrite = true
		var unconfirmedRefreshCalls atomic.Int32
		server.SetSystemSettingsController(controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
			SSHPortTaken:      func(int) bool { return false },
			VarIniPath:        hUnconfirmed.varIniPath,
			EmhttpdSocketPath: hUnconfirmed.sockPath,
			AgentPort:         8080,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       50 * time.Millisecond,
		}))
		server.networkServicesStatus = func() (*dto.NetworkServicesStatus, error) {
			unconfirmedRefreshCalls.Add(1)
			return &dto.NetworkServicesStatus{Timestamp: time.Now()}, nil
		}
		rrUnconfirmed := httptest.NewRecorder()
		server.router.ServeHTTP(rrUnconfirmed, httptest.NewRequest(http.MethodPut, "/api/v1/settings/ssh", strings.NewReader(`{"port":2222}`)))
		if rrUnconfirmed.Code != http.StatusBadGateway {
			t.Errorf("unconfirmed var.ini status = %d, want 502; resp: %s", rrUnconfirmed.Code, rrUnconfirmed.Body.String())
		}
		if unconfirmedRefreshCalls.Load() != 0 {
			t.Errorf("cache refresh calls on unconfirmed SSH update = %d, want 0", unconfirmedRefreshCalls.Load())
		}

		// 503 Service Unavailable on missing baseline key
		incomplete := strings.Replace(apiFullSSHVarIni, `USE_UPNP="no"`+"\n", "", 1)
		hIncomplete := newAPIFakeSSHEmhttpd(t, incomplete, "")
		server.SetSystemSettingsController(controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
			SSHPortTaken:      func(int) bool { return false },
			VarIniPath:        hIncomplete.varIniPath,
			EmhttpdSocketPath: hIncomplete.sockPath,
			AgentPort:         8080,
		}))
		rr503 := httptest.NewRecorder()
		server.router.ServeHTTP(rr503, httptest.NewRequest(http.MethodPut, "/api/v1/settings/ssh", strings.NewReader(`{"port":2222}`)))
		if rr503.Code != http.StatusServiceUnavailable {
			t.Errorf("missing baseline status = %d, want 503; resp: %s", rr503.Code, rr503.Body.String())
		}
	})

	t.Run("mid-apply socket disconnect returns 200 when confirmed and 502 when unconfirmed", func(t *testing.T) {
		hOK := newAPIFakeSSHEmhttpd(t, apiFullSSHVarIni, "")
		hOK.dropConn = true
		hOK.writeOnDrop = true
		hOK.applyDelay = 20 * time.Millisecond

		server, _ := setupTestServer()
		server.SetSystemSettingsController(controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
			SSHPortTaken:      func(int) bool { return false },
			VarIniPath:        hOK.varIniPath,
			EmhttpdSocketPath: hOK.sockPath,
			AgentPort:         8080,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       300 * time.Millisecond,
			ListProcessNames:  func() map[string]struct{} { return map[string]struct{}{"sshd": {}} },
		}))
		server.networkServicesStatus = func() (*dto.NetworkServicesStatus, error) {
			return &dto.NetworkServicesStatus{
				SSH:       dto.NetworkServiceInfo{Name: "SSH", Enabled: true, Running: true, Port: 2201},
				Timestamp: time.Now(),
			}, nil
		}

		rrOK := httptest.NewRecorder()
		server.router.ServeHTTP(rrOK, httptest.NewRequest(http.MethodPut, "/api/v1/settings/ssh", strings.NewReader(`{"port":2201}`)))
		if rrOK.Code != http.StatusOK {
			t.Fatalf("confirmed socket drop status = %d, want 200; body: %s", rrOK.Code, rrOK.Body.String())
		}
		if cached := server.GetNetworkServicesCache(); cached == nil || cached.SSH.Port != 2201 {
			t.Errorf("cache not refreshed after confirmed socket drop: %+v", cached)
		}

		hFail := newAPIFakeSSHEmhttpd(t, apiFullSSHVarIni, "")
		hFail.dropConn = true
		hFail.writeOnDrop = false
		server.SetSystemSettingsController(controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
			SSHPortTaken:      func(int) bool { return false },
			VarIniPath:        hFail.varIniPath,
			EmhttpdSocketPath: hFail.sockPath,
			AgentPort:         8080,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       60 * time.Millisecond,
		}))

		rrFail := httptest.NewRecorder()
		server.router.ServeHTTP(rrFail, httptest.NewRequest(http.MethodPut, "/api/v1/settings/ssh", strings.NewReader(`{"port":2202}`)))
		if rrFail.Code != http.StatusBadGateway {
			t.Fatalf("unconfirmed socket drop status = %d, want 502; body: %s", rrFail.Code, rrFail.Body.String())
		}
	})
}
