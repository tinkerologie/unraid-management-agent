package lib

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMdcmdWrite_ProcNotAvailable(t *testing.T) {
	// Point to a non-existent path
	original := ProcMdcmd
	ProcMdcmd = "/tmp/nonexistent_proc_mdcmd"
	defer func() { ProcMdcmd = original }()

	err := MdcmdWrite("start")
	if err == nil {
		t.Fatal("expected error when /proc/mdcmd is not available")
	}
	if !contains(err.Error(), "failed to open") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestMdcmdWrite_Success(t *testing.T) {
	// Create temp file to simulate /proc/mdcmd
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "mdcmd")
	if err := os.WriteFile(tmpFile, nil, 0666); err != nil {
		t.Fatal(err)
	}

	original := ProcMdcmd
	ProcMdcmd = tmpFile
	defer func() { ProcMdcmd = original }()

	err := MdcmdWrite("start")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify the command was written
	data, err := os.ReadFile(tmpFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "start\n" {
		t.Errorf("expected 'start\\n', got %q", string(data))
	}
}

func TestMdcmdWrite_MultipleArgs(t *testing.T) {
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "mdcmd")
	if err := os.WriteFile(tmpFile, nil, 0666); err != nil {
		t.Fatal(err)
	}

	original := ProcMdcmd
	ProcMdcmd = tmpFile
	defer func() { ProcMdcmd = original }()

	err := MdcmdWrite("check", "NOCORRECT")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	data, err := os.ReadFile(tmpFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "check NOCORRECT\n" {
		t.Errorf("expected 'check NOCORRECT\\n', got %q", string(data))
	}
}

func TestMdcmdWrite_SpindownDisk(t *testing.T) {
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "mdcmd")
	if err := os.WriteFile(tmpFile, nil, 0666); err != nil {
		t.Fatal(err)
	}

	original := ProcMdcmd
	ProcMdcmd = tmpFile
	defer func() { ProcMdcmd = original }()

	err := MdcmdWrite("spindown", "disk1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	data, err := os.ReadFile(tmpFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "spindown disk1\n" {
		t.Errorf("expected 'spindown disk1\\n', got %q", string(data))
	}
}

func TestReadCSRFToken_FileNotFound(t *testing.T) {
	original := VarIniPath
	VarIniPath = "/tmp/nonexistent_var_ini"
	defer func() { VarIniPath = original }()

	_, err := readCSRFToken()
	if err == nil {
		t.Fatal("expected error when var.ini not found")
	}
}

func TestReadCSRFToken_TokenNotInFile(t *testing.T) {
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "var.ini")
	if err := os.WriteFile(tmpFile, []byte("key=value\n"), 0644); err != nil {
		t.Fatal(err)
	}

	original := VarIniPath
	VarIniPath = tmpFile
	defer func() { VarIniPath = original }()

	_, err := readCSRFToken()
	if err == nil {
		t.Fatal("expected error when csrf_token not found")
	}
	if !contains(err.Error(), "csrf_token not found") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestReadCSRFToken_Success(t *testing.T) {
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "var.ini")
	content := `mdState="STARTED"
csrf_token="ABC123DEF456"
mdNumDisks="5"
`
	if err := os.WriteFile(tmpFile, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	original := VarIniPath
	VarIniPath = tmpFile
	defer func() { VarIniPath = original }()

	token, err := readCSRFToken()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if token != "ABC123DEF456" {
		t.Errorf("expected 'ABC123DEF456', got %q", token)
	}
}

func TestIsEmhttpdAvailable_NotExists(t *testing.T) {
	original := EmhttpdSocket
	EmhttpdSocket = "/tmp/nonexistent_socket"
	defer func() { EmhttpdSocket = original }()

	if IsEmhttpdAvailable() {
		t.Error("expected false when socket doesn't exist")
	}
}

func TestIsProcMdcmdAvailable_NotExists(t *testing.T) {
	original := ProcMdcmd
	ProcMdcmd = "/tmp/nonexistent_proc_mdcmd"
	defer func() { ProcMdcmd = original }()

	if IsProcMdcmdAvailable() {
		t.Error("expected false when /proc/mdcmd doesn't exist")
	}
}

func TestIsProcMdcmdAvailable_Exists(t *testing.T) {
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "mdcmd")
	if err := os.WriteFile(tmpFile, nil, 0666); err != nil {
		t.Fatal(err)
	}

	original := ProcMdcmd
	ProcMdcmd = tmpFile
	defer func() { ProcMdcmd = original }()

	if !IsProcMdcmdAvailable() {
		t.Error("expected true when file exists")
	}
}

func TestEmhttpdRequest_NoSocket(t *testing.T) {
	// Set up valid CSRF token
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "var.ini")
	if err := os.WriteFile(tmpFile, []byte(`csrf_token="TESTTOKEN"`), 0644); err != nil {
		t.Fatal(err)
	}
	original := VarIniPath
	VarIniPath = tmpFile
	defer func() { VarIniPath = original }()

	// Socket won't exist — expect connection error
	err := EmhttpdRequest(map[string]string{"cmdStatus": "Get"})
	if err == nil {
		t.Fatal("expected error when socket not available")
	}
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > 0 && containsSubstr(s, substr))
}

func containsSubstr(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

func startFakeEmhttpdServer(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	sockDir, err := os.MkdirTemp("/tmp", "uma-emhttpd-*")
	if err != nil {
		t.Fatalf("create socket temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	sockPath := filepath.Join(sockDir, "emhttpd.socket")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sockPath, err)
	}

	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = ln.Close()
	})
	return sockPath
}

func writeTestVarIni(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "var.ini")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write var.ini: %v", err)
	}
	return path
}

func TestEmhttpdClient_PostUpdate_Success(t *testing.T) {
	var (
		gotMethod      string
		gotPath        string
		gotContentType string
		gotForm        url.Values
	)

	sockPath := startFakeEmhttpdServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotContentType = r.Header.Get("Content-Type")
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		gotForm, err = url.ParseQuery(string(body))
		if err != nil {
			t.Errorf("parse form body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("  \r\n  ")) // whitespace-only body is empty when trimmed
	})
	varIniPath := writeTestVarIni(t, "mdState=\"STARTED\"\ncsrf_token=\"SECRET_CSRF_TOKEN_123\"\n")

	client := NewEmhttpdClient(sockPath, varIniPath)
	input := url.Values{
		"setDateTime": {"apply"},
		"timeZone":    {"America/New_York"},
		"USE_NTP":     {"yes"},
	}

	if err := client.PostUpdate(context.Background(), input); err != nil {
		t.Fatalf("PostUpdate returned error: %v", err)
	}

	if gotMethod != http.MethodPost {
		t.Errorf("method = %q, want POST", gotMethod)
	}
	if gotPath != "/update" {
		t.Errorf("path = %q, want /update", gotPath)
	}
	if !strings.HasPrefix(gotContentType, "application/x-www-form-urlencoded") {
		t.Errorf("Content-Type = %q, want application/x-www-form-urlencoded", gotContentType)
	}
	if gotForm.Get("csrf_token") != "SECRET_CSRF_TOKEN_123" {
		t.Errorf("csrf_token = %q, want SECRET_CSRF_TOKEN_123", gotForm.Get("csrf_token"))
	}
	if gotForm.Get("setDateTime") != "apply" || gotForm.Get("timeZone") != "America/New_York" || gotForm.Get("USE_NTP") != "yes" {
		t.Errorf("unexpected form values: %v", gotForm)
	}
	// Ensure caller's url.Values was not mutated with csrf_token.
	if input.Has("csrf_token") {
		t.Errorf("PostUpdate mutated caller url.Values with csrf_token")
	}
}

func TestEmhttpdClient_PostUpdate_ErrorResponses(t *testing.T) {
	t.Run("non-empty body on 200 returns EmhttpdError with redacted csrf_token", func(t *testing.T) {
		sockPath := startFakeEmhttpdServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("Invalid parameter csrf=TOPSECRETTOKEN999\n"))
		})
		varIniPath := writeTestVarIni(t, "csrf_token=\"TOPSECRETTOKEN999\"\n")

		client := NewEmhttpdClient(sockPath, varIniPath)
		err := client.PostUpdate(context.Background(), url.Values{"setDateTime": {"apply"}})
		if err == nil {
			t.Fatal("expected error for non-empty response body")
		}
		var emErr *EmhttpdError
		if !errors.As(err, &emErr) {
			t.Fatalf("expected *EmhttpdError, got %T: %v", err, err)
		}
		if emErr.StatusCode != http.StatusOK {
			t.Errorf("StatusCode = %d, want 200", emErr.StatusCode)
		}
		if strings.Contains(err.Error(), "TOPSECRETTOKEN999") || strings.Contains(emErr.Body, "TOPSECRETTOKEN999") {
			t.Errorf("error leaked csrf_token: %q", err.Error())
		}
		if !strings.Contains(emErr.Body, "Invalid parameter") {
			t.Errorf("Body = %q, want to contain 'Invalid parameter'", emErr.Body)
		}
	})

	t.Run("non-2xx status returns EmhttpdError", func(t *testing.T) {
		sockPath := startFakeEmhttpdServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		})
		varIniPath := writeTestVarIni(t, "csrf_token=\"TOKEN123\"\n")

		client := NewEmhttpdClient(sockPath, varIniPath)
		err := client.PostUpdate(context.Background(), url.Values{"setDateTime": {"apply"}})
		if err == nil {
			t.Fatal("expected error for 500 response")
		}
		var emErr *EmhttpdError
		if !errors.As(err, &emErr) {
			t.Fatalf("expected *EmhttpdError, got %T: %v", err, err)
		}
		if emErr.StatusCode != http.StatusInternalServerError {
			t.Errorf("StatusCode = %d, want 500", emErr.StatusCode)
		}
	})

	t.Run("302 redirect to empty 200 path returns EmhttpdError without following redirect", func(t *testing.T) {
		redirectTargetHits := 0
		sockPath := startFakeEmhttpdServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/redirected" {
				redirectTargetHits++
				w.WriteHeader(http.StatusOK)
				return
			}
			w.Header().Set("Location", "/redirected")
			w.WriteHeader(http.StatusFound)
		})
		varIniPath := writeTestVarIni(t, "csrf_token=\"TOKEN123\"\n")

		client := NewEmhttpdClient(sockPath, varIniPath)
		err := client.PostUpdate(context.Background(), url.Values{"setDateTime": {"apply"}})
		if err == nil {
			t.Fatal("expected *EmhttpdError for 302 redirect, got nil")
		}
		var emErr *EmhttpdError
		if !errors.As(err, &emErr) {
			t.Fatalf("expected *EmhttpdError, got %T: %v", err, err)
		}
		if emErr.StatusCode != http.StatusFound {
			t.Errorf("StatusCode = %d, want 302", emErr.StatusCode)
		}
		if redirectTargetHits != 0 {
			t.Errorf("redirect target was followed %d times, want 0", redirectTargetHits)
		}
	})

	t.Run("large response body is bounded", func(t *testing.T) {
		sockPath := startFakeEmhttpdServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(strings.Repeat("x", 128*1024)))
		})
		varIniPath := writeTestVarIni(t, "csrf_token=\"TOKEN123\"\n")

		client := NewEmhttpdClient(sockPath, varIniPath)
		err := client.PostUpdate(context.Background(), url.Values{"setDateTime": {"apply"}})
		var emErr *EmhttpdError
		if !errors.As(err, &emErr) {
			t.Fatalf("expected *EmhttpdError, got %T: %v", err, err)
		}
		if len(emErr.Body) > maxEmhttpdResponseBytes {
			t.Errorf("Body length %d exceeded cap %d", len(emErr.Body), maxEmhttpdResponseBytes)
		}
	})
}

func TestEmhttpdClient_PostUpdate_UnavailableAndDisconnected(t *testing.T) {
	t.Run("missing socket returns ErrEmhttpdUnavailable", func(t *testing.T) {
		varIniPath := writeTestVarIni(t, "csrf_token=\"TOKEN123\"\n")
		client := NewEmhttpdClient(filepath.Join(t.TempDir(), "missing.socket"), varIniPath)
		err := client.PostUpdate(context.Background(), url.Values{"setDateTime": {"apply"}})
		if !errors.Is(err, ErrEmhttpdUnavailable) {
			t.Fatalf("err = %v, want ErrEmhttpdUnavailable", err)
		}
	})

	t.Run("regular file instead of socket returns ErrEmhttpdUnavailable", func(t *testing.T) {
		notASock := filepath.Join(t.TempDir(), "not-a-socket")
		if err := os.WriteFile(notASock, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		varIniPath := writeTestVarIni(t, "csrf_token=\"TOKEN123\"\n")
		client := NewEmhttpdClient(notASock, varIniPath)
		err := client.PostUpdate(context.Background(), url.Values{"setDateTime": {"apply"}})
		if !errors.Is(err, ErrEmhttpdUnavailable) {
			t.Fatalf("err = %v, want ErrEmhttpdUnavailable", err)
		}
	})

	t.Run("missing var.ini returns ErrEmhttpdUnavailable", func(t *testing.T) {
		sockPath := startFakeEmhttpdServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		client := NewEmhttpdClient(sockPath, filepath.Join(t.TempDir(), "missing-var.ini"))
		err := client.PostUpdate(context.Background(), url.Values{"setDateTime": {"apply"}})
		if !errors.Is(err, ErrEmhttpdUnavailable) {
			t.Fatalf("err = %v, want ErrEmhttpdUnavailable", err)
		}
	})

	t.Run("missing csrf_token returns ErrEmhttpdUnavailable", func(t *testing.T) {
		sockPath := startFakeEmhttpdServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		varIniPath := writeTestVarIni(t, "mdState=\"STARTED\"\n")
		client := NewEmhttpdClient(sockPath, varIniPath)
		err := client.PostUpdate(context.Background(), url.Values{"setDateTime": {"apply"}})
		if !errors.Is(err, ErrEmhttpdUnavailable) {
			t.Fatalf("err = %v, want ErrEmhttpdUnavailable", err)
		}
	})

	t.Run("mid-request socket disconnect returns ErrEmhttpdDisconnected", func(t *testing.T) {
		sockPath := startFakeEmhttpdServer(t, func(w http.ResponseWriter, _ *http.Request) {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Errorf("ResponseWriter does not support Hijacker")
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_ = conn.Close()
		})
		varIniPath := writeTestVarIni(t, "csrf_token=\"TOKEN123\"\n")
		client := NewEmhttpdClient(sockPath, varIniPath)
		err := client.PostUpdate(context.Background(), url.Values{"changePorts": {"Apply"}})
		if !errors.Is(err, ErrEmhttpdDisconnected) {
			t.Fatalf("err = %v, want ErrEmhttpdDisconnected", err)
		}
		if errors.Is(err, ErrEmhttpdUnavailable) {
			t.Errorf("mid-request disconnect must not wrap ErrEmhttpdUnavailable")
		}
	})

	t.Run("package-level EmhttpdPostUpdate uses package socket and var.ini", func(t *testing.T) {
		var gotApply string
		sockPath := startFakeEmhttpdServer(t, func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			gotApply = r.FormValue("setDateTime")
			w.WriteHeader(http.StatusOK)
		})
		varIniPath := writeTestVarIni(t, "csrf_token=\"PKGTOKEN\"\n")

		origSock, origVar := EmhttpdSocket, VarIniPath
		EmhttpdSocket, VarIniPath = sockPath, varIniPath
		defer func() { EmhttpdSocket, VarIniPath = origSock, origVar }()

		if err := EmhttpdPostUpdate(context.Background(), url.Values{"setDateTime": {"apply"}}); err != nil {
			t.Fatalf("EmhttpdPostUpdate failed: %v", err)
		}
		if gotApply != "apply" {
			t.Errorf("setDateTime = %q, want apply", gotApply)
		}
	})
}
