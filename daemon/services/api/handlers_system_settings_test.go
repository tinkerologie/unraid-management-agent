package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
)

func setupTestServerWithBootConfig(t *testing.T) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	server, _ := setupTestServer()
	server.SetConfigCollector(collectors.NewConfigCollectorWithDir(dir))
	return server, dir
}

func TestSystemSettingsHTTP_PartialUpdatePreservesBootConfig(t *testing.T) {
	tests := []struct {
		name string
		eol  string
	}{
		{name: "LF", eol: "\n"},
		{name: "CRLF", eol: "\r\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, dir := setupTestServerWithBootConfig(t)
			cfgPath := filepath.Join(dir, "ident.cfg")
			orig := "# Unraid identity" + tt.eol +
				`NAME="Tower"` + tt.eol +
				`COMMENT="Media server"` + tt.eol +
				`SYS_MODEL="Custom"` + tt.eol +
				"" + tt.eol +
				`USE_SSH="yes"` + tt.eol +
				`PORTSSH="22"` + tt.eol +
				`USE_NTP="yes"` + tt.eol +
				`NTP_SERVER1="time1.google.com"` + tt.eol +
				`USE_SSL="auto"` + tt.eol +
				`TIMEZONE="UTC"` + tt.eol

			if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
				t.Fatalf("write ident.cfg: %v", err)
			}

			// Partial update: only description changed; omitted/empty fields must remain untouched.
			body := `{"description":"Primary Home NAS","server_name":""}`
			req := httptest.NewRequest(http.MethodPost, "/api/v1/settings/system", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			server.router.ServeHTTP(rr, req)

			if rr.Code != http.StatusOK {
				t.Fatalf("POST /api/v1/settings/system status = %d, want 200; body: %s", rr.Code, rr.Body.String())
			}

			var resp dto.Response
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if !resp.Success {
				t.Fatalf("expected success=true, got %+v", resp)
			}

			want := "# Unraid identity" + tt.eol +
				`NAME="Tower"` + tt.eol +
				`COMMENT="Primary Home NAS"` + tt.eol +
				`SYS_MODEL="Custom"` + tt.eol +
				"" + tt.eol +
				`USE_SSH="yes"` + tt.eol +
				`PORTSSH="22"` + tt.eol +
				`USE_NTP="yes"` + tt.eol +
				`NTP_SERVER1="time1.google.com"` + tt.eol +
				`USE_SSL="auto"` + tt.eol +
				`TIMEZONE="UTC"` + tt.eol

			gotBytes, err := os.ReadFile(cfgPath) // #nosec G304 -- test temp dir
			if err != nil {
				t.Fatalf("read ident.cfg: %v", err)
			}
			if string(gotBytes) != want {
				t.Errorf("ident.cfg mismatch:\ngot:\n%q\nwant:\n%q", string(gotBytes), want)
			}

			// Backup must contain the exact pre-patch content.
			bakBytes, err := os.ReadFile(cfgPath + ".bak") // #nosec G304 -- test temp dir
			if err != nil {
				t.Fatalf("read ident.cfg.bak: %v", err)
			}
			if string(bakBytes) != orig {
				t.Errorf("ident.cfg.bak mismatch:\ngot:\n%q\nwant:\n%q", string(bakBytes), orig)
			}

			// GET /api/v1/settings/system reflects updated values via the same boot config dir.
			getReq := httptest.NewRequest(http.MethodGet, "/api/v1/settings/system", nil)
			getRR := httptest.NewRecorder()
			server.router.ServeHTTP(getRR, getReq)

			if getRR.Code != http.StatusOK {
				t.Fatalf("GET /api/v1/settings/system status = %d, want 200; body: %s", getRR.Code, getRR.Body.String())
			}
			var got dto.SystemSettings
			if err := json.Unmarshal(getRR.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode GET response: %v", err)
			}
			if got.ServerName != "Tower" || got.Description != "Primary Home NAS" || got.Model != "Custom" || got.Timezone != "UTC" {
				t.Errorf("GET /api/v1/settings/system returned unexpected settings: %+v", got)
			}
		})
	}
}

func TestSystemSettingsHTTP_EmptyObjectNoOpAndMissingFile(t *testing.T) {
	t.Run("empty object against existing file returns 200 without modifying file or .bak", func(t *testing.T) {
		server, dir := setupTestServerWithBootConfig(t)
		cfgPath := filepath.Join(dir, "ident.cfg")
		orig := "NAME=\"Tower\"\nUSE_SSH=\"yes\"\n"
		if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
			t.Fatalf("write ident.cfg: %v", err)
		}
		past := time.Now().Add(-1 * time.Hour).Truncate(time.Second)
		if err := os.Chtimes(cfgPath, past, past); err != nil {
			t.Fatalf("chtimes: %v", err)
		}

		req := httptest.NewRequest(http.MethodPost, "/api/v1/settings/system", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("POST {} status = %d, want 200; body: %s", rr.Code, rr.Body.String())
		}

		info, err := os.Stat(cfgPath)
		if err != nil {
			t.Fatalf("stat ident.cfg: %v", err)
		}
		if !info.ModTime().Equal(past) {
			t.Errorf("empty object modified ident.cfg mtime: got %v, want %v", info.ModTime(), past)
		}
		if _, err := os.Stat(cfgPath + ".bak"); !os.IsNotExist(err) {
			t.Errorf("empty object must not create .bak, stat err = %v", err)
		}
	})

	t.Run("missing ident.cfg returns 500 and does not fabricate file", func(t *testing.T) {
		server, dir := setupTestServerWithBootConfig(t)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/settings/system", strings.NewReader(`{"server_name":"Vault"}`))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, req)

		if rr.Code != http.StatusInternalServerError {
			t.Fatalf("POST with missing ident.cfg status = %d, want 500; body: %s", rr.Code, rr.Body.String())
		}
		if _, err := os.Stat(filepath.Join(dir, "ident.cfg")); !os.IsNotExist(err) {
			t.Errorf("ident.cfg must not be fabricated when missing, stat err = %v", err)
		}
	})
}

func TestSystemSettingsHTTP_ModelKeyAlignment(t *testing.T) {
	t.Run("legacy MODEL updated in place", func(t *testing.T) {
		server, dir := setupTestServerWithBootConfig(t)
		cfgPath := filepath.Join(dir, "ident.cfg")
		if err := os.WriteFile(cfgPath, []byte("NAME=\"Tower\"\nMODEL=\"OldModel\"\n"), 0o600); err != nil {
			t.Fatalf("write ident.cfg: %v", err)
		}

		// GET falls back to legacy MODEL.
		getReq := httptest.NewRequest(http.MethodGet, "/api/v1/settings/system", nil)
		getRR := httptest.NewRecorder()
		server.router.ServeHTTP(getRR, getReq)
		if getRR.Code != http.StatusOK {
			t.Fatalf("GET status = %d, want 200", getRR.Code)
		}
		var before dto.SystemSettings
		if err := json.Unmarshal(getRR.Body.Bytes(), &before); err != nil {
			t.Fatalf("decode GET: %v", err)
		}
		if before.Model != "OldModel" {
			t.Fatalf("GET Model = %q, want OldModel", before.Model)
		}

		// POST updates legacy MODEL in place.
		postReq := httptest.NewRequest(http.MethodPost, "/api/v1/settings/system", strings.NewReader(`{"model":"NewModel"}`))
		postReq.Header.Set("Content-Type", "application/json")
		postRR := httptest.NewRecorder()
		server.router.ServeHTTP(postRR, postReq)
		if postRR.Code != http.StatusOK {
			t.Fatalf("POST status = %d, want 200", postRR.Code)
		}

		gotBytes, err := os.ReadFile(cfgPath) // #nosec G304 -- test temp dir
		if err != nil {
			t.Fatalf("read ident.cfg: %v", err)
		}
		if string(gotBytes) != "NAME=\"Tower\"\nMODEL=\"NewModel\"\n" {
			t.Errorf("ident.cfg = %q, want legacy MODEL updated in place", string(gotBytes))
		}
	})

	t.Run("canonical SYS_MODEL preferred over legacy MODEL", func(t *testing.T) {
		server, dir := setupTestServerWithBootConfig(t)
		cfgPath := filepath.Join(dir, "ident.cfg")
		if err := os.WriteFile(cfgPath, []byte("NAME=\"Tower\"\nSYS_MODEL=\"Canon\"\nMODEL=\"Legacy\"\n"), 0o600); err != nil {
			t.Fatalf("write ident.cfg: %v", err)
		}

		postReq := httptest.NewRequest(http.MethodPost, "/api/v1/settings/system", strings.NewReader(`{"model":"CanonV2"}`))
		postReq.Header.Set("Content-Type", "application/json")
		postRR := httptest.NewRecorder()
		server.router.ServeHTTP(postRR, postReq)
		if postRR.Code != http.StatusOK {
			t.Fatalf("POST status = %d, want 200", postRR.Code)
		}

		getReq := httptest.NewRequest(http.MethodGet, "/api/v1/settings/system", nil)
		getRR := httptest.NewRecorder()
		server.router.ServeHTTP(getRR, getReq)
		var after dto.SystemSettings
		if err := json.Unmarshal(getRR.Body.Bytes(), &after); err != nil {
			t.Fatalf("decode GET: %v", err)
		}
		if after.Model != "CanonV2" {
			t.Errorf("GET Model = %q, want CanonV2", after.Model)
		}
	})
}

func TestSystemSettingsHTTP_RejectsDisallowedINIValues(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "newline LF", body: `{"server_name":"Tower\nUSE_SSH=\"no\""}`},
		{name: "carriage return CR", body: `{"description":"bad\rvalue"}`},
		{name: "null byte", body: `{"server_name":"Tower\u0000evil"}`},
		{name: "tab control char", body: `{"description":"bad\tvalue"}`},
		{name: "DEL control char", body: `{"model":"bad\u007fvalue"}`},
		{name: "double quote", body: `{"description":"hello\"world"}`},
		{name: "backslash", body: `{"description":"path\\value"}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, dir := setupTestServerWithBootConfig(t)
			cfgPath := filepath.Join(dir, "ident.cfg")
			orig := "NAME=\"Tower\"\nUSE_SSH=\"yes\"\n"
			if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
				t.Fatalf("write ident.cfg: %v", err)
			}

			req := httptest.NewRequest(http.MethodPost, "/api/v1/settings/system", strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			server.router.ServeHTTP(rr, req)

			if rr.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400 Bad Request; body: %s", rr.Code, rr.Body.String())
			}

			var resp dto.Response
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if resp.Success {
				t.Errorf("expected success=false, got %+v", resp)
			}

			gotBytes, err := os.ReadFile(cfgPath) // #nosec G304 -- test temp dir
			if err != nil {
				t.Fatalf("read ident.cfg: %v", err)
			}
			if string(gotBytes) != orig {
				t.Errorf("ident.cfg modified on rejected request:\ngot:\n%q\nwant:\n%q", string(gotBytes), orig)
			}
			if _, bakErr := os.Stat(cfgPath + ".bak"); !os.IsNotExist(bakErr) {
				t.Errorf("rejected request must not create .bak, stat err = %v", bakErr)
			}
		})
	}
}

func TestSystemSettingsHTTP_ConcurrentUpdatesNoLostWrites(t *testing.T) {
	server, dir := setupTestServerWithBootConfig(t)
	cfgPath := filepath.Join(dir, "ident.cfg")
	orig := "NAME=\"Init\"\nCOMMENT=\"Init\"\nTIMEZONE=\"UTC\"\nUSE_SSH=\"yes\"\n"
	if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
		t.Fatalf("write ident.cfg: %v", err)
	}

	payloads := []string{
		`{"server_name":"Vault"}`,
		`{"description":"Concurrent NAS"}`,
		`{"timezone":"Europe/London"}`,
		`{"model":"Supermicro"}`,
	}

	var wg sync.WaitGroup
	errCh := make(chan string, len(payloads))
	for _, p := range payloads {
		wg.Add(1)
		go func(body string) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/settings/system", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			server.router.ServeHTTP(rr, req)
			if rr.Code != http.StatusOK {
				errCh <- rr.Body.String()
			}
		}(p)
	}
	wg.Wait()
	close(errCh)

	for msg := range errCh {
		t.Fatalf("concurrent POST failed: %s", msg)
	}

	got := server.GetSystemSettings()
	if got == nil {
		t.Fatal("server.GetSystemSettings() returned nil")
	}
	if got.ServerName != "Vault" || got.Description != "Concurrent NAS" || got.Timezone != "Europe/London" || got.Model != "Supermicro" {
		t.Errorf("lost concurrent update: %+v", got)
	}
}

func TestSystemSettingsHTTP_RejectsRawInvalidUTF8AndOversizedBody(t *testing.T) {
	server, dir := setupTestServerWithBootConfig(t)
	cfgPath := filepath.Join(dir, "ident.cfg")
	orig := "NAME=\"Tower\"\nCOMMENT=\"Original\"\n"
	if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
		t.Fatalf("write ident.cfg: %v", err)
	}

	cases := []struct {
		name string
		body []byte
	}{
		{
			name: "raw 0xff byte in JSON string",
			body: []byte("{\"description\":\"bad\xffvalue\"}"),
		},
		{
			name: "oversized request body",
			body: append([]byte(`{"description":"`), append(bytes.Repeat([]byte("a"), maxBootConfigRequestBodyBytes+16), []byte(`"}`)...)...),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/settings/system", bytes.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			server.router.ServeHTTP(rr, req)

			if rr.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 Bad Request; body: %s", rr.Code, rr.Body.String())
			}

			gotBytes, err := os.ReadFile(cfgPath) // #nosec G304 -- test temp dir
			if err != nil {
				t.Fatalf("read ident.cfg: %v", err)
			}
			if string(gotBytes) != orig {
				t.Errorf("ident.cfg modified on rejected request:\ngot:\n%q\nwant:\n%q", string(gotBytes), orig)
			}
			if _, bakErr := os.Stat(cfgPath + ".bak"); !os.IsNotExist(bakErr) {
				t.Errorf("rejected request must not create .bak, stat err = %v", bakErr)
			}
		})
	}
}
