package controllers

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func startUnixDockerSizeServer(t *testing.T, logPaths map[string]string) string {
	t.Helper()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/_ping" || strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("API-Version", "1.56")
		case strings.Contains(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/json"):
			trimmed := strings.TrimSuffix(r.URL.Path, "/json")
			ref := trimmed[strings.LastIndex(trimmed, "/")+1:]
			logPath, ok := logPaths[ref]
			if !ok {
				http.Error(w, `{"message":"No such container"}`, http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			payload, _ := json.Marshal(map[string]any{
				"Id":         "abcdef1234567890abcdef1234567890", // pragma: allowlist secret
				"Name":       "/" + ref,
				"Image":      "sha256:image1",
				"LogPath":    logPath,
				"SizeRw":     1024,
				"SizeRootFs": 20480,
			})
			_, _ = w.Write(payload)
		case strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"sha256:image1","Size":4096}`))
		default:
			http.NotFound(w, r)
		}
	})

	socketDir, err := os.MkdirTemp("", "uma-logsize-")
	if err != nil {
		t.Fatalf("create socket dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })

	socket := filepath.Join(socketDir, "docker.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen unix socket: %v", err)
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(func() { _ = srv.Close() })
	return "unix://" + socket
}

func TestGetContainerSizeSumsLogsOnLocalUnixSocket(t *testing.T) {
	base := t.TempDir()

	// 1. Primary + rotated siblings + unrelated files + symlink/dir siblings.
	rotatedDir := filepath.Join(base, "rotated")
	if err := os.MkdirAll(rotatedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	primaryLog := filepath.Join(rotatedDir, "cid1-json.log")
	writeBytes := func(p string, n int) {
		t.Helper()
		if err := os.WriteFile(p, make([]byte, n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeBytes(primaryLog, 120)
	writeBytes(primaryLog+".1", 250)
	writeBytes(primaryLog+".2.gz", 80)
	writeBytes(filepath.Join(rotatedDir, "config.v2.json"), 500)
	writeBytes(filepath.Join(rotatedDir, "other-json.log"), 700)
	outside := filepath.Join(base, "outside.log")
	writeBytes(outside, 9999)
	if err := os.Symlink(outside, primaryLog+".3"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(primaryLog+".dir", 0o755); err != nil {
		t.Fatal(err)
	}

	// 2. Empty existing primary log file -> 0 bytes (non-nil pointer).
	emptyLog := filepath.Join(base, "empty-json.log")
	writeBytes(emptyLog, 0)

	// 3. Symlink primary log file -> nil (omitted).
	symlinkLog := filepath.Join(base, "symlink-json.log")
	if err := os.Symlink(outside, symlinkLog); err != nil {
		t.Fatal(err)
	}

	host := startUnixDockerSizeServer(t, map[string]string{
		"rotated":  primaryLog,
		"empty":    emptyLog,
		"missing":  filepath.Join(base, "does-not-exist.log"),
		"nolog":    "",
		"symlink":  symlinkLog,
		"relative": "relative/cid-json.log",
	})
	t.Setenv("DOCKER_HOST", host)

	dc := NewDockerController()
	defer func() { _ = dc.Close() }()

	// Rotated sum: 120 + 250 + 80 = 450 (ignores unrelated files, symlink, and dir).
	got, err := dc.GetContainerSize("rotated")
	if err != nil {
		t.Fatalf("GetContainerSize(rotated) error = %v", err)
	}
	if got.SizeLog == nil || *got.SizeLog != 450 {
		t.Fatalf("rotated SizeLog = %v, want 450", got.SizeLog)
	}

	// Empty existing file reports 0 explicitly in JSON.
	emptyGot, err := dc.GetContainerSize("empty")
	if err != nil {
		t.Fatalf("GetContainerSize(empty) error = %v", err)
	}
	if emptyGot.SizeLog == nil || *emptyGot.SizeLog != 0 {
		t.Fatalf("empty SizeLog = %v, want 0", emptyGot.SizeLog)
	}
	emptyJSON, err := json.Marshal(emptyGot)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(emptyJSON), `"size_log_bytes":0`) {
		t.Errorf("empty log JSON did not include size_log_bytes:0: %s", emptyJSON)
	}

	// Missing, empty LogPath, symlink primary, and relative LogPath omit size_log_bytes.
	for _, ref := range []string{"missing", "nolog", "symlink", "relative"} {
		res, err := dc.GetContainerSize(ref)
		if err != nil {
			t.Fatalf("GetContainerSize(%s) error = %v", ref, err)
		}
		if res.SizeLog != nil {
			t.Errorf("%s SizeLog = %d, want nil", ref, *res.SizeLog)
		}
		raw, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "size_log_bytes") {
			t.Errorf("%s JSON unexpectedly included size_log_bytes: %s", ref, raw)
		}
	}
}

func TestGetContainerSizeOmitsLogsOnNonLocalSocket(t *testing.T) {
	base := t.TempDir()
	logPath := filepath.Join(base, "cid-json.log")
	if err := os.WriteFile(logPath, make([]byte, 512), 0o600); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("API-Version", "1.56")
		case strings.Contains(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"Id":"abcdef1234567890","Name":"/remote","Image":"sha256:img","LogPath":%q,"SizeRw":100,"SizeRootFs":2000}`, logPath)
		case strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"sha256:img","Size":1000}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", srv.URL)

	dc := NewDockerController()
	defer func() { _ = dc.Close() }()

	got, err := dc.GetContainerSize("remote")
	if err != nil {
		t.Fatalf("GetContainerSize(remote) error = %v", err)
	}
	if got.SizeLog != nil {
		t.Fatalf("non-local socket SizeLog = %d, want nil", *got.SizeLog)
	}
}

func TestIsLocalDockerDaemon(t *testing.T) {
	cases := []struct {
		host string
		want bool
	}{
		{"", true},
		{"unix:///var/run/docker.sock", true},
		{"UNIX:///tmp/docker.sock", true},
		{"tcp://192.168.1.10:2375", false},
		{"http://127.0.0.1:2375", false},
		{"https://192.168.1.10:2376", false},
		{"ssh://root@unraid.local", false},
	}
	for _, tc := range cases {
		if got := isLocalDockerDaemon(tc.host); got != tc.want {
			t.Errorf("isLocalDockerDaemon(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}

func TestContainerLogSizeBytesEdgeCases(t *testing.T) {
	// Root path, empty, null byte, and relative paths all return nil.
	for _, bad := range []string{"", "/", "/tmp/bad\x00.log", "relative.log"} {
		if got := containerLogSizeBytes(bad); got != nil {
			t.Errorf("containerLogSizeBytes(%q) = %d, want nil", bad, *got)
		}
	}

	// Zero-byte rotated sibling is skipped cleanly while primary size is preserved.
	dir := t.TempDir()
	primary := filepath.Join(dir, "cid-json.log")
	if err := os.WriteFile(primary, make([]byte, 64), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(primary+".1", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got := containerLogSizeBytes(primary)
	if got == nil || *got != 64 {
		t.Fatalf("containerLogSizeBytes with empty sibling = %v, want 64", got)
	}

	// Execute-only parent dir allows Lstat on primary while ReadDir fails -> returns primary size.
	unreadableDir := filepath.Join(dir, "exec-only")
	if err := os.Mkdir(unreadableDir, 0o700); err != nil {
		t.Fatal(err)
	}
	primaryOnly := filepath.Join(unreadableDir, "app-json.log")
	if err := os.WriteFile(primaryOnly, make([]byte, 128), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(unreadableDir, 0o100); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadableDir, 0o700) })

	// When running as non-root, ReadDir returns EACCES and containerLogSizeBytes still returns 128.
	gotPrimary := containerLogSizeBytes(primaryOnly)
	if gotPrimary == nil || *gotPrimary != 128 {
		t.Fatalf("containerLogSizeBytes in exec-only dir = %v, want 128", gotPrimary)
	}
}
