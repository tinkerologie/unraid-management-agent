package api

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

const apiTestFlashBackupToken = "flash-backup-bearer-token-test"

func setupFlashBackupTestEnv(t *testing.T) (bootDir, mntRoot, destDir string) {
	t.Helper()
	bootDir = t.TempDir()
	mntRoot = t.TempDir()
	destDir = filepath.Join(mntRoot, "user", "backups")

	writeFile := func(root, rel string, content []byte) {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(full), err)
		}
		if err := os.WriteFile(full, content, 0o600); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}

	writeFile(bootDir, "bzimage", bytes.Repeat([]byte("kernel-data-"), 512))
	writeFile(bootDir, "config/ident.cfg", []byte("NAME=\"Tower\"\n"))
	writeFile(bootDir, "prev/old.img", bytes.Repeat([]byte("excluded-"), 1024))
	writeFile(bootDir, "tower-v7-0-0-boot-backup-20250101-000000.zip", []byte("old-backup"))

	if err := os.MkdirAll(destDir, 0o750); err != nil {
		t.Fatalf("mkdir destDir: %v", err)
	}
	return bootDir, mntRoot, destDir
}

func newFlashBackupTestServer(
	t *testing.T,
	cfg domain.Config,
	ctrlOpts controllers.FlashBackupOptions,
) *Server {
	t.Helper()
	ctx := &domain.Context{
		Config: cfg,
		Hub:    domain.NewEventBus(16),
	}
	srv := NewServer(ctx)
	if ctrlOpts.StatfsFn == nil {
		ctrlOpts.StatfsFn = func(_ string, st *syscall.Statfs_t) error {
			st.Bsize = 1
			st.Bavail = 100 * 1024 * 1024
			return nil
		}
	}
	if ctrlOpts.Now == nil {
		fixed := time.Date(2026, 4, 17, 19, 0, 0, 0, time.UTC)
		ctrlOpts.Now = func() time.Time { return fixed }
	}
	srv.SetFlashBackupController(controllers.NewFlashBackupController(ctrlOpts))
	srv.systemCache.Store(&dto.SystemInfo{
		Hostname: "Unraid-Main",
		Version:  "7.2.0",
	})
	return srv
}

func TestFlashBackupAuthAndReadOnlyEnforcement(t *testing.T) {
	bootDir, mntRoot, destDir := setupFlashBackupTestEnv(t)

	t.Run("no token configured returns 403 even with ALLOW_UNAUTHENTICATED_WRITES=true", func(t *testing.T) {
		srv := newFlashBackupTestServer(t, domain.Config{
			APIToken:                   "",
			AllowUnauthenticatedWrites: true,
		}, controllers.FlashBackupOptions{
			BootDir:   bootDir,
			MountRoot: mntRoot,
		})

		// GET without token -> 403 + Cache-Control: no-store
		reqGet := httptest.NewRequest(http.MethodGet, "/api/v1/system/flash/backup", nil)
		recGet := httptest.NewRecorder()
		srv.router.ServeHTTP(recGet, reqGet)
		if recGet.Code != http.StatusForbidden {
			t.Fatalf("GET status = %d, want 403; body=%s", recGet.Code, recGet.Body.String())
		}
		if got := recGet.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("GET Cache-Control = %q, want no-store", got)
		}

		// POST without token -> 403 + Cache-Control: no-store
		body := `{"destination_dir":` + jsonQuote(destDir) + `}`
		reqPost := httptest.NewRequest(http.MethodPost, "/api/v1/system/flash/backup", strings.NewReader(body))
		reqPost.Header.Set("Content-Type", "application/json")
		recPost := httptest.NewRecorder()
		srv.router.ServeHTTP(recPost, reqPost)
		if recPost.Code != http.StatusForbidden {
			t.Fatalf("POST status = %d, want 403; body=%s", recPost.Code, recPost.Body.String())
		}
		if got := recPost.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("POST Cache-Control = %q, want no-store", got)
		}
	})

	t.Run("token configured rejects missing or wrong token with 401", func(t *testing.T) {
		srv := newFlashBackupTestServer(t, domain.Config{
			APIToken: apiTestFlashBackupToken,
		}, controllers.FlashBackupOptions{
			BootDir:   bootDir,
			MountRoot: mntRoot,
		})

		req := httptest.NewRequest(http.MethodGet, "/api/v1/system/flash/backup", nil)
		req.Header.Set("Authorization", "Bearer wrong-token")
		rec := httptest.NewRecorder()
		srv.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("GET wrong token status = %d, want 401", rec.Code)
		}
	})

	t.Run("ReadOnly allows authenticated GET but rejects POST with 403", func(t *testing.T) {
		srv := newFlashBackupTestServer(t, domain.Config{
			APIToken: apiTestFlashBackupToken,
			ReadOnly: true,
		}, controllers.FlashBackupOptions{
			BootDir:   bootDir,
			MountRoot: mntRoot,
		})

		// Authenticated GET succeeds in ReadOnly mode.
		reqGet := httptest.NewRequest(http.MethodGet, "/api/v1/system/flash/backup", nil)
		reqGet.Header.Set("Authorization", "Bearer "+apiTestFlashBackupToken)
		recGet := httptest.NewRecorder()
		srv.router.ServeHTTP(recGet, reqGet)
		if recGet.Code != http.StatusOK {
			t.Fatalf("ReadOnly GET status = %d, want 200; body=%s", recGet.Code, recGet.Body.String())
		}

		// Authenticated POST rejected with 403 in ReadOnly mode.
		body := `{"destination_dir":` + jsonQuote(destDir) + `}`
		reqPost := httptest.NewRequest(http.MethodPost, "/api/v1/system/flash/backup", strings.NewReader(body))
		reqPost.Header.Set("Authorization", "Bearer "+apiTestFlashBackupToken)
		reqPost.Header.Set("Content-Type", "application/json")
		recPost := httptest.NewRecorder()
		srv.router.ServeHTTP(recPost, reqPost)
		if recPost.Code != http.StatusForbidden {
			t.Fatalf("ReadOnly POST status = %d, want 403; body=%s", recPost.Code, recPost.Body.String())
		}
		if got := recPost.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("ReadOnly POST Cache-Control = %q, want no-store", got)
		}
	})
}

func TestFlashBackupGETStreamingAndErrors(t *testing.T) {
	bootDir, mntRoot, _ := setupFlashBackupTestEnv(t)

	srv := newFlashBackupTestServer(t, domain.Config{
		APIToken: apiTestFlashBackupToken,
	}, controllers.FlashBackupOptions{
		BootDir:   bootDir,
		MountRoot: mntRoot,
	})

	t.Run("streams valid zip with required headers", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/system/flash/backup?level=0", nil)
		req.Header.Set("Authorization", "Bearer "+apiTestFlashBackupToken)
		rec := httptest.NewRecorder()
		srv.router.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Content-Type"); got != "application/zip" {
			t.Fatalf("Content-Type = %q, want application/zip", got)
		}
		wantDisp := `attachment; filename="unraid-main-v7-2-0-boot-backup-20260417-190000.zip"`
		if got := rec.Header().Get("Content-Disposition"); got != wantDisp {
			t.Fatalf("Content-Disposition = %q, want %q", got, wantDisp)
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", got)
		}
		if got := rec.Header().Get("X-Accel-Buffering"); got != "no" {
			t.Fatalf("X-Accel-Buffering = %q, want no", got)
		}

		zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
		if err != nil {
			t.Fatalf("response is not a valid zip: %v", err)
		}
		found := map[string]bool{}
		for _, f := range zr.File {
			found[f.Name] = true
			if f.Method != zip.Store {
				t.Fatalf("entry %s method = %d, want zip.Store for level=0", f.Name, f.Method)
			}
		}
		if !found["bzimage"] || !found["config/ident.cfg"] {
			t.Fatalf("missing expected entries in zip: %v", found)
		}
		if found["prev/old.img"] || found["tower-v7-0-0-boot-backup-20250101-000000.zip"] {
			t.Fatalf("excluded entries appeared in zip: %v", found)
		}
	})

	t.Run("invalid level query param returns 400", func(t *testing.T) {
		for _, q := range []string{"level=", "level=abc", "level=-1", "level=10", "level=3.5"} {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/system/flash/backup?"+q, nil)
			req.Header.Set("Authorization", "Bearer "+apiTestFlashBackupToken)
			rec := httptest.NewRecorder()
			srv.router.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("query %q: status = %d, want 400", q, rec.Code)
			}
		}
	})

	t.Run("unreadable boot dir returns 503 JSON before zip headers", func(t *testing.T) {
		srvMissing := newFlashBackupTestServer(t, domain.Config{
			APIToken: apiTestFlashBackupToken,
		}, controllers.FlashBackupOptions{
			BootDir:   filepath.Join(t.TempDir(), "no-such-boot"),
			MountRoot: mntRoot,
		})
		req := httptest.NewRequest(http.MethodGet, "/api/v1/system/flash/backup", nil)
		req.Header.Set("Authorization", "Bearer "+apiTestFlashBackupToken)
		rec := httptest.NewRecorder()
		srvMissing.router.ServeHTTP(rec, req)

		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503; body=%s", rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
			t.Fatalf("Content-Type = %q, want application/json", ct)
		}
		if cd := rec.Header().Get("Content-Disposition"); cd != "" {
			t.Fatalf("Content-Disposition must be empty on 503, got %q", cd)
		}
	})
}

func TestFlashBackupPOSTCreateAndStatusMapping(t *testing.T) {
	bootDir, mntRoot, destDir := setupFlashBackupTestEnv(t)

	t.Run("saves atomic 0600 backup and returns verified metadata", func(t *testing.T) {
		srv := newFlashBackupTestServer(t, domain.Config{
			APIToken: apiTestFlashBackupToken,
		}, controllers.FlashBackupOptions{
			BootDir:   bootDir,
			MountRoot: mntRoot,
		})

		body := `{"destination_dir":` + jsonQuote(destDir) + `,"compression_level":6}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/system/flash/backup", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+apiTestFlashBackupToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.router.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", got)
		}

		var resp dto.FlashBackupResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		wantFilename := "unraid-main-v7-2-0-boot-backup-20260417-190000.zip"
		if resp.Filename != wantFilename {
			t.Fatalf("Filename = %q, want %q", resp.Filename, wantFilename)
		}
		raw, err := os.ReadFile(resp.Path)
		if err != nil {
			t.Fatalf("read saved file %q: %v", resp.Path, err)
		}
		if int64(len(raw)) != resp.SizeBytes {
			t.Fatalf("SizeBytes = %d, file len = %d", resp.SizeBytes, len(raw))
		}
		sum := sha256.Sum256(raw)
		if resp.SHA256 != hex.EncodeToString(sum[:]) {
			t.Fatalf("SHA256 mismatch: got %q, want %q", resp.SHA256, hex.EncodeToString(sum[:]))
		}
	})

	t.Run("strict JSON validation and invalid destination return 400", func(t *testing.T) {
		srv := newFlashBackupTestServer(t, domain.Config{
			APIToken: apiTestFlashBackupToken,
		}, controllers.FlashBackupOptions{
			BootDir:   bootDir,
			MountRoot: mntRoot,
		})

		cases := []struct {
			name string
			body string
		}{
			{name: "empty body", body: ""},
			{name: "unknown field", body: `{"destination_dir":` + jsonQuote(destDir) + `,"unknown":true}`},
			{name: "missing destination_dir", body: `{}`},
			{name: "invalid compression level", body: `{"destination_dir":` + jsonQuote(destDir) + `,"compression_level":11}`},
			{name: "destination outside mnt", body: `{"destination_dir":` + jsonQuote(bootDir) + `}`},
			{name: "destination is mnt root", body: `{"destination_dir":` + jsonQuote(mntRoot) + `}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, "/api/v1/system/flash/backup", strings.NewReader(tc.body))
				req.Header.Set("Authorization", "Bearer "+apiTestFlashBackupToken)
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				srv.router.ServeHTTP(rec, req)
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("case %q: status = %d, want 400; body=%s", tc.name, rec.Code, rec.Body.String())
				}
			})
		}
	})

	t.Run("insufficient storage returns 507", func(t *testing.T) {
		srv := newFlashBackupTestServer(t, domain.Config{
			APIToken: apiTestFlashBackupToken,
		}, controllers.FlashBackupOptions{
			BootDir:   bootDir,
			MountRoot: mntRoot,
			StatfsFn: func(_ string, st *syscall.Statfs_t) error {
				st.Bsize = 1
				st.Bavail = 100 // far below 1.5x boot size
				return nil
			},
		})

		body := `{"destination_dir":` + jsonQuote(destDir) + `}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/system/flash/backup", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+apiTestFlashBackupToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.router.ServeHTTP(rec, req)

		if rec.Code != http.StatusInsufficientStorage {
			t.Fatalf("status = %d, want 507; body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("missing boot dir on POST returns 503", func(t *testing.T) {
		srv := newFlashBackupTestServer(t, domain.Config{
			APIToken: apiTestFlashBackupToken,
		}, controllers.FlashBackupOptions{
			BootDir:   filepath.Join(t.TempDir(), "absent-boot"),
			MountRoot: mntRoot,
		})

		body := `{"destination_dir":` + jsonQuote(destDir) + `}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/system/flash/backup", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+apiTestFlashBackupToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.router.ServeHTTP(rec, req)

		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503; body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("concurrent overlap between GET and POST returns 409", func(t *testing.T) {
		srv := newFlashBackupTestServer(t, domain.Config{
			APIToken: apiTestFlashBackupToken,
		}, controllers.FlashBackupOptions{
			BootDir:   bootDir,
			MountRoot: mntRoot,
		})

		started := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)

		go func() {
			done <- srv.GetFlashBackupController().StreamBackup(context.Background(), io.Discard, 6, func(string) error {
				close(started)
				<-release
				return nil
			})
		}()

		<-started

		// Overlapping GET -> 409
		reqGet := httptest.NewRequest(http.MethodGet, "/api/v1/system/flash/backup", nil)
		reqGet.Header.Set("Authorization", "Bearer "+apiTestFlashBackupToken)
		recGet := httptest.NewRecorder()
		srv.router.ServeHTTP(recGet, reqGet)
		if recGet.Code != http.StatusConflict {
			t.Fatalf("overlapping GET status = %d, want 409; body=%s", recGet.Code, recGet.Body.String())
		}

		// Overlapping POST -> 409
		body := `{"destination_dir":` + jsonQuote(destDir) + `}`
		reqPost := httptest.NewRequest(http.MethodPost, "/api/v1/system/flash/backup", strings.NewReader(body))
		reqPost.Header.Set("Authorization", "Bearer "+apiTestFlashBackupToken)
		reqPost.Header.Set("Content-Type", "application/json")
		recPost := httptest.NewRecorder()
		srv.router.ServeHTTP(recPost, reqPost)
		if recPost.Code != http.StatusConflict {
			t.Fatalf("overlapping POST status = %d, want 409; body=%s", recPost.Code, recPost.Body.String())
		}

		close(release)
		if err := <-done; err != nil {
			t.Fatalf("first backup failed: %v", err)
		}
	})
}

type deadlineTrackingRecorder struct {
	*httptest.ResponseRecorder
	writeDeadlineCalls int
	lastWriteDeadline  time.Time
}

func (d *deadlineTrackingRecorder) SetWriteDeadline(t time.Time) error {
	d.writeDeadlineCalls++
	d.lastWriteDeadline = t
	return nil
}

func TestFlashBackupWriteDeadlineAndGETCancellation(t *testing.T) {
	bootDir, mntRoot, destDir := setupFlashBackupTestEnv(t)

	t.Run("write deadline cleared only after auth, validation, and preflight succeed", func(t *testing.T) {
		srv := newFlashBackupTestServer(t, domain.Config{
			APIToken: apiTestFlashBackupToken,
		}, controllers.FlashBackupOptions{
			BootDir:   bootDir,
			MountRoot: mntRoot,
		})

		// 1. Invalid GET (?level=99 -> 400): deadline MUST NOT be touched.
		rec400 := &deadlineTrackingRecorder{ResponseRecorder: httptest.NewRecorder()}
		req400 := httptest.NewRequest(http.MethodGet, "/api/v1/system/flash/backup?level=99", nil)
		req400.Header.Set("Authorization", "Bearer "+apiTestFlashBackupToken)
		srv.router.ServeHTTP(rec400, req400)
		if rec400.Code != http.StatusBadRequest || rec400.writeDeadlineCalls != 0 {
			t.Fatalf("400 GET: code=%d deadlineCalls=%d, want 400 and 0", rec400.Code, rec400.writeDeadlineCalls)
		}

		// 2. Valid GET (default level 6): sets a finite rolling write deadline (never zero).
		beforeGet := time.Now()
		recGetOK := &deadlineTrackingRecorder{ResponseRecorder: httptest.NewRecorder()}
		reqGetOK := httptest.NewRequest(http.MethodGet, "/api/v1/system/flash/backup", nil)
		reqGetOK.Header.Set("Authorization", "Bearer "+apiTestFlashBackupToken)
		srv.router.ServeHTTP(recGetOK, reqGetOK)
		if recGetOK.Code != http.StatusOK || recGetOK.writeDeadlineCalls < 1 || recGetOK.lastWriteDeadline.IsZero() || !recGetOK.lastWriteDeadline.After(beforeGet) {
			t.Fatalf("200 GET: code=%d deadlineCalls=%d last=%v (before=%v)", recGetOK.Code, recGetOK.writeDeadlineCalls, recGetOK.lastWriteDeadline, beforeGet)
		}
		zr, err := zip.NewReader(bytes.NewReader(recGetOK.Body.Bytes()), int64(recGetOK.Body.Len()))
		if err != nil || len(zr.File) == 0 || zr.File[0].Method != zip.Deflate {
			t.Fatalf("default GET expected Deflate zip, err=%v", err)
		}

		// 3. Invalid POST (destination outside /mnt -> 400): deadline MUST NOT be touched.
		recPost400 := &deadlineTrackingRecorder{ResponseRecorder: httptest.NewRecorder()}
		reqPost400 := httptest.NewRequest(http.MethodPost, "/api/v1/system/flash/backup", strings.NewReader(`{"destination_dir":"/etc"}`))
		reqPost400.Header.Set("Authorization", "Bearer "+apiTestFlashBackupToken)
		reqPost400.Header.Set("Content-Type", "application/json")
		srv.router.ServeHTTP(recPost400, reqPost400)
		if recPost400.Code != http.StatusBadRequest || recPost400.writeDeadlineCalls != 0 {
			t.Fatalf("400 POST: code=%d deadlineCalls=%d, want 400 and 0", recPost400.Code, recPost400.writeDeadlineCalls)
		}

		// 4. Valid POST: deadline cleared after preflight & free-space check.
		recPostOK := &deadlineTrackingRecorder{ResponseRecorder: httptest.NewRecorder()}
		reqPostOK := httptest.NewRequest(http.MethodPost, "/api/v1/system/flash/backup", strings.NewReader(`{"destination_dir":`+jsonQuote(destDir)+`}`))
		reqPostOK.Header.Set("Authorization", "Bearer "+apiTestFlashBackupToken)
		reqPostOK.Header.Set("Content-Type", "application/json")
		srv.router.ServeHTTP(recPostOK, reqPostOK)
		if recPostOK.Code != http.StatusOK || recPostOK.writeDeadlineCalls != 1 || !recPostOK.lastWriteDeadline.IsZero() {
			t.Fatalf("200 POST: code=%d deadlineCalls=%d last=%v", recPostOK.Code, recPostOK.writeDeadlineCalls, recPostOK.lastWriteDeadline)
		}
	})

	t.Run("cancelled GET releases single-flight lock", func(t *testing.T) {
		srv := newFlashBackupTestServer(t, domain.Config{
			APIToken: apiTestFlashBackupToken,
		}, controllers.FlashBackupOptions{
			BootDir:   bootDir,
			MountRoot: mntRoot,
		})

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		reqCancelled := httptest.NewRequest(http.MethodGet, "/api/v1/system/flash/backup", nil).WithContext(ctx)
		reqCancelled.Header.Set("Authorization", "Bearer "+apiTestFlashBackupToken)
		recCancelled := httptest.NewRecorder()
		srv.router.ServeHTTP(recCancelled, reqCancelled)
		if recCancelled.Code == http.StatusOK {
			t.Fatalf("expected non-200 on pre-cancelled GET, got 200")
		}

		// Next request must succeed (lock released).
		reqNext := httptest.NewRequest(http.MethodGet, "/api/v1/system/flash/backup", nil)
		reqNext.Header.Set("Authorization", "Bearer "+apiTestFlashBackupToken)
		recNext := httptest.NewRecorder()
		srv.router.ServeHTTP(recNext, reqNext)
		if recNext.Code != http.StatusOK {
			t.Fatalf("follow-up GET after cancel status = %d, want 200", recNext.Code)
		}
	})

	t.Run("mid-stream error after headers panics with http.ErrAbortHandler and leaves archive invalid", func(t *testing.T) {
		midBoot := t.TempDir()
		for name, content := range map[string][]byte{
			"a_first.bin":  bytes.Repeat([]byte("A"), 64*1024),
			"z_second.bin": bytes.Repeat([]byte("Z"), 64*1024),
		} {
			if err := os.WriteFile(filepath.Join(midBoot, name), content, 0o600); err != nil {
				t.Fatalf("write %s: %v", name, err)
			}
		}

		srv := newFlashBackupTestServer(t, domain.Config{
			APIToken: apiTestFlashBackupToken,
		}, controllers.FlashBackupOptions{
			BootDir:   midBoot,
			MountRoot: mntRoot,
		})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		rec := &cancelOnFirstWriteRecorder{
			ResponseRecorder: httptest.NewRecorder(),
			cancel:           cancel,
		}
		req := httptest.NewRequest(http.MethodGet, "/api/v1/system/flash/backup?level=0", nil).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+apiTestFlashBackupToken)

		var recovered any
		func() {
			defer func() {
				recovered = recover()
			}()
			srv.router.ServeHTTP(rec, req)
		}()

		if recovered != http.ErrAbortHandler {
			t.Fatalf("recovered = %v, want http.ErrAbortHandler", recovered)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (headers already sent)", rec.Code)
		}
		if _, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len())); err == nil {
			t.Fatal("aborted HTTP stream must not contain a finalized valid ZIP")
		}

		// Lock must still be released after abort so a subsequent backup succeeds.
		reqNext := httptest.NewRequest(http.MethodGet, "/api/v1/system/flash/backup?level=0", nil)
		reqNext.Header.Set("Authorization", "Bearer "+apiTestFlashBackupToken)
		recNext := httptest.NewRecorder()
		srv.router.ServeHTTP(recNext, reqNext)
		if recNext.Code != http.StatusOK {
			t.Fatalf("follow-up GET after abort status = %d, want 200", recNext.Code)
		}
	})
}

type cancelOnFirstWriteRecorder struct {
	*httptest.ResponseRecorder
	cancel   context.CancelFunc
	canceled bool
}

func (c *cancelOnFirstWriteRecorder) Write(p []byte) (int, error) {
	n, err := c.ResponseRecorder.Write(p)
	if !c.canceled && len(p) > 0 {
		c.canceled = true
		c.cancel()
	}
	return n, err
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestRollingDeadlineWriter(t *testing.T) {
	base := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	now := base
	var deadlines []time.Time
	var buf bytes.Buffer

	rw := &rollingDeadlineWriter{
		w: &buf,
		setDeadline: func(dl time.Time) error {
			deadlines = append(deadlines, dl)
			return nil
		},
		now:         func() time.Time { return now },
		timeout:     flashBackupChunkWriteTimeout,
		minInterval: flashBackupDeadlineRefreshInterval,
	}

	// First write sets an initial finite deadline.
	if n, err := rw.Write([]byte("chunk-1-")); err != nil || n != 8 {
		t.Fatalf("Write 1 = (%d, %v), want (8, nil)", n, err)
	}
	if len(deadlines) != 1 || !deadlines[0].Equal(base.Add(flashBackupChunkWriteTimeout)) {
		t.Fatalf("deadlines after write 1 = %v, want [%v]", deadlines, base.Add(flashBackupChunkWriteTimeout))
	}

	// Second write within minInterval is throttled (no extra SetWriteDeadline syscall).
	now = base.Add(500 * time.Millisecond)
	if _, err := rw.Write([]byte("chunk-2-")); err != nil {
		t.Fatalf("Write 2 failed: %v", err)
	}
	if len(deadlines) != 1 {
		t.Fatalf("expected throttled write to skip SetWriteDeadline, got %d calls", len(deadlines))
	}

	// Third write after minInterval extends the deadline forward.
	now = base.Add(2 * time.Second)
	if _, err := rw.Write([]byte("chunk-3")); err != nil {
		t.Fatalf("Write 3 failed: %v", err)
	}
	if len(deadlines) != 2 {
		t.Fatalf("expected 2 SetWriteDeadline calls, got %d", len(deadlines))
	}
	if !deadlines[1].Equal(now.Add(flashBackupChunkWriteTimeout)) {
		t.Fatalf("second deadline = %v, want %v", deadlines[1], now.Add(flashBackupChunkWriteTimeout))
	}
	if !deadlines[1].After(deadlines[0]) {
		t.Fatalf("expected deadline to advance: %v <= %v", deadlines[1], deadlines[0])
	}

	for i, dl := range deadlines {
		if dl.IsZero() {
			t.Fatalf("deadline[%d] is zero; rollingDeadlineWriter must never remove write deadline permanently", i)
		}
	}
	if buf.String() != "chunk-1-chunk-2-chunk-3" {
		t.Fatalf("written bytes = %q, want chunk-1-chunk-2-chunk-3", buf.String())
	}
}

func TestServerFlashBackupControllerLazyInitAndSystemInfoWiring(t *testing.T) {
	t.Run("fresh server lazily initializes a single shared controller", func(t *testing.T) {
		srv := NewServer(&domain.Context{
			Config: domain.Config{Version: "test", Port: 8043},
			Hub:    domain.NewEventBus(8),
		})
		t.Cleanup(srv.Stop)

		const workers = 16
		results := make([]*controllers.FlashBackupController, workers)
		var ready sync.WaitGroup
		ready.Add(workers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				ready.Done()
				<-start
				results[idx] = srv.GetFlashBackupController()
			}(i)
		}
		ready.Wait()
		close(start)
		wg.Wait()

		if results[0] == nil {
			t.Fatal("expected lazily initialized FlashBackupController")
		}
		for i := 1; i < workers; i++ {
			if results[i] != results[0] {
				t.Fatalf("worker %d got %p, want %p", i, results[i], results[0])
			}
		}

		// Resetting to nil re-initializes cleanly on next GetFlashBackupController call.
		srv.SetFlashBackupController(nil)
		reinit := srv.GetFlashBackupController()
		if reinit == nil {
			t.Fatal("expected non-nil re-initialized FlashBackupController")
		}
	})

	t.Run("SetFlashBackupController wires cached SystemInfo lookup when unset", func(t *testing.T) {
		bootDir, mntRoot, _ := setupFlashBackupTestEnv(t)
		srv := NewServer(&domain.Context{
			Config: domain.Config{
				Version:  "test",
				Port:     8043,
				APIToken: apiTestFlashBackupToken,
			},
			Hub: domain.NewEventBus(8),
		})
		t.Cleanup(srv.Stop)

		srv.systemCache.Store(&dto.SystemInfo{
			Hostname: "Cached-Tower",
			Version:  "7.3.1",
		})
		fixed := time.Date(2026, 4, 21, 8, 15, 0, 0, time.UTC)
		srv.SetFlashBackupController(controllers.NewFlashBackupController(controllers.FlashBackupOptions{
			BootDir:   bootDir,
			MountRoot: mntRoot,
			Now:       func() time.Time { return fixed },
		}))

		req := httptest.NewRequest(http.MethodGet, "/api/v1/system/flash/backup?level=0", nil)
		req.Header.Set("Authorization", "Bearer "+apiTestFlashBackupToken)
		rec := httptest.NewRecorder()
		srv.router.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		wantDisp := `attachment; filename="cached-tower-v7-3-1-boot-backup-20260421-081500.zip"`
		if got := rec.Header().Get("Content-Disposition"); got != wantDisp {
			t.Fatalf("Content-Disposition = %q, want %q", got, wantDisp)
		}
	})
}

func TestRespondFlashBackupErrorFallbacks(t *testing.T) {
	bootDir, mntRoot, destDir := setupFlashBackupTestEnv(t)

	t.Run("statfs failure maps to 500 Internal Server Error", func(t *testing.T) {
		srv := newFlashBackupTestServer(t, domain.Config{
			APIToken: apiTestFlashBackupToken,
		}, controllers.FlashBackupOptions{
			BootDir:   bootDir,
			MountRoot: mntRoot,
			StatfsFn: func(_ string, _ *syscall.Statfs_t) error {
				return errors.New("statfs I/O failure")
			},
		})

		body := `{"destination_dir":` + jsonQuote(destDir) + `}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/system/flash/backup", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+apiTestFlashBackupToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.router.ServeHTTP(rec, req)

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500; body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "Internal flash backup error") {
			t.Fatalf("body = %q, want Internal flash backup error", rec.Body.String())
		}
	})

	t.Run("canceled and deadline-exceeded contexts map to 408 Request Timeout", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{name: "canceled", err: context.Canceled},
			{name: "deadline exceeded", err: context.DeadlineExceeded},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				respondFlashBackupError(rec, tc.err)
				if rec.Code != http.StatusRequestTimeout {
					t.Fatalf("status = %d, want 408; body=%s", rec.Code, rec.Body.String())
				}
			})
		}
	})
}
