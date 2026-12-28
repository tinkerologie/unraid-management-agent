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
)

func setupTestServerWithSharesDir(t *testing.T) (*Server, string, string) {
	t.Helper()
	server, dir := setupTestServerWithBootConfig(t)
	sharesDir := filepath.Join(dir, "shares")
	if err := os.Mkdir(sharesDir, 0o700); err != nil {
		t.Fatalf("mkdir shares: %v", err)
	}
	return server, dir, sharesDir
}

func TestShareConfigHTTP_PartialUpdatePreservesBootConfigAndExportNFS(t *testing.T) {
	tests := []struct {
		name string
		eol  string
	}{
		{name: "LF", eol: "\n"},
		{name: "CRLF", eol: "\r\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, _, sharesDir := setupTestServerWithSharesDir(t)
			cfgPath := filepath.Join(sharesDir, "media.cfg")
			orig := "# Share configuration" + tt.eol +
				`shareComment="Original Media"` + tt.eol +
				`shareAllocator="highwater"` + tt.eol +
				"" + tt.eol +
				`shareCachePool="cache_nvme"` + tt.eol +
				`shareUseCache="yes"` + tt.eol +
				`shareExport="e"` + tt.eol +
				`shareExportNFS="-"` + tt.eol +
				`shareExportNFSFsid="102"` + tt.eol +
				`shareSecurity="public"` + tt.eol

			if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
				t.Fatalf("write media.cfg: %v", err)
			}

			// URL param "media" overrides body "name", empty fields remain untouched.
			body := `{"name":"ignored_body_name","comment":"Movies and TV","export_nfs":"e","allocator":""}`
			req := httptest.NewRequest(http.MethodPost, "/api/v1/shares/media/config", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			server.router.ServeHTTP(rr, req)

			if rr.Code != http.StatusOK {
				t.Fatalf("POST /api/v1/shares/media/config status = %d, want 200; body: %s", rr.Code, rr.Body.String())
			}

			var resp dto.Response
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if !resp.Success {
				t.Fatalf("expected success=true, got %+v", resp)
			}

			want := "# Share configuration" + tt.eol +
				`shareComment="Movies and TV"` + tt.eol +
				`shareAllocator="highwater"` + tt.eol +
				"" + tt.eol +
				`shareCachePool="cache_nvme"` + tt.eol +
				`shareUseCache="yes"` + tt.eol +
				`shareExport="e"` + tt.eol +
				`shareExportNFS="e"` + tt.eol +
				`shareExportNFSFsid="102"` + tt.eol +
				`shareSecurity="public"` + tt.eol

			gotBytes, err := os.ReadFile(cfgPath) // #nosec G304 -- test temp dir
			if err != nil {
				t.Fatalf("read media.cfg: %v", err)
			}
			if string(gotBytes) != want {
				t.Errorf("media.cfg mismatch:\ngot:\n%q\nwant:\n%q", string(gotBytes), want)
			}

			bakBytes, err := os.ReadFile(cfgPath + ".bak") // #nosec G304 -- test temp dir
			if err != nil {
				t.Fatalf("read media.cfg.bak: %v", err)
			}
			if string(bakBytes) != orig {
				t.Errorf("media.cfg.bak mismatch:\ngot:\n%q\nwant:\n%q", string(bakBytes), orig)
			}

			// Verify GET /api/v1/shares/media/config reads back updated shareExportNFS and comment.
			getReq := httptest.NewRequest(http.MethodGet, "/api/v1/shares/media/config", nil)
			getRR := httptest.NewRecorder()
			server.router.ServeHTTP(getRR, getReq)
			if getRR.Code != http.StatusOK {
				t.Fatalf("GET /api/v1/shares/media/config status = %d, want 200; body: %s", getRR.Code, getRR.Body.String())
			}
			var got dto.ShareConfig
			if err := json.Unmarshal(getRR.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode GET response: %v", err)
			}
			if got.Name != "media" || got.Comment != "Movies and TV" || got.ExportNFS != "e" || got.Allocator != "highwater" || got.Export != "e" {
				t.Errorf("GET /api/v1/shares/media/config returned unexpected config: %+v", got)
			}
		})
	}
}

func TestShareConfigHTTP_CreateAndEmptyNoOpBehavior(t *testing.T) {
	t.Run("creates new share cfg inside existing shares directory", func(t *testing.T) {
		server, _, sharesDir := setupTestServerWithSharesDir(t)
		cfgPath := filepath.Join(sharesDir, "backups.cfg")

		body := `{"comment":"Nightly backups","allocator":"mostfree","include_disks":["disk1","disk2"],"export_nfs":"e"}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/shares/backups/config", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("POST new share status = %d, want 200; body: %s", rr.Code, rr.Body.String())
		}

		gotBytes, err := os.ReadFile(cfgPath) // #nosec G304 -- test temp dir
		if err != nil {
			t.Fatalf("read created backups.cfg: %v", err)
		}
		want := strings.Join([]string{
			`shareComment="Nightly backups"`,
			`shareAllocator="mostfree"`,
			`shareInclude="disk1,disk2"`,
			`shareExportNFS="e"`,
			"",
		}, "\n")
		if string(gotBytes) != want {
			t.Errorf("created backups.cfg mismatch:\ngot:\n%q\nwant:\n%q", string(gotBytes), want)
		}
		if _, err := os.Stat(cfgPath + ".bak"); !os.IsNotExist(err) {
			t.Errorf("new share cfg must not create .bak, stat err = %v", err)
		}

		// Read back via GET to confirm round-trip symmetry.
		getReq := httptest.NewRequest(http.MethodGet, "/api/v1/shares/backups/config", nil)
		getRR := httptest.NewRecorder()
		server.router.ServeHTTP(getRR, getReq)
		if getRR.Code != http.StatusOK {
			t.Fatalf("GET created share status = %d, want 200", getRR.Code)
		}
		var got dto.ShareConfig
		if err := json.Unmarshal(getRR.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode GET: %v", err)
		}
		if got.ExportNFS != "e" || len(got.IncludeDisks) != 2 || got.IncludeDisks[0] != "disk1" || got.IncludeDisks[1] != "disk2" {
			t.Errorf("unexpected GET config after create: %+v", got)
		}
	})

	t.Run("fails cleanly with 500 when shares directory does not exist", func(t *testing.T) {
		server, dir := setupTestServerWithBootConfig(t)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/shares/media/config", strings.NewReader(`{"comment":"Media"}`))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, req)

		if rr.Code != http.StatusInternalServerError {
			t.Fatalf("POST with missing shares dir status = %d, want 500; body: %s", rr.Code, rr.Body.String())
		}
		if _, err := os.Stat(filepath.Join(dir, "shares")); !os.IsNotExist(err) {
			t.Errorf("missing shares directory must not be created, stat err = %v", err)
		}
	})

	t.Run("empty object against existing file returns 200 without modifying file or .bak", func(t *testing.T) {
		server, _, sharesDir := setupTestServerWithSharesDir(t)
		cfgPath := filepath.Join(sharesDir, "appdata.cfg")
		orig := "shareComment=\"App data\"\nshareUseCache=\"only\"\n"
		if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
			t.Fatalf("write appdata.cfg: %v", err)
		}
		past := time.Now().Add(-1 * time.Hour).Truncate(time.Second)
		if err := os.Chtimes(cfgPath, past, past); err != nil {
			t.Fatalf("chtimes: %v", err)
		}

		req := httptest.NewRequest(http.MethodPost, "/api/v1/shares/appdata/config", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("POST {} status = %d, want 200; body: %s", rr.Code, rr.Body.String())
		}
		info, err := os.Stat(cfgPath)
		if err != nil {
			t.Fatalf("stat appdata.cfg: %v", err)
		}
		if !info.ModTime().Equal(past) {
			t.Errorf("empty object modified mtime: got %v, want %v", info.ModTime(), past)
		}
		if _, err := os.Stat(cfgPath + ".bak"); !os.IsNotExist(err) {
			t.Errorf("empty object must not create .bak, stat err = %v", err)
		}
	})

	t.Run("empty object against missing file inside existing shares dir does not fabricate empty file", func(t *testing.T) {
		server, _, sharesDir := setupTestServerWithSharesDir(t)
		cfgPath := filepath.Join(sharesDir, "unconfigured.cfg")

		req := httptest.NewRequest(http.MethodPost, "/api/v1/shares/unconfigured/config", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("POST {} against missing share cfg status = %d, want 200; body: %s", rr.Code, rr.Body.String())
		}
		if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
			t.Errorf("empty object must not fabricate empty share cfg, stat err = %v", err)
		}
	})
}

func TestShareConfigHTTP_RejectsDisallowedValuesAndPathTraversal(t *testing.T) {
	t.Run("disallowed INI values rejected with 400 before touching disk", func(t *testing.T) {
		tests := []struct {
			name string
			body string
		}{
			{name: "newline LF in comment", body: `{"comment":"bad\nshareSecurity=\"public\""}`},
			{name: "carriage return CR in floor", body: `{"floor":"10GB\r20GB"}`},
			{name: "null byte in export_nfs", body: `{"export_nfs":"e\u0000evil"}`},
			{name: "tab control char in allocator", body: `{"allocator":"high\twater"}`},
			{name: "DEL control char in security", body: `{"security":"private\u007f"}`},
			{name: "double quote in comment", body: `{"comment":"hello\"world"}`},
			{name: "backslash in comment", body: `{"comment":"path\\value"}`},
			{name: "newline in include_disks element", body: `{"include_disks":["disk1","disk2\nshareExport=\"e\""]}`},
			{name: "quote in exclude_disks element", body: `{"exclude_disks":["disk3\"evil"]}`},
			{name: "backslash in exclude_disks element", body: `{"exclude_disks":["disk3\\evil"]}`},
			{name: "null byte in include_disks element", body: `{"include_disks":["disk1\u0000"]}`},
			{name: "comma in include_disks element", body: `{"include_disks":["disk1,disk2"]}`},
			{name: "empty string in exclude_disks element", body: `{"exclude_disks":["disk1",""]}`},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				server, _, sharesDir := setupTestServerWithSharesDir(t)
				cfgPath := filepath.Join(sharesDir, "media.cfg")
				orig := "shareComment=\"Clean\"\nshareExport=\"e\"\n"
				if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
					t.Fatalf("write media.cfg: %v", err)
				}

				req := httptest.NewRequest(http.MethodPost, "/api/v1/shares/media/config", strings.NewReader(tt.body))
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
					t.Fatalf("read media.cfg: %v", err)
				}
				if string(gotBytes) != orig {
					t.Errorf("media.cfg modified on rejected request:\ngot:\n%q\nwant:\n%q", string(gotBytes), orig)
				}
				if _, bakErr := os.Stat(cfgPath + ".bak"); !os.IsNotExist(bakErr) {
					t.Errorf("rejected request must not create .bak, stat err = %v", bakErr)
				}
			})
		}
	})

	t.Run("path traversal share names rejected with 400 and leave disk untouched", func(t *testing.T) {
		badNames := []string{
			"..evil",
			"share..parent",
			"bad;cmd",
			"-leadinghyphen",
		}
		for _, badName := range badNames {
			t.Run(badName, func(t *testing.T) {
				server, dir, _ := setupTestServerWithSharesDir(t)
				outsidePath := filepath.Join(dir, "evil.cfg")

				req := httptest.NewRequest(http.MethodPost, "/api/v1/shares/"+badName+"/config", strings.NewReader(`{"comment":"test"}`))
				req.Header.Set("Content-Type", "application/json")
				rr := httptest.NewRecorder()
				server.router.ServeHTTP(rr, req)

				if rr.Code != http.StatusBadRequest {
					t.Errorf("share name %q status = %d, want 400 Bad Request; body: %s", badName, rr.Code, rr.Body.String())
				}
				if _, err := os.Stat(outsidePath); !os.IsNotExist(err) {
					t.Errorf("unexpected file created outside shares dir: %s", outsidePath)
				}
			})
		}
	})
}

func TestShareConfigHTTP_ConcurrentUpdatesNoLostWrites(t *testing.T) {
	server, _, sharesDir := setupTestServerWithSharesDir(t)
	cfgPath := filepath.Join(sharesDir, "media.cfg")
	orig := strings.Join([]string{
		`shareComment="Init"`,
		`shareAllocator="highwater"`,
		`shareFloor="0"`,
		`shareExport="e"`,
		`shareExportNFS="-"`,
		`shareCachePool="cache_nvme"`,
		"",
	}, "\n")
	if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
		t.Fatalf("write media.cfg: %v", err)
	}

	payloads := []string{
		`{"comment":"Concurrent Media"}`,
		`{"allocator":"mostfree"}`,
		`{"floor":"100GB"}`,
		`{"export_nfs":"e"}`,
		`{"include_disks":["disk1","disk2"]}`,
		`{"security":"private"}`,
	}

	var wg sync.WaitGroup
	errCh := make(chan string, len(payloads))
	for _, p := range payloads {
		wg.Add(1)
		go func(body string) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/shares/media/config", strings.NewReader(body))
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

	got := server.GetShareConfig("media")
	if got == nil {
		t.Fatal("server.GetShareConfig() returned nil")
	}
	if got.Comment != "Concurrent Media" || got.Allocator != "mostfree" || got.Floor != "100GB" ||
		got.ExportNFS != "e" || got.Security != "private" ||
		len(got.IncludeDisks) != 2 || got.IncludeDisks[0] != "disk1" || got.IncludeDisks[1] != "disk2" {
		t.Errorf("lost concurrent update: %+v", got)
	}

	raw, err := os.ReadFile(cfgPath) // #nosec G304 -- test temp dir
	if err != nil {
		t.Fatalf("read final media.cfg: %v", err)
	}
	if !strings.Contains(string(raw), `shareCachePool="cache_nvme"`) {
		t.Errorf("unrelated shareCachePool key lost during concurrent writes:\n%s", string(raw))
	}
}

func TestShareConfigHTTP_RejectsRawInvalidUTF8AndOversizedBody(t *testing.T) {
	server, _, sharesDir := setupTestServerWithSharesDir(t)
	cfgPath := filepath.Join(sharesDir, "media.cfg")
	orig := "shareComment=\"Original\"\nshareExportNFS=\"e\"\n"
	if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
		t.Fatalf("write media.cfg: %v", err)
	}

	cases := []struct {
		name string
		body []byte
	}{
		{
			name: "raw 0xff byte in JSON string",
			body: []byte("{\"comment\":\"bad\xffvalue\"}"),
		},
		{
			name: "oversized request body",
			body: append([]byte(`{"comment":"`), append(bytes.Repeat([]byte("a"), maxBootConfigRequestBodyBytes+16), []byte(`"}`)...)...),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/shares/media/config", bytes.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			server.router.ServeHTTP(rr, req)

			if rr.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 Bad Request; body: %s", rr.Code, rr.Body.String())
			}

			gotBytes, err := os.ReadFile(cfgPath) // #nosec G304 -- test temp dir
			if err != nil {
				t.Fatalf("read media.cfg: %v", err)
			}
			if string(gotBytes) != orig {
				t.Errorf("media.cfg modified on rejected request:\ngot:\n%q\nwant:\n%q", string(gotBytes), orig)
			}
			if _, bakErr := os.Stat(cfgPath + ".bak"); !os.IsNotExist(bakErr) {
				t.Errorf("rejected request must not create .bak, stat err = %v", bakErr)
			}
		})
	}
}
