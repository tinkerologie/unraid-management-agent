package controllers

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

const fullManagementAccessVarIni = `csrf_token="SSH_CSRF_TOKEN_123"
START_PAGE="Dashboard"
USE_SSL="no"
PORT="80"
PORTSSL="443"
USE_TELNET="no"
PORTTELNET="23"
USE_UPNP="yes"
LOCAL_TLD="lan"
USE_SSH="yes"
PORTSSH="22"
timeZone="UTC"
USE_NTP="yes"
NTP_SERVER1="pool.ntp.org"
`

type sshFakeEmhttpdHarness struct {
	sockPath         string
	varIniPath       string
	identCfgPath     string
	timezonesKeyPath string

	mu            sync.Mutex
	receivedForms []url.Values
	applyDelay    time.Duration
	responseCode  int
	responseBody  string
	dropConn      bool
	writeOnDrop   bool
	skipVarWrite  bool
	onRequest     func(form url.Values)
}

func newSSHFakeEmhttpdHarness(t *testing.T, varIni, identCfg string) *sshFakeEmhttpdHarness {
	t.Helper()
	dir := t.TempDir()
	h := &sshFakeEmhttpdHarness{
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
	tzTable := "UTC|(UTC+00:00) UTC\nAmerica/New_York|(UTC-05:00) Eastern Time\n"
	if err := os.WriteFile(h.timezonesKeyPath, []byte(tzTable), 0o600); err != nil {
		t.Fatalf("write timezones.key: %v", err)
	}

	sockDir, err := os.MkdirTemp("/tmp", "uma-ssh-ctrl-*")
	if err != nil {
		t.Fatalf("create sock dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	h.sockPath = filepath.Join(sockDir, "emhttpd.socket")

	ln, err := net.Listen("unix", h.sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}

	srv := &http.Server{
		Handler:           http.HandlerFunc(h.handleHTTP),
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

func (h *sshFakeEmhttpdHarness) handleHTTP(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("bad form"))
		return
	}
	cloned := make(url.Values, len(r.PostForm))
	for k, v := range r.PostForm {
		cloned[k] = append([]string(nil), v...)
	}

	h.mu.Lock()
	h.receivedForms = append(h.receivedForms, cloned)
	drop := h.dropConn
	writeOnDrop := h.writeOnDrop
	delay := h.applyDelay
	code := h.responseCode
	body := h.responseBody
	skipWrite := h.skipVarWrite
	onReq := h.onRequest
	h.mu.Unlock()

	if onReq != nil {
		onReq(cloned)
	}

	applyUpdate := func() {
		existing, _ := parseKeyValueFile(h.varIniPath)
		if existing == nil {
			existing = make(map[string]string)
		}
		if cloned.Get("changePorts") == "Apply" {
			for _, key := range []string{
				"START_PAGE", "USE_SSL", "PORT", "PORTSSL",
				"USE_TELNET", "PORTTELNET", "USE_UPNP", "LOCAL_TLD",
				"USE_SSH", "PORTSSH",
			} {
				existing[key] = cloned.Get(key)
			}
		}
		if cloned.Get("setDateTime") == "apply" {
			for _, key := range []string{
				"timeZone", "USE_NTP",
				"NTP_SERVER1", "NTP_SERVER2", "NTP_SERVER3", "NTP_SERVER4",
			} {
				existing[key] = cloned.Get(key)
			}
		}
		var b strings.Builder
		for k, v := range existing {
			fmt.Fprintf(&b, "%s=%q\n", k, v)
		}
		_ = os.WriteFile(h.varIniPath, []byte(b.String()), 0o600)
	}

	if drop {
		if writeOnDrop && !skipWrite {
			if delay > 0 {
				go func() {
					time.Sleep(delay)
					applyUpdate()
				}()
			} else {
				applyUpdate()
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
				applyUpdate()
			}()
		} else {
			applyUpdate()
		}
	}

	w.WriteHeader(code)
	if body != "" {
		_, _ = w.Write([]byte(body))
	}
}

func (h *sshFakeEmhttpdHarness) formCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.receivedForms)
}

func (h *sshFakeEmhttpdHarness) lastForm() url.Values {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.receivedForms) == 0 {
		return nil
	}
	return h.receivedForms[len(h.receivedForms)-1]
}

func boolPtr(v bool) *bool { return &v }
func intPtr(v int) *int    { return &v }

func TestSystemSettingsController_GetSSHSettings(t *testing.T) {
	fixedNow := time.Date(2026, 4, 12, 14, 0, 0, 0, time.UTC)

	t.Run("reads runtime var.ini with sshd process status", func(t *testing.T) {
		varIni := "USE_SSH=\"yes\"\nPORTSSH=\"2222\"\n"
		identCfg := "USE_SSH=\"no\"\nPORTSSH=\"22\"\n"
		h := newSSHFakeEmhttpdHarness(t, varIni, identCfg)

		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			SSHPortTaken:     func(int) bool { return false },
			VarIniPath:       h.varIniPath,
			IdentCfgPath:     h.identCfgPath,
			Now:              func() time.Time { return fixedNow },
			ListProcessNames: func() map[string]struct{} { return map[string]struct{}{"sshd": {}} },
		})

		got, err := ctrl.GetSSHSettings(context.Background())
		if err != nil {
			t.Fatalf("GetSSHSettings error: %v", err)
		}
		if !got.Enabled || !got.Running || got.Port != 2222 {
			t.Errorf("got %+v, want enabled=true running=true port=2222", got)
		}
		if !got.Timestamp.Equal(fixedNow) {
			t.Errorf("Timestamp = %v, want %v", got.Timestamp, fixedNow)
		}
	})

	t.Run("falls back to ident.cfg and defaults port to 22 when unset", func(t *testing.T) {
		identCfg := "USE_SSH=\"yes\"\r\nPORTSSH=\"\"\r\n"
		h := newSSHFakeEmhttpdHarness(t, "", identCfg)

		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			SSHPortTaken:     func(int) bool { return false },
			VarIniPath:       filepath.Join(t.TempDir(), "missing-var.ini"),
			IdentCfgPath:     h.identCfgPath,
			Now:              func() time.Time { return fixedNow },
			ListProcessNames: func() map[string]struct{} { return map[string]struct{}{} },
		})

		got, err := ctrl.GetSSHSettings(context.Background())
		if err != nil {
			t.Fatalf("GetSSHSettings error: %v", err)
		}
		if !got.Enabled || got.Running || got.Port != 22 {
			t.Errorf("got %+v, want enabled=true running=false port=22", got)
		}
	})

	t.Run("returns ErrUnavailable when both var.ini and ident.cfg are unreadable", func(t *testing.T) {
		dir := t.TempDir()
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			SSHPortTaken: func(int) bool { return false },
			VarIniPath:   filepath.Join(dir, "missing-var.ini"),
			IdentCfgPath: filepath.Join(dir, "missing-ident.cfg"),
		})

		_, err := ctrl.GetSSHSettings(context.Background())
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
	})
}

func TestSystemSettingsController_UpdateSSHSettings_Validation(t *testing.T) {
	h := newSSHFakeEmhttpdHarness(t, fullManagementAccessVarIni, "")
	ctrl := NewSystemSettingsController(SystemSettingsOptions{
		SSHPortTaken:      func(int) bool { return false },
		VarIniPath:        h.varIniPath,
		EmhttpdSocketPath: h.sockPath,
		AgentPort:         8043,
		PollInterval:      5 * time.Millisecond,
		PollTimeout:       200 * time.Millisecond,
	})

	cases := []struct {
		name string
		req  *dto.SSHSettingsUpdateRequest
	}{
		{"nil request", nil},
		{"empty request", &dto.SSHSettingsUpdateRequest{}},
		{"port zero", &dto.SSHSettingsUpdateRequest{Port: intPtr(0)}},
		{"negative port", &dto.SSHSettingsUpdateRequest{Port: intPtr(-22)}},
		{"port above 65535", &dto.SSHSettingsUpdateRequest{Port: intPtr(65536)}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ctrl.UpdateSSHSettings(context.Background(), tc.req)
			if !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("err = %v, want ErrInvalidRequest", err)
			}
			if h.formCount() != 0 {
				t.Fatalf("emhttpd received %d requests, want 0", h.formCount())
			}
		})
	}
}

func TestSystemSettingsController_UpdateSSHSettings_FailClosedPreflight(t *testing.T) {
	t.Run("unreadable var.ini fails closed with ErrUnavailable", func(t *testing.T) {
		h := newSSHFakeEmhttpdHarness(t, fullManagementAccessVarIni, "")
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			SSHPortTaken:      func(int) bool { return false },
			VarIniPath:        filepath.Join(t.TempDir(), "missing-var.ini"),
			EmhttpdSocketPath: h.sockPath,
		})

		_, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Enabled: boolPtr(true)})
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
		if h.formCount() != 0 {
			t.Fatalf("emhttpd received %d requests, want 0", h.formCount())
		}
	})

	requiredKeys := []string{
		"START_PAGE",
		"USE_SSL",
		"PORT",
		"PORTSSL",
		"USE_TELNET",
		"PORTTELNET",
		"USE_UPNP",
		"LOCAL_TLD",
	}

	for _, missingKey := range requiredKeys {
		t.Run("missing "+missingKey+" fails closed with ErrUnavailable", func(t *testing.T) {
			var filtered strings.Builder
			for line := range strings.SplitSeq(fullManagementAccessVarIni, "\n") {
				if strings.HasPrefix(line, missingKey+"=") {
					continue
				}
				if line != "" {
					filtered.WriteString(line + "\n")
				}
			}
			h := newSSHFakeEmhttpdHarness(t, filtered.String(), "")
			ctrl := NewSystemSettingsController(SystemSettingsOptions{
				SSHPortTaken:      func(int) bool { return false },
				VarIniPath:        h.varIniPath,
				EmhttpdSocketPath: h.sockPath,
			})

			_, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Port: intPtr(2222)})
			if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("missing %s: err = %v, want ErrUnavailable", missingKey, err)
			}
			if h.formCount() != 0 {
				t.Fatalf("missing %s: emhttpd received %d requests, want 0", missingKey, h.formCount())
			}
		})
	}

	t.Run("empty or invalid non-LOCAL_TLD baseline fields fail closed with ErrUnavailable", func(t *testing.T) {
		badMutations := []struct {
			name string
			old  string
			new  string
		}{
			{"empty START_PAGE", `START_PAGE="Dashboard"`, `START_PAGE=""`},
			{"empty USE_SSL", `USE_SSL="no"`, `USE_SSL=""`},
			{"invalid PORT", `PORT="80"`, `PORT="abc"`},
			{"out-of-range PORTSSL", `PORTSSL="443"`, `PORTSSL="70000"`},
			{"invalid PORTTELNET", `PORTTELNET="23"`, `PORTTELNET="0"`},
			{"empty USE_TELNET", `USE_TELNET="no"`, `USE_TELNET=""`},
			{"empty USE_UPNP", `USE_UPNP="yes"`, `USE_UPNP=""`},
		}

		for _, bm := range badMutations {
			t.Run(bm.name, func(t *testing.T) {
				mutated := strings.Replace(fullManagementAccessVarIni, bm.old, bm.new, 1)
				h := newSSHFakeEmhttpdHarness(t, mutated, "")
				ctrl := NewSystemSettingsController(SystemSettingsOptions{
					SSHPortTaken:      func(int) bool { return false },
					VarIniPath:        h.varIniPath,
					EmhttpdSocketPath: h.sockPath,
				})
				_, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Port: intPtr(2222)})
				if !errors.Is(err, ErrUnavailable) {
					t.Fatalf("%s: err = %v, want ErrUnavailable", bm.name, err)
				}
				if h.formCount() != 0 {
					t.Fatalf("%s: emhttpd received %d requests, want 0", bm.name, h.formCount())
				}
			})
		}
	})

	t.Run("empty ports mean the Unraid defaults and are sent back unchanged", func(t *testing.T) {
		varIni := strings.NewReplacer(`PORT="80"`, `PORT=""`, `PORTSSL="443"`, `PORTSSL=""`, `PORTTELNET="23"`, `PORTTELNET=""`).Replace(fullManagementAccessVarIni)
		h := newSSHFakeEmhttpdHarness(t, varIni, "")
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			SSHPortTaken:      func(int) bool { return false },
			VarIniPath:        h.varIniPath,
			EmhttpdSocketPath: h.sockPath,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       200 * time.Millisecond,
		})
		for _, port := range []int{80, 443} {
			if _, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Port: intPtr(port)}); !errors.Is(err, ErrConflict) {
				t.Errorf("port %d: err = %v, want ErrConflict", port, err)
			}
		}
		if _, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Port: intPtr(2222)}); err != nil {
			t.Fatal(err)
		}
		form := h.lastForm()
		for _, key := range []string{"PORT", "PORTSSL", "PORTTELNET"} {
			if !form.Has(key) || form.Get(key) != "" {
				t.Errorf("%s in form = %q (has=%v), want empty and present", key, form.Get(key), form.Has(key))
			}
		}
	})

	t.Run("empty LOCAL_TLD value is allowed when key is present and preserved verbatim", func(t *testing.T) {
		varIni := strings.Replace(fullManagementAccessVarIni, `LOCAL_TLD="lan"`, `LOCAL_TLD=""`, 1)
		h := newSSHFakeEmhttpdHarness(t, varIni, "")
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			SSHPortTaken:      func(int) bool { return false },
			VarIniPath:        h.varIniPath,
			EmhttpdSocketPath: h.sockPath,
			AgentPort:         8043,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       200 * time.Millisecond,
			ListProcessNames:  func() map[string]struct{} { return map[string]struct{}{"sshd": {}} },
		})

		got, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Port: intPtr(2222)})
		if err != nil {
			t.Fatalf("unexpected error with empty LOCAL_TLD: %v", err)
		}
		if got.Port != 2222 || !got.Enabled {
			t.Errorf("got %+v, want enabled=true port=2222", got)
		}
		form := h.lastForm()
		if !form.Has("LOCAL_TLD") || form.Get("LOCAL_TLD") != "" {
			t.Errorf("LOCAL_TLD in form = %q (has=%v), want empty string present", form.Get("LOCAL_TLD"), form.Has("LOCAL_TLD"))
		}
	})
}

func TestSystemSettingsController_UpdateSSHSettings_PortCollisions(t *testing.T) {
	t.Run("USE_SSL=no collides with HTTP PORT, HTTPS PORTSSL, and agentPort, ignores inactive Telnet", func(t *testing.T) {
		h := newSSHFakeEmhttpdHarness(t, fullManagementAccessVarIni, "")
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			SSHPortTaken:      func(int) bool { return false },
			VarIniPath:        h.varIniPath,
			EmhttpdSocketPath: h.sockPath,
			AgentPort:         8043,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       200 * time.Millisecond,
			ListProcessNames:  func() map[string]struct{} { return map[string]struct{}{"sshd": {}} },
		})

		// Collides with active HTTP port 80
		if _, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Port: intPtr(80)}); !errors.Is(err, ErrConflict) {
			t.Fatalf("port 80 err = %v, want ErrConflict", err)
		}
		// Collides with HTTPS port 443: the webGUI can start listening on it at any time
		if _, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Port: intPtr(443)}); !errors.Is(err, ErrConflict) {
			t.Fatalf("port 443 with USE_SSL=no: err = %v, want ErrConflict", err)
		}
		// Collides with Management Agent port 8043
		if _, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Port: intPtr(8043)}); !errors.Is(err, ErrConflict) {
			t.Fatalf("port 8043 err = %v, want ErrConflict", err)
		}
		if h.formCount() != 0 {
			t.Fatalf("expected 0 emhttpd calls on conflicts, got %d", h.formCount())
		}

		// Inactive Telnet port 23 allowed when USE_TELNET=no
		if got, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Port: intPtr(23)}); err != nil || got.Port != 23 {
			t.Fatalf("port 23 with USE_TELNET=no: got=%+v err=%v", got, err)
		}
	})

	t.Run("USE_SSL=yes and USE_TELNET=yes collide with HTTPS, Telnet, and the HTTP redirect port", func(t *testing.T) {
		varIni := strings.Replace(fullManagementAccessVarIni, `USE_SSL="no"`, `USE_SSL="yes"`, 1)
		varIni = strings.Replace(varIni, `USE_TELNET="no"`, `USE_TELNET="yes"`, 1)
		varIni = strings.Replace(varIni, `PORTTELNET="23"`, `PORTTELNET="2323"`, 1)

		h := newSSHFakeEmhttpdHarness(t, varIni, "")
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			SSHPortTaken:      func(int) bool { return false },
			VarIniPath:        h.varIniPath,
			EmhttpdSocketPath: h.sockPath,
			AgentPort:         8043,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       200 * time.Millisecond,
			ListProcessNames:  func() map[string]struct{} { return map[string]struct{}{"sshd": {}} },
		})

		if _, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Port: intPtr(443)}); !errors.Is(err, ErrConflict) {
			t.Fatalf("port 443 with USE_SSL=yes: err = %v, want ErrConflict", err)
		}
		if _, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Port: intPtr(2323)}); !errors.Is(err, ErrConflict) {
			t.Fatalf("port 2323 with USE_TELNET=yes: err = %v, want ErrConflict", err)
		}
		// nginx keeps listening on the HTTP port to redirect to HTTPS when USE_SSL=yes
		if _, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Port: intPtr(80)}); !errors.Is(err, ErrConflict) {
			t.Fatalf("port 80 with USE_SSL=yes: err = %v, want ErrConflict", err)
		}
	})

	t.Run("USE_SSL=auto collides with HTTPS PORTSSL", func(t *testing.T) {
		varIni := strings.Replace(fullManagementAccessVarIni, `USE_SSL="no"`, `USE_SSL="auto"`, 1)
		varIni = strings.Replace(varIni, `PORTSSL="443"`, `PORTSSL="4443"`, 1)

		h := newSSHFakeEmhttpdHarness(t, varIni, "")
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			SSHPortTaken:      func(int) bool { return false },
			VarIniPath:        h.varIniPath,
			EmhttpdSocketPath: h.sockPath,
			AgentPort:         8043,
		})

		if _, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Port: intPtr(4443)}); !errors.Is(err, ErrConflict) {
			t.Fatalf("port 4443 with USE_SSL=auto: err = %v, want ErrConflict", err)
		}
	})

	t.Run("enabling SSH checks preserved port for collision while disabling skips collision check", func(t *testing.T) {
		varIni := strings.Replace(fullManagementAccessVarIni, `USE_SSH="yes"`, `USE_SSH="no"`, 1)
		varIni = strings.Replace(varIni, `PORTSSH="22"`, `PORTSSH="8043"`, 1)

		h := newSSHFakeEmhttpdHarness(t, varIni, "")
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			SSHPortTaken:      func(int) bool { return false },
			VarIniPath:        h.varIniPath,
			EmhttpdSocketPath: h.sockPath,
			AgentPort:         8043,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       200 * time.Millisecond,
			ListProcessNames:  func() map[string]struct{} { return nil },
		})

		// Enabling with preserved port 8043 -> conflict
		if _, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Enabled: boolPtr(true)}); !errors.Is(err, ErrConflict) {
			t.Fatalf("enable with preserved agent port 8043: err = %v, want ErrConflict", err)
		}

		// Updating port to 80 while SSH remains disabled -> allowed
		got, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Enabled: boolPtr(false), Port: intPtr(80)})
		if err != nil {
			t.Fatalf("disable SSH with port 80: unexpected error: %v", err)
		}
		if got.Enabled || got.Port != 80 {
			t.Errorf("got %+v, want enabled=false port=80", got)
		}
	})
}

func TestSystemSettingsController_UpdateSSHSettings_PortInUse(t *testing.T) {
	sshDisabled := strings.Replace(fullManagementAccessVarIni, `USE_SSH="yes"`, `USE_SSH="no"`, 1)
	tests := []struct {
		name         string
		varIni       string
		req          *dto.SSHSettingsUpdateRequest
		wantConflict bool
	}{
		{"changing to a taken port", fullManagementAccessVarIni, &dto.SSHSettingsUpdateRequest{Port: intPtr(445)}, true},
		{"changing to a free port", fullManagementAccessVarIni, &dto.SSHSettingsUpdateRequest{Port: intPtr(2222)}, false},
		{"resubmitting the current port", fullManagementAccessVarIni, &dto.SSHSettingsUpdateRequest{Enabled: boolPtr(true), Port: intPtr(22)}, false},
		{"enabling on a taken port", strings.Replace(sshDisabled, `PORTSSH="22"`, `PORTSSH="445"`, 1), &dto.SSHSettingsUpdateRequest{Enabled: boolPtr(true)}, true},
		{"storing a taken port while SSH stays disabled", sshDisabled, &dto.SSHSettingsUpdateRequest{Port: intPtr(445)}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newSSHFakeEmhttpdHarness(t, tt.varIni, "")
			ctrl := NewSystemSettingsController(SystemSettingsOptions{
				VarIniPath:        h.varIniPath,
				EmhttpdSocketPath: h.sockPath,
				AgentPort:         8043,
				PollInterval:      5 * time.Millisecond,
				PollTimeout:       200 * time.Millisecond,
				SSHPortTaken:      func(port int) bool { return port == 445 },
				ListProcessNames:  func() map[string]struct{} { return nil },
			})

			_, err := ctrl.UpdateSSHSettings(context.Background(), tt.req)
			if tt.wantConflict {
				if !errors.Is(err, ErrConflict) {
					t.Fatalf("err = %v, want ErrConflict", err)
				}
				if h.formCount() != 0 {
					t.Errorf("expected 0 emhttpd calls on conflict, got %d", h.formCount())
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestSystemSettingsController_UpdateSSHSettings_PartialVerbatimAndRecovery(t *testing.T) {
	t.Run("partial update preserves verbatim Management Access baseline and triggers cache refresh", func(t *testing.T) {
		h := newSSHFakeEmhttpdHarness(t, fullManagementAccessVarIni, "")
		h.applyDelay = 20 * time.Millisecond

		var refreshCalls atomic.Int32
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			SSHPortTaken:      func(int) bool { return false },
			VarIniPath:        h.varIniPath,
			EmhttpdSocketPath: h.sockPath,
			AgentPort:         8043,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       300 * time.Millisecond,
			ListProcessNames:  func() map[string]struct{} { return map[string]struct{}{"sshd": {}} },
			OnSettingsUpdated: func() { refreshCalls.Add(1) },
		})

		got, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Port: intPtr(2222)})
		if err != nil {
			t.Fatalf("UpdateSSHSettings error: %v", err)
		}
		if !got.Enabled || !got.Running || got.Port != 2222 {
			t.Errorf("got %+v, want enabled=true running=true port=2222", got)
		}
		if refreshCalls.Load() != 1 {
			t.Errorf("OnSettingsUpdated calls = %d, want 1", refreshCalls.Load())
		}

		form := h.lastForm()
		wantFields := map[string]string{
			"changePorts": "Apply",
			"csrf_token":  "SSH_CSRF_TOKEN_123",
			"START_PAGE":  "Dashboard",
			"USE_SSL":     "no",
			"PORT":        "80",
			"PORTSSL":     "443",
			"USE_TELNET":  "no",
			"PORTTELNET":  "23",
			"USE_UPNP":    "yes",
			"LOCAL_TLD":   "lan",
			"USE_SSH":     "yes",
			"PORTSSH":     "2222",
		}
		for k, want := range wantFields {
			if gotVal := form.Get(k); gotVal != want {
				t.Errorf("form[%q] = %q, want %q", k, gotVal, want)
			}
		}

		// Now toggle enabled=false only -> preserves PORTSSH=2222
		got2, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Enabled: boolPtr(false)})
		if err != nil {
			t.Fatalf("second UpdateSSHSettings error: %v", err)
		}
		if got2.Enabled || got2.Port != 2222 {
			t.Errorf("got2 = %+v, want enabled=false port=2222", got2)
		}
		if h.lastForm().Get("USE_SSH") != "no" || h.lastForm().Get("PORTSSH") != "2222" {
			t.Errorf("second form USE_SSH=%q PORTSSH=%q, want no/2222", h.lastForm().Get("USE_SSH"), h.lastForm().Get("PORTSSH"))
		}
		if refreshCalls.Load() != 2 {
			t.Errorf("OnSettingsUpdated calls = %d, want 2", refreshCalls.Load())
		}
	})

	t.Run("mid-apply socket disconnect recovers with 200 when var.ini confirms requested SSH settings", func(t *testing.T) {
		h := newSSHFakeEmhttpdHarness(t, fullManagementAccessVarIni, "")
		h.dropConn = true
		h.writeOnDrop = true
		h.applyDelay = 25 * time.Millisecond

		var refreshCalls atomic.Int32
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			SSHPortTaken:      func(int) bool { return false },
			VarIniPath:        h.varIniPath,
			EmhttpdSocketPath: h.sockPath,
			AgentPort:         8043,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       300 * time.Millisecond,
			ListProcessNames:  func() map[string]struct{} { return map[string]struct{}{"sshd": {}} },
			OnSettingsUpdated: func() { refreshCalls.Add(1) },
		})

		got, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{
			Enabled: boolPtr(true),
			Port:    intPtr(2200),
		})
		if err != nil {
			t.Fatalf("expected socket-drop recovery to succeed, got err: %v", err)
		}
		if !got.Enabled || got.Port != 2200 {
			t.Errorf("got %+v, want enabled=true port=2200", got)
		}
		if refreshCalls.Load() != 1 {
			t.Errorf("OnSettingsUpdated calls = %d, want 1", refreshCalls.Load())
		}
	})

	t.Run("mid-apply socket disconnect returns ErrUpstream when var.ini does not confirm", func(t *testing.T) {
		h := newSSHFakeEmhttpdHarness(t, fullManagementAccessVarIni, "")
		h.dropConn = true
		h.writeOnDrop = false

		var refreshCalls atomic.Int32
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			SSHPortTaken:      func(int) bool { return false },
			VarIniPath:        h.varIniPath,
			EmhttpdSocketPath: h.sockPath,
			AgentPort:         8043,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       60 * time.Millisecond,
			OnSettingsUpdated: func() { refreshCalls.Add(1) },
		})

		_, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Port: intPtr(2200)})
		if !errors.Is(err, ErrUpstream) {
			t.Fatalf("err = %v, want ErrUpstream", err)
		}
		if refreshCalls.Load() != 0 {
			t.Errorf("OnSettingsUpdated calls = %d, want 0 on failure", refreshCalls.Load())
		}
	})

	t.Run("EmhttpdError returns ErrUpstream immediately without masking even when var.ini already matches", func(t *testing.T) {
		h := newSSHFakeEmhttpdHarness(t, fullManagementAccessVarIni, "")
		h.responseCode = http.StatusOK
		h.responseBody = "port change rejected by emhttpd"

		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			SSHPortTaken:      func(int) bool { return false },
			VarIniPath:        h.varIniPath,
			EmhttpdSocketPath: h.sockPath,
			AgentPort:         8043,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       200 * time.Millisecond,
		})

		// Even though var.ini already has USE_SSH="yes" and PORTSSH="22", an EmhttpdError MUST fail with ErrUpstream.
		_, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Enabled: boolPtr(true), Port: intPtr(22)})
		if !errors.Is(err, ErrUpstream) {
			t.Fatalf("err = %v, want ErrUpstream", err)
		}
	})

	t.Run("unconfirmed var.ini after empty 200 OK returns ErrUpstream without cache refresh", func(t *testing.T) {
		h := newSSHFakeEmhttpdHarness(t, fullManagementAccessVarIni, "")
		h.skipVarWrite = true

		var refreshCalls atomic.Int32
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			SSHPortTaken:      func(int) bool { return false },
			VarIniPath:        h.varIniPath,
			EmhttpdSocketPath: h.sockPath,
			AgentPort:         8043,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       50 * time.Millisecond,
			OnSettingsUpdated: func() { refreshCalls.Add(1) },
		})

		_, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Port: intPtr(2222)})
		if !errors.Is(err, ErrUpstream) {
			t.Fatalf("unconfirmed poll err = %v, want ErrUpstream", err)
		}
		if refreshCalls.Load() != 0 {
			t.Errorf("OnSettingsUpdated calls = %d, want 0 when var.ini did not confirm update", refreshCalls.Load())
		}
	})

	t.Run("missing socket or CSRF token returns ErrUnavailable", func(t *testing.T) {
		h := newSSHFakeEmhttpdHarness(t, fullManagementAccessVarIni, "")
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			SSHPortTaken:      func(int) bool { return false },
			VarIniPath:        h.varIniPath,
			EmhttpdSocketPath: filepath.Join(t.TempDir(), "missing.socket"),
			AgentPort:         8043,
		})

		_, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Port: intPtr(2222)})
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("missing socket err = %v, want ErrUnavailable", err)
		}

		noCSRF := strings.Replace(fullManagementAccessVarIni, `csrf_token="SSH_CSRF_TOKEN_123"`+"\n", "", 1)
		hNoCSRF := newSSHFakeEmhttpdHarness(t, noCSRF, "")
		ctrlNoCSRF := NewSystemSettingsController(SystemSettingsOptions{
			SSHPortTaken:      func(int) bool { return false },
			VarIniPath:        hNoCSRF.varIniPath,
			EmhttpdSocketPath: hNoCSRF.sockPath,
			AgentPort:         8043,
		})
		_, err = ctrlNoCSRF.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Port: intPtr(2222)})
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("missing CSRF err = %v, want ErrUnavailable", err)
		}
	})
}

func TestSystemSettingsController_ConcurrentTimeAndSSHUpdatesSerialized(t *testing.T) {
	h := newSSHFakeEmhttpdHarness(t, fullManagementAccessVarIni, "")

	var active atomic.Int32
	var maxConcurrent atomic.Int32
	h.onRequest = func(_ url.Values) {
		cur := active.Add(1)
		for {
			prev := maxConcurrent.Load()
			if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
		active.Add(-1)
	}

	ctrl := NewSystemSettingsController(SystemSettingsOptions{
		SSHPortTaken:      func(int) bool { return false },
		VarIniPath:        h.varIniPath,
		TimezonesKeyPath:  h.timezonesKeyPath,
		EmhttpdSocketPath: h.sockPath,
		AgentPort:         8043,
		PollInterval:      5 * time.Millisecond,
		PollTimeout:       300 * time.Millisecond,
		ListProcessNames:  func() map[string]struct{} { return map[string]struct{}{"sshd": {}, "ntpd": {}} },
		ResetTZ:           func(_ context.Context) error { return nil },
	})

	var wg sync.WaitGroup
	errs := make(chan error, 2)

	wg.Go(func() {
		tz := "America/New_York"
		_, err := ctrl.UpdateSystemTime(context.Background(), &dto.SystemTimeUpdateRequest{TimeZone: &tz})
		errs <- err
	})
	wg.Go(func() {
		_, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Port: intPtr(2222)})
		errs <- err
	})

	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent update error: %v", err)
		}
	}
	if maxConcurrent.Load() != 1 {
		t.Fatalf("maxConcurrent emhttpd calls = %d, want 1 (mutations must be serialized by c.mu)", maxConcurrent.Load())
	}
}

func TestSystemSettingsController_UpdateSSHSettings_AvoidsRedundantProcessScan(t *testing.T) {
	h := newSSHFakeEmhttpdHarness(t, fullManagementAccessVarIni, "")

	var scanCalls atomic.Int32
	ctrl := NewSystemSettingsController(SystemSettingsOptions{
		SSHPortTaken:      func(int) bool { return false },
		VarIniPath:        h.varIniPath,
		EmhttpdSocketPath: h.sockPath,
		AgentPort:         8043,
		PollInterval:      5 * time.Millisecond,
		PollTimeout:       200 * time.Millisecond,
		ListProcessNames: func() map[string]struct{} {
			scanCalls.Add(1)
			return map[string]struct{}{"sshd": {}}
		},
	})

	// Port conflict fails during pre-apply and must not scan /proc.
	if _, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Port: intPtr(8043)}); !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if got := scanCalls.Load(); got != 0 {
		t.Errorf("process scan calls on conflict = %d, want 0", got)
	}

	// Successful mutation scans /proc only once (when building final returned DTO).
	got, err := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Port: intPtr(2222)})
	if err != nil {
		t.Fatalf("UpdateSSHSettings error: %v", err)
	}
	if !got.Running || got.Port != 2222 {
		t.Errorf("got %+v, want running=true port=2222", got)
	}
	if calls := scanCalls.Load(); calls != 1 {
		t.Errorf("process scan calls on UpdateSSHSettings = %d, want 1", calls)
	}
}
