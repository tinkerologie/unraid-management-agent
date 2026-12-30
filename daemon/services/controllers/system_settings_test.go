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
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
)

type fakeEmhttpdHarness struct {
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
	skipVarWrite  bool
	onApply       func(form url.Values)
}

func newFakeEmhttpdHarness(t *testing.T, varIni, identCfg, timezonesKey string) *fakeEmhttpdHarness {
	t.Helper()
	dir := t.TempDir()
	h := &fakeEmhttpdHarness{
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
	if timezonesKey != "" {
		if err := os.WriteFile(h.timezonesKeyPath, []byte(timezonesKey), 0o600); err != nil {
			t.Fatalf("write timezones.key: %v", err)
		}
	}

	sockDir, err := os.MkdirTemp("/tmp", "uma-ctrl-*")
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

func (h *fakeEmhttpdHarness) handleHTTP(w http.ResponseWriter, r *http.Request) {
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
	delay := h.applyDelay
	code := h.responseCode
	body := h.responseBody
	skipWrite := h.skipVarWrite
	onApply := h.onApply
	h.mu.Unlock()

	if drop {
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
				return
			}
		}
	}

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
			if onApply != nil {
				onApply(cloned)
			}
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

func (h *fakeEmhttpdHarness) lastForm() url.Values {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.receivedForms) == 0 {
		return nil
	}
	return h.receivedForms[len(h.receivedForms)-1]
}

func (h *fakeEmhttpdHarness) callCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.receivedForms)
}

func TestSystemSettingsController_ListTimezones(t *testing.T) {
	t.Run("parses Unraid timezone table and preserves order", func(t *testing.T) {
		tzTable := "# comment line\r\n" +
			"\r\n" +
			"Pacific/Midway|(UTC-11:00) Midway\r\n" +
			"UTC|(UTC+00:00) UTC\n" +
			"America/New_York|(UTC-05:00) Eastern Time\n" +
			"malformed-line-without-pipe\n" +
			"|missing-value\n"

		h := newFakeEmhttpdHarness(t, "", "", tzTable)
		fixedNow := time.Date(2026, 4, 12, 10, 30, 0, 0, time.UTC)
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			TimezonesKeyPath: h.timezonesKeyPath,
			Now:              func() time.Time { return fixedNow },
		})

		got, err := ctrl.ListTimezones(context.Background())
		if err != nil {
			t.Fatalf("ListTimezones failed: %v", err)
		}
		want := []dto.TimezoneOption{
			{Value: "Pacific/Midway", Label: "(UTC-11:00) Midway"},
			{Value: "UTC", Label: "(UTC+00:00) UTC"},
			{Value: "America/New_York", Label: "(UTC-05:00) Eastern Time"},
		}
		if got.Count != len(want) || !reflect.DeepEqual(got.Timezones, want) {
			t.Errorf("ListTimezones = %+v, want %+v", got, want)
		}
		if !got.Timestamp.Equal(fixedNow) {
			t.Errorf("Timestamp = %v, want %v", got.Timestamp, fixedNow)
		}
	})

	t.Run("unreadable timezone table returns ErrUnavailable", func(t *testing.T) {
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			TimezonesKeyPath: filepath.Join(t.TempDir(), "missing.key"),
		})
		_, err := ctrl.ListTimezones(context.Background())
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
	})
}

func TestSystemSettingsController_GetSystemTime(t *testing.T) {
	t.Run("reads camelCase timeZone, 4-slot ntp_servers, UTC current_time, and ntpd/chronyd detection", func(t *testing.T) {
		varIni := "csrf_token=\"TOK\"\ntimeZone=\"Australia/Brisbane\"\nUSE_NTP=\"yes\"\nNTP_SERVER1=\"time.cloudflare.com\"\nNTP_SERVER3=\"pool.ntp.org\"\n"
		// Stale ident.cfg slot 2 must not leak through when var.ini is authoritative.
		identCfg := "timeZone=\"UTC\"\r\nUSE_NTP=\"no\"\r\nNTP_SERVER2=\"stale.example.com\"\r\n"
		h := newFakeEmhttpdHarness(t, varIni, identCfg, "")

		loc := time.FixedZone("AEST", 10*3600)
		fixedNow := time.Date(2026, 4, 12, 20, 30, 0, 0, loc)
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			VarIniPath:   h.varIniPath,
			IdentCfgPath: h.identCfgPath,
			Now:          func() time.Time { return fixedNow },
			ListProcessNames: func() map[string]struct{} {
				return map[string]struct{}{"chronyd": {}}
			},
		})

		got, err := ctrl.GetSystemTime(context.Background())
		if err != nil {
			t.Fatalf("GetSystemTime failed: %v", err)
		}
		if got.CurrentTime != "2026-04-12T10:30:00Z" {
			t.Errorf("CurrentTime = %q, want 2026-04-12T10:30:00Z", got.CurrentTime)
		}
		if got.TimeZone != "Australia/Brisbane" {
			t.Errorf("TimeZone = %q, want Australia/Brisbane", got.TimeZone)
		}
		if !got.UseNTP || !got.NTPRunning {
			t.Errorf("UseNTP=%v NTPRunning=%v, want true/true", got.UseNTP, got.NTPRunning)
		}
		wantServers := []string{"time.cloudflare.com", "", "pool.ntp.org", ""}
		if !reflect.DeepEqual(got.NTPServers, wantServers) {
			t.Errorf("NTPServers = %#v, want %#v", got.NTPServers, wantServers)
		}
	})

	t.Run("falls back to ident.cfg when var.ini is absent", func(t *testing.T) {
		identCfg := "timeZone=\"Europe/London\"\r\nUSE_NTP=\"yes\"\r\nNTP_SERVER1=\"0.pool.ntp.org\"\r\n"
		h := newFakeEmhttpdHarness(t, "", identCfg, "")
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			VarIniPath:   h.varIniPath, // does not exist
			IdentCfgPath: h.identCfgPath,
			ListProcessNames: func() map[string]struct{} {
				return map[string]struct{}{"ntpd": {}}
			},
		})

		got, err := ctrl.GetSystemTime(context.Background())
		if err != nil {
			t.Fatalf("GetSystemTime failed: %v", err)
		}
		if got.TimeZone != "Europe/London" || !got.UseNTP || !got.NTPRunning {
			t.Errorf("unexpected SystemTime: %+v", got)
		}
		wantServers := []string{"0.pool.ntp.org", "", "", ""}
		if !reflect.DeepEqual(got.NTPServers, wantServers) {
			t.Errorf("NTPServers = %#v, want %#v", got.NTPServers, wantServers)
		}
	})

	t.Run("returns ErrUnavailable when both var.ini and ident.cfg are missing", func(t *testing.T) {
		dir := t.TempDir()
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			VarIniPath:   filepath.Join(dir, "missing-var.ini"),
			IdentCfgPath: filepath.Join(dir, "missing-ident.cfg"),
		})
		_, err := ctrl.GetSystemTime(context.Background())
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
	})
}

func TestSystemSettingsController_UpdateSystemTime(t *testing.T) {
	defaultTZTable := "UTC|(UTC+00:00) UTC\nAmerica/New_York|(UTC-05:00) Eastern\nEurope/London|(UTC+00:00) London\n"

	t.Run("partial timezone update preserves NTP servers, runs ResetTZ best-effort, polls delayed var.ini, and triggers cache refresh", func(t *testing.T) {
		varIni := "csrf_token=\"TOK1\"\ntimeZone=\"UTC\"\nUSE_NTP=\"yes\"\nNTP_SERVER1=\"time.cloudflare.com\"\nNTP_SERVER2=\"time.google.com\"\n"
		h := newFakeEmhttpdHarness(t, varIni, "", defaultTZTable)
		h.applyDelay = 40 * time.Millisecond

		var resetCalls atomic.Int32
		var refreshCalls atomic.Int32
		var resetObservedTZ string
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			VarIniPath:        h.varIniPath,
			IdentCfgPath:      h.identCfgPath,
			TimezonesKeyPath:  h.timezonesKeyPath,
			EmhttpdSocketPath: h.sockPath,
			PollInterval:      10 * time.Millisecond,
			PollTimeout:       500 * time.Millisecond,
			ListProcessNames:  func() map[string]struct{} { return map[string]struct{}{"ntpd": {}} },
			ResetTZ: func(_ context.Context) error {
				resetCalls.Add(1)
				if vals, readErr := parseKeyValueFile(h.varIniPath); readErr == nil {
					resetObservedTZ = vals["timeZone"]
				}
				return errors.New("simulated ResetTZ failure")
			},
			OnSettingsUpdated: func() {
				refreshCalls.Add(1)
			},
		})

		tz := "America/New_York"
		got, err := ctrl.UpdateSystemTime(context.Background(), &dto.SystemTimeUpdateRequest{TimeZone: &tz})
		if err != nil {
			t.Fatalf("UpdateSystemTime failed: %v", err)
		}
		if got.TimeZone != "America/New_York" {
			t.Errorf("TimeZone = %q, want America/New_York", got.TimeZone)
		}
		wantServers := []string{"time.cloudflare.com", "time.google.com", "", ""}
		if !reflect.DeepEqual(got.NTPServers, wantServers) {
			t.Errorf("NTPServers = %#v, want %#v", got.NTPServers, wantServers)
		}
		if resetCalls.Load() != 1 {
			t.Errorf("ResetTZ calls = %d, want 1", resetCalls.Load())
		}
		if resetObservedTZ != "America/New_York" {
			t.Errorf("ResetTZ observed var.ini timeZone = %q, want America/New_York (must run after var.ini convergence)", resetObservedTZ)
		}
		if refreshCalls.Load() != 1 {
			t.Errorf("OnSettingsUpdated calls = %d, want 1", refreshCalls.Load())
		}
		form := h.lastForm()
		if form.Get("setDateTime") != "apply" || form.Get("newDateTime") != "" || form.Get("USE_NTP") != "yes" {
			t.Errorf("unexpected form: %v", form)
		}
	})

	t.Run("omitting time_zone preserves custom timezone and skips ResetTZ", func(t *testing.T) {
		varIni := "csrf_token=\"TOK2\"\ntimeZone=\"custom\"\nUSE_NTP=\"no\"\n"
		h := newFakeEmhttpdHarness(t, varIni, "", defaultTZTable)

		var resetCalls atomic.Int32
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			VarIniPath:        h.varIniPath,
			TimezonesKeyPath:  h.timezonesKeyPath,
			EmhttpdSocketPath: h.sockPath,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       200 * time.Millisecond,
			ListProcessNames:  func() map[string]struct{} { return nil },
			ResetTZ: func(_ context.Context) error {
				resetCalls.Add(1)
				return nil
			},
		})

		useNTP := true
		got, err := ctrl.UpdateSystemTime(context.Background(), &dto.SystemTimeUpdateRequest{UseNTP: &useNTP})
		if err != nil {
			t.Fatalf("UpdateSystemTime failed: %v", err)
		}
		if got.TimeZone != "custom" {
			t.Errorf("TimeZone = %q, want custom", got.TimeZone)
		}
		// Enabling NTP with all empty slots falls back to pool.ntp.org in slot 1.
		wantServers := []string{"pool.ntp.org", "", "", ""}
		if !reflect.DeepEqual(got.NTPServers, wantServers) {
			t.Errorf("NTPServers = %#v, want %#v", got.NTPServers, wantServers)
		}
		if resetCalls.Load() != 0 {
			t.Errorf("ResetTZ should not be called when timezone unchanged, got %d", resetCalls.Load())
		}
	})

	t.Run("manual mode transitions and defaults", func(t *testing.T) {
		varIni := "csrf_token=\"TOK3\"\ntimeZone=\"UTC\"\nUSE_NTP=\"yes\"\nNTP_SERVER1=\"pool.ntp.org\"\n"
		h := newFakeEmhttpdHarness(t, varIni, "", defaultTZTable)

		var clock atomic.Pointer[time.Time]
		fixedNow := time.Date(2026, 5, 1, 14, 22, 33, 0, time.UTC)
		clock.Store(&fixedNow)
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			VarIniPath:        h.varIniPath,
			TimezonesKeyPath:  h.timezonesKeyPath,
			EmhttpdSocketPath: h.sockPath,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       200 * time.Millisecond,
			Now:               func() time.Time { return *clock.Load() },
			ListProcessNames:  func() map[string]struct{} { return nil },
			ResetTZ:           func(_ context.Context) error { return nil },
		})

		// Transition true -> false without manual_date_time -> ErrInvalidRequest
		useNTPFalse := false
		_, err := ctrl.UpdateSystemTime(context.Background(), &dto.SystemTimeUpdateRequest{UseNTP: &useNTPFalse})
		if !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("transition without manual_date_time err = %v, want ErrInvalidRequest", err)
		}
		if h.callCount() != 0 {
			t.Errorf("emhttpd should not be called on validation error")
		}

		// Transition true -> false with valid manual_date_time succeeds
		manualDT := "2026-05-01 12:00:00"
		manualNow := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
		h.onApply = func(url.Values) { clock.Store(&manualNow) }
		got, err := ctrl.UpdateSystemTime(context.Background(), &dto.SystemTimeUpdateRequest{
			UseNTP:         &useNTPFalse,
			ManualDateTime: &manualDT,
		})
		if err != nil {
			t.Fatalf("transition with valid manual_date_time failed: %v", err)
		}
		if got.UseNTP {
			t.Errorf("UseNTP = true, want false")
		}
		if form := h.lastForm(); form.Get("newDateTime") != manualDT {
			t.Errorf("newDateTime = %q, want %q", form.Get("newDateTime"), manualDT)
		}
		h.onApply = nil
		clock.Store(&fixedNow)

		// Already in manual mode: timezone-only update omits manual_date_time and formats in target effectiveTZ
		// 2026-05-01 14:22:33 UTC is 2026-05-01 15:22:33 in Europe/London (BST, UTC+1).
		tz := "Europe/London"
		got, err = ctrl.UpdateSystemTime(context.Background(), &dto.SystemTimeUpdateRequest{TimeZone: &tz})
		if err != nil {
			t.Fatalf("timezone update in manual mode failed: %v", err)
		}
		if got.TimeZone != "Europe/London" {
			t.Errorf("TimeZone = %q, want Europe/London", got.TimeZone)
		}
		if form := h.lastForm(); form.Get("newDateTime") != "2026-05-01 15:22:33" {
			t.Errorf("newDateTime = %q, want 2026-05-01 15:22:33 (Europe/London BST)", form.Get("newDateTime"))
		}

		// Changing timezone again to America/New_York (EDT, UTC-4 on May 1) formats in America/New_York.
		tzNY := "America/New_York"
		got, err = ctrl.UpdateSystemTime(context.Background(), &dto.SystemTimeUpdateRequest{TimeZone: &tzNY})
		if err != nil {
			t.Fatalf("second timezone update in manual mode failed: %v", err)
		}
		if got.TimeZone != "America/New_York" {
			t.Errorf("TimeZone = %q, want America/New_York", got.TimeZone)
		}
		if form := h.lastForm(); form.Get("newDateTime") != "2026-05-01 10:22:33" {
			t.Errorf("newDateTime = %q, want 2026-05-01 10:22:33 (America/New_York EDT)", form.Get("newDateTime"))
		}
	})

	t.Run("manual_date_time is confirmed against the system clock", func(t *testing.T) {
		start := time.Date(2026, 5, 1, 14, 22, 33, 0, time.UTC)
		tests := []struct {
			name    string
			applied time.Time // clock after emhttpd applies the form
			delay   time.Duration
			wantErr bool
		}{
			{name: "clock set", applied: time.Date(2026, 1, 15, 17, 0, 1, 0, time.UTC)},
			{name: "clock set after var.ini is written", applied: time.Date(2026, 1, 15, 17, 0, 1, 0, time.UTC), delay: 30 * time.Millisecond},
			{name: "clock left unchanged", applied: start, wantErr: true},
			{name: "clock set in the wrong timezone", applied: time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC), wantErr: true},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				h := newFakeEmhttpdHarness(t, "csrf_token=\"TOK\"\ntimeZone=\"America/New_York\"\nUSE_NTP=\"no\"\n", "", defaultTZTable)
				var clock atomic.Pointer[time.Time]
				clock.Store(&start)
				h.onApply = func(url.Values) {
					time.AfterFunc(tt.delay, func() { clock.Store(&tt.applied) })
				}
				ctrl := NewSystemSettingsController(SystemSettingsOptions{
					VarIniPath:        h.varIniPath,
					TimezonesKeyPath:  h.timezonesKeyPath,
					EmhttpdSocketPath: h.sockPath,
					PollInterval:      5 * time.Millisecond,
					PollTimeout:       200 * time.Millisecond,
					Now:               func() time.Time { return *clock.Load() },
					ListProcessNames:  func() map[string]struct{} { return nil },
				})

				manualDT := "2026-01-15 12:00:00" // 17:00:00 UTC
				got, err := ctrl.UpdateSystemTime(context.Background(), &dto.SystemTimeUpdateRequest{ManualDateTime: &manualDT})
				if tt.wantErr {
					if !errors.Is(err, ErrUpstream) {
						t.Fatalf("got %+v, err = %v, want ErrUpstream", got, err)
					}
					return
				}
				if err != nil {
					t.Fatalf("UpdateSystemTime() error: %v", err)
				}
				if got.CurrentTime != "2026-01-15T17:00:01Z" {
					t.Errorf("CurrentTime = %q, want 2026-01-15T17:00:01Z", got.CurrentTime)
				}
			})
		}
	})

	t.Run("manual mode with custom timezone falls back to c.now() timezone", func(t *testing.T) {
		varIni := "csrf_token=\"TOK3B\"\ntimeZone=\"custom\"\nUSE_NTP=\"no\"\n"
		h := newFakeEmhttpdHarness(t, varIni, "", defaultTZTable)

		fixedLoc := time.FixedZone("LOCALTEST", 2*3600)
		fixedNow := time.Date(2026, 5, 1, 16, 22, 33, 0, fixedLoc)
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			VarIniPath:        h.varIniPath,
			TimezonesKeyPath:  h.timezonesKeyPath,
			EmhttpdSocketPath: h.sockPath,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       200 * time.Millisecond,
			Now:               func() time.Time { return fixedNow },
			ListProcessNames:  func() map[string]struct{} { return nil },
			ResetTZ:           func(_ context.Context) error { return nil },
		})

		servers := []string{"pool.ntp.org"}
		if _, err := ctrl.UpdateSystemTime(context.Background(), &dto.SystemTimeUpdateRequest{NTPServers: &servers}); err != nil {
			t.Fatalf("manual mode custom tz update failed: %v", err)
		}
		if form := h.lastForm(); form.Get("newDateTime") != "2026-05-01 16:22:33" {
			t.Errorf("newDateTime = %q, want 2026-05-01 16:22:33", form.Get("newDateTime"))
		}
	})

	t.Run("validation rejects invalid inputs before calling emhttpd", func(t *testing.T) {
		varIni := "csrf_token=\"TOK4\"\ntimeZone=\"UTC\"\nUSE_NTP=\"yes\"\nNTP_SERVER1=\"pool.ntp.org\"\n"
		h := newFakeEmhttpdHarness(t, varIni, "", defaultTZTable)
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			VarIniPath:        h.varIniPath,
			TimezonesKeyPath:  h.timezonesKeyPath,
			EmhttpdSocketPath: h.sockPath,
		})

		strPtr := func(s string) *string { return &s }
		boolPtr := func(b bool) *bool { return &b }
		slicePtr := func(ss []string) *[]string { return &ss }

		cases := []struct {
			name string
			req  *dto.SystemTimeUpdateRequest
		}{
			{name: "empty request", req: &dto.SystemTimeUpdateRequest{}},
			{name: "timezone not in allowlist", req: &dto.SystemTimeUpdateRequest{TimeZone: strPtr("Mars/Olympus")}},
			{name: "timezone Local rejected", req: &dto.SystemTimeUpdateRequest{TimeZone: strPtr("Local")}},
			{name: "timezone traversal rejected", req: &dto.SystemTimeUpdateRequest{TimeZone: strPtr("../etc/passwd")}},
			{name: "timezone single dot rejected", req: &dto.SystemTimeUpdateRequest{TimeZone: strPtr(".")}},
			{name: "timezone leading dot-slash rejected", req: &dto.SystemTimeUpdateRequest{TimeZone: strPtr("./UTC")}},
			{name: "timezone interior dot segment rejected", req: &dto.SystemTimeUpdateRequest{TimeZone: strPtr("America/./New_York")}},
			{name: "timezone hidden segment rejected", req: &dto.SystemTimeUpdateRequest{TimeZone: strPtr("America/.New_York")}},
			{name: "timezone whitespace rejected", req: &dto.SystemTimeUpdateRequest{TimeZone: strPtr("America/New_York ")}},
			{name: "timezone custom rejected when explicitly supplied", req: &dto.SystemTimeUpdateRequest{TimeZone: strPtr("custom")}},
			{name: "more than 4 ntp servers", req: &dto.SystemTimeUpdateRequest{NTPServers: slicePtr([]string{"a.com", "b.com", "c.com", "d.com", "e.com"})}},
			{name: "ntp server > 40 chars", req: &dto.SystemTimeUpdateRequest{NTPServers: slicePtr([]string{strings.Repeat("a", 37) + ".com"})}},
			{name: "ntp server invalid hostname", req: &dto.SystemTimeUpdateRequest{NTPServers: slicePtr([]string{"bad host.com"})}},
			{name: "ntp server injection newline", req: &dto.SystemTimeUpdateRequest{NTPServers: slicePtr([]string{"pool.ntp.org\nUSE_SSH=no"})}},
			{name: "ntp server invalid IP 999.999.999.999", req: &dto.SystemTimeUpdateRequest{NTPServers: slicePtr([]string{"999.999.999.999"})}},
			{name: "manual_date_time rejected while use_ntp is true", req: &dto.SystemTimeUpdateRequest{ManualDateTime: strPtr("2026-04-12 10:00:00")}},
			{name: "manual_date_time invalid calendar date", req: &dto.SystemTimeUpdateRequest{UseNTP: boolPtr(false), ManualDateTime: strPtr("2026-02-30 10:00:00")}},
			{name: "manual_date_time wrong format", req: &dto.SystemTimeUpdateRequest{UseNTP: boolPtr(false), ManualDateTime: strPtr("2026-04-12T10:00:00Z")}},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := ctrl.UpdateSystemTime(context.Background(), tc.req)
				if !errors.Is(err, ErrInvalidRequest) {
					t.Errorf("err = %v, want ErrInvalidRequest", err)
				}
			})
		}
		if h.callCount() != 0 {
			t.Errorf("emhttpd received %d calls on invalid inputs, want 0", h.callCount())
		}
	})

	t.Run("absent timezones.key falls back to safe IANA validation", func(t *testing.T) {
		varIni := "csrf_token=\"TOK5\"\ntimeZone=\"UTC\"\nUSE_NTP=\"yes\"\nNTP_SERVER1=\"pool.ntp.org\"\n"
		h := newFakeEmhttpdHarness(t, varIni, "", "")
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			VarIniPath:        h.varIniPath,
			TimezonesKeyPath:  filepath.Join(t.TempDir(), "absent-timezones.key"),
			EmhttpdSocketPath: h.sockPath,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       200 * time.Millisecond,
			ListProcessNames:  func() map[string]struct{} { return nil },
			ResetTZ:           func(_ context.Context) error { return nil },
		})

		// Still rejects Local, traversal, and dot segments
		for _, bad := range []string{"Local", "local", "../UTC", ".", "./UTC", "America/./New_York", "America/.New_York", "America/New York", "Invalid/Zone"} {
			tz := bad
			if _, err := ctrl.UpdateSystemTime(context.Background(), &dto.SystemTimeUpdateRequest{TimeZone: &tz}); !errors.Is(err, ErrInvalidRequest) {
				t.Errorf("bad tz %q: err = %v, want ErrInvalidRequest", bad, err)
			}
		}

		// Accepts valid IANA timezone
		good := "America/Chicago"
		got, err := ctrl.UpdateSystemTime(context.Background(), &dto.SystemTimeUpdateRequest{TimeZone: &good})
		if err != nil {
			t.Fatalf("valid IANA fallback failed: %v", err)
		}
		if got.TimeZone != "America/Chicago" {
			t.Errorf("TimeZone = %q, want America/Chicago", got.TimeZone)
		}
	})

	t.Run("accepts IPv4, IPv6, and pads shorter ntp_servers slice to clear trailing slots", func(t *testing.T) {
		varIni := "csrf_token=\"TOK6\"\ntimeZone=\"UTC\"\nUSE_NTP=\"yes\"\nNTP_SERVER1=\"old1.ntp.org\"\nNTP_SERVER2=\"old2.ntp.org\"\nNTP_SERVER3=\"old3.ntp.org\"\nNTP_SERVER4=\"old4.ntp.org\"\n"
		h := newFakeEmhttpdHarness(t, varIni, "", defaultTZTable)
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			VarIniPath:        h.varIniPath,
			TimezonesKeyPath:  h.timezonesKeyPath,
			EmhttpdSocketPath: h.sockPath,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       200 * time.Millisecond,
			ListProcessNames:  func() map[string]struct{} { return nil },
		})

		servers := []string{"192.168.1.1", "2001:4860:4860::8888"}
		got, err := ctrl.UpdateSystemTime(context.Background(), &dto.SystemTimeUpdateRequest{NTPServers: &servers})
		if err != nil {
			t.Fatalf("UpdateSystemTime failed: %v", err)
		}
		want := []string{"192.168.1.1", "2001:4860:4860::8888", "", ""}
		if !reflect.DeepEqual(got.NTPServers, want) {
			t.Errorf("NTPServers = %#v, want %#v", got.NTPServers, want)
		}
	})

	t.Run("empty ntp_servers slice while use_ntp true falls back to pool.ntp.org and trims spaces", func(t *testing.T) {
		varIni := "csrf_token=\"TOK7\"\ntimeZone=\"UTC\"\nUSE_NTP=\"yes\"\nNTP_SERVER1=\"old.ntp.org\"\n"
		h := newFakeEmhttpdHarness(t, varIni, "", defaultTZTable)
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			VarIniPath:        h.varIniPath,
			TimezonesKeyPath:  h.timezonesKeyPath,
			EmhttpdSocketPath: h.sockPath,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       200 * time.Millisecond,
			ListProcessNames:  func() map[string]struct{} { return nil },
		})

		empty := []string{}
		got, err := ctrl.UpdateSystemTime(context.Background(), &dto.SystemTimeUpdateRequest{NTPServers: &empty})
		if err != nil {
			t.Fatalf("empty ntp_servers fallback failed: %v", err)
		}
		want := []string{"pool.ntp.org", "", "", ""}
		if !reflect.DeepEqual(got.NTPServers, want) {
			t.Errorf("NTPServers = %#v, want %#v", got.NTPServers, want)
		}

		spaced := []string{"  time.google.com  "}
		got, err = ctrl.UpdateSystemTime(context.Background(), &dto.SystemTimeUpdateRequest{NTPServers: &spaced})
		if err != nil {
			t.Fatalf("trimmed ntp_servers failed: %v", err)
		}
		want = []string{"time.google.com", "", "", ""}
		if !reflect.DeepEqual(got.NTPServers, want) {
			t.Errorf("NTPServers = %#v, want %#v", got.NTPServers, want)
		}
	})

	t.Run("emhttpd error body maps to ErrUpstream and missing socket maps to ErrUnavailable", func(t *testing.T) {
		varIni := "csrf_token=\"TOK8\"\ntimeZone=\"UTC\"\nUSE_NTP=\"yes\"\nNTP_SERVER1=\"pool.ntp.org\"\n"
		h := newFakeEmhttpdHarness(t, varIni, "", defaultTZTable)
		h.responseBody = "emhttpd apply rejected"

		var resetCalls, refreshCalls atomic.Int32
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			VarIniPath:        h.varIniPath,
			TimezonesKeyPath:  h.timezonesKeyPath,
			EmhttpdSocketPath: h.sockPath,
			ResetTZ:           func(_ context.Context) error { resetCalls.Add(1); return nil },
			OnSettingsUpdated: func() { refreshCalls.Add(1) },
		})

		tz := "America/New_York"
		_, err := ctrl.UpdateSystemTime(context.Background(), &dto.SystemTimeUpdateRequest{TimeZone: &tz})
		if !errors.Is(err, ErrUpstream) {
			t.Fatalf("err = %v, want ErrUpstream", err)
		}
		if resetCalls.Load() != 0 || refreshCalls.Load() != 0 {
			t.Errorf("failed apply must not invoke ResetTZ (%d) or OnSettingsUpdated (%d)", resetCalls.Load(), refreshCalls.Load())
		}

		ctrlUnavailable := NewSystemSettingsController(SystemSettingsOptions{
			VarIniPath:        h.varIniPath,
			TimezonesKeyPath:  h.timezonesKeyPath,
			EmhttpdSocketPath: filepath.Join(t.TempDir(), "missing.socket"),
		})
		_, err = ctrlUnavailable.UpdateSystemTime(context.Background(), &dto.SystemTimeUpdateRequest{TimeZone: &tz})
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("missing socket err = %v, want ErrUnavailable", err)
		}
	})

	t.Run("concurrent partial updates are serialized without losing fields", func(t *testing.T) {
		varIni := "csrf_token=\"TOK9\"\ntimeZone=\"UTC\"\nUSE_NTP=\"yes\"\nNTP_SERVER1=\"pool.ntp.org\"\n"
		h := newFakeEmhttpdHarness(t, varIni, "", defaultTZTable)
		h.applyDelay = 20 * time.Millisecond
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			VarIniPath:        h.varIniPath,
			TimezonesKeyPath:  h.timezonesKeyPath,
			EmhttpdSocketPath: h.sockPath,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       500 * time.Millisecond,
			ListProcessNames:  func() map[string]struct{} { return nil },
			ResetTZ:           func(_ context.Context) error { return nil },
		})

		var wg sync.WaitGroup
		errCh := make(chan error, 2)

		wg.Add(2)
		go func() {
			defer wg.Done()
			tz := "America/New_York"
			_, err := ctrl.UpdateSystemTime(context.Background(), &dto.SystemTimeUpdateRequest{TimeZone: &tz})
			errCh <- err
		}()
		go func() {
			defer wg.Done()
			servers := []string{"time.cloudflare.com"}
			_, err := ctrl.UpdateSystemTime(context.Background(), &dto.SystemTimeUpdateRequest{NTPServers: &servers})
			errCh <- err
		}()
		wg.Wait()
		close(errCh)

		for err := range errCh {
			if err != nil {
				t.Fatalf("concurrent update failed: %v", err)
			}
		}

		finalState, err := ctrl.GetSystemTime(context.Background())
		if err != nil {
			t.Fatalf("GetSystemTime after concurrent updates failed: %v", err)
		}
		if finalState.TimeZone != "America/New_York" {
			t.Errorf("lost timezone update: got %q, want America/New_York", finalState.TimeZone)
		}
		wantServers := []string{"time.cloudflare.com", "", "", ""}
		if !reflect.DeepEqual(finalState.NTPServers, wantServers) {
			t.Errorf("lost NTP server update: got %#v, want %#v", finalState.NTPServers, wantServers)
		}
	})

	t.Run("unconfirmed var.ini after empty 200 OK returns ErrUpstream without ResetTZ or cache refresh", func(t *testing.T) {
		varIni := "csrf_token=\"TOK_UNCONFIRMED\"\ntimeZone=\"UTC\"\nUSE_NTP=\"yes\"\nNTP_SERVER1=\"pool.ntp.org\"\n"
		h := newFakeEmhttpdHarness(t, varIni, "", defaultTZTable)
		h.skipVarWrite = true

		var resetCalls, refreshCalls atomic.Int32
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			VarIniPath:        h.varIniPath,
			TimezonesKeyPath:  h.timezonesKeyPath,
			EmhttpdSocketPath: h.sockPath,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       50 * time.Millisecond,
			ResetTZ:           func(_ context.Context) error { resetCalls.Add(1); return nil },
			OnSettingsUpdated: func() { refreshCalls.Add(1) },
		})

		tz := "America/New_York"
		_, err := ctrl.UpdateSystemTime(context.Background(), &dto.SystemTimeUpdateRequest{TimeZone: &tz})
		if !errors.Is(err, ErrUpstream) {
			t.Fatalf("unconfirmed poll err = %v, want ErrUpstream", err)
		}
		if resetCalls.Load() != 0 {
			t.Errorf("ResetTZ calls = %d, want 0 when var.ini did not confirm update", resetCalls.Load())
		}
		if refreshCalls.Load() != 0 {
			t.Errorf("OnSettingsUpdated calls = %d, want 0 when var.ini did not confirm update", refreshCalls.Load())
		}
	})

	t.Run("avoids redundant process scans during UpdateSystemTime pre-apply read", func(t *testing.T) {
		varIni := "csrf_token=\"TOK10\"\ntimeZone=\"UTC\"\nUSE_NTP=\"yes\"\nNTP_SERVER1=\"pool.ntp.org\"\n"
		h := newFakeEmhttpdHarness(t, varIni, "", defaultTZTable)

		var scanCalls atomic.Int32
		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			VarIniPath:        h.varIniPath,
			TimezonesKeyPath:  h.timezonesKeyPath,
			EmhttpdSocketPath: h.sockPath,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       200 * time.Millisecond,
			ListProcessNames: func() map[string]struct{} {
				scanCalls.Add(1)
				return map[string]struct{}{"ntpd": {}}
			},
			ResetTZ: func(_ context.Context) error { return nil },
		})

		// Pre-apply validation failure (disabling NTP without manual_date_time) must not scan /proc.
		useNTPFalse := false
		if _, err := ctrl.UpdateSystemTime(context.Background(), &dto.SystemTimeUpdateRequest{UseNTP: &useNTPFalse}); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("err = %v, want ErrInvalidRequest", err)
		}
		if got := scanCalls.Load(); got != 0 {
			t.Errorf("process scan calls on pre-apply error = %d, want 0", got)
		}

		// Successful mutation scans /proc only once (when building the final returned DTO).
		tz := "America/New_York"
		got, err := ctrl.UpdateSystemTime(context.Background(), &dto.SystemTimeUpdateRequest{TimeZone: &tz})
		if err != nil {
			t.Fatalf("UpdateSystemTime failed: %v", err)
		}
		if !got.NTPRunning {
			t.Errorf("NTPRunning = false, want true")
		}
		if calls := scanCalls.Load(); calls != 1 {
			t.Errorf("process scan calls on UpdateSystemTime = %d, want 1", calls)
		}
	})
}

func TestAnyProcessRunning(t *testing.T) {
	procRoot := t.TempDir()
	// Non-numeric entry should be ignored
	if err := os.Mkdir(filepath.Join(procRoot, "self"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procRoot, "self", "comm"), []byte("sshd\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Numeric PID without comm file should be skipped cleanly
	if err := os.Mkdir(filepath.Join(procRoot, "100"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Numeric PID with chronyd
	if err := os.Mkdir(filepath.Join(procRoot, "200"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procRoot, "200", "comm"), []byte("chronyd\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if !anyProcessRunning(procRoot, "ntpd", "chronyd") {
		t.Errorf("expected chronyd to be detected")
	}
	if anyProcessRunning(procRoot, "sshd") {
		t.Errorf("expected non-numeric /proc/self entry to be ignored")
	}
	if anyProcessRunning(procRoot) {
		t.Errorf("expected false when no target names supplied")
	}
	if anyProcessRunning(filepath.Join(procRoot, "missing"), "chronyd") {
		t.Errorf("expected false for missing proc root")
	}
}

func TestSystemSettingsController_IdentCfgSharedLockWithConfigCollector(t *testing.T) {
	t.Run("UpdateSystemTime and ConfigCollector.UpdateSystemSettings serialize cleanly on ident.cfg", func(t *testing.T) {
		dir := t.TempDir()
		varIniPath := filepath.Join(dir, "var.ini")
		identCfgPath := filepath.Join(dir, "ident.cfg")
		tzKeyPath := filepath.Join(dir, "timezones.key")

		initialVarIni := "csrf_token=\"LOCK_TOK_1\"\ntimeZone=\"UTC\"\nUSE_NTP=\"yes\"\nNTP_SERVER1=\"pool.ntp.org\"\n"
		initialIdentCfg := "NAME=\"InitialHost\"\nCOMMENT=\"InitialComment\"\ntimeZone=\"UTC\"\nUSE_NTP=\"yes\"\nNTP_SERVER1=\"pool.ntp.org\"\n"
		tzTable := "UTC|(UTC+00:00) UTC\nAmerica/New_York|(UTC-05:00) Eastern\n"

		if err := os.WriteFile(varIniPath, []byte(initialVarIni), 0o600); err != nil {
			t.Fatalf("write var.ini: %v", err)
		}
		if err := os.WriteFile(identCfgPath, []byte(initialIdentCfg), 0o600); err != nil {
			t.Fatalf("write ident.cfg: %v", err)
		}
		if err := os.WriteFile(tzKeyPath, []byte(tzTable), 0o600); err != nil {
			t.Fatalf("write timezones.key: %v", err)
		}

		emhttpdEntered := make(chan struct{})
		releaseEmhttpd := make(chan struct{})

		sockDir, err := os.MkdirTemp("/tmp", "uma-ident-lock-time-*")
		if err != nil {
			t.Fatalf("create sock dir: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sockPath := filepath.Join(sockDir, "emhttpd.socket")

		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("listen unix: %v", err)
		}
		srv := &http.Server{
			ReadHeaderTimeout: 5 * time.Second,
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if parseErr := r.ParseForm(); parseErr != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				close(emhttpdEntered)
				<-releaseEmhttpd

				// Simulate emhttpd read-modify-write of ident.cfg and var.ini.
				existingIdent, _ := parseKeyValueFile(identCfgPath)
				if existingIdent == nil {
					existingIdent = make(map[string]string)
				}
				existingIdent["timeZone"] = r.PostForm.Get("timeZone")
				existingIdent["USE_NTP"] = r.PostForm.Get("USE_NTP")
				existingIdent["NTP_SERVER1"] = r.PostForm.Get("NTP_SERVER1")
				var identBuf strings.Builder
				for k, v := range existingIdent {
					fmt.Fprintf(&identBuf, "%s=%q\n", k, v)
				}
				_ = os.WriteFile(identCfgPath, []byte(identBuf.String()), 0o600)

				varContent := fmt.Sprintf(
					"csrf_token=%q\ntimeZone=%q\nUSE_NTP=%q\nNTP_SERVER1=%q\nNTP_SERVER2=%q\nNTP_SERVER3=%q\nNTP_SERVER4=%q\n",
					r.PostForm.Get("csrf_token"),
					r.PostForm.Get("timeZone"),
					r.PostForm.Get("USE_NTP"),
					r.PostForm.Get("NTP_SERVER1"),
					r.PostForm.Get("NTP_SERVER2"),
					r.PostForm.Get("NTP_SERVER3"),
					r.PostForm.Get("NTP_SERVER4"),
				)
				_ = os.WriteFile(varIniPath, []byte(varContent), 0o600)
				w.WriteHeader(http.StatusOK)
			}),
		}
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = srv.Shutdown(ctx)
			_ = ln.Close()
		})

		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			VarIniPath:        varIniPath,
			IdentCfgPath:      identCfgPath,
			TimezonesKeyPath:  tzKeyPath,
			EmhttpdSocketPath: sockPath,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       500 * time.Millisecond,
			ListProcessNames:  func() map[string]struct{} { return nil },
			ResetTZ:           func(_ context.Context) error { return nil },
		})
		cfgCollector := collectors.NewConfigCollectorWithDir(dir)

		timeErrCh := make(chan error, 1)
		go func() {
			tz := "America/New_York"
			_, updateErr := ctrl.UpdateSystemTime(context.Background(), &dto.SystemTimeUpdateRequest{TimeZone: &tz})
			timeErrCh <- updateErr
		}()

		// Wait until UpdateSystemTime is inside emhttpd holding the shared ident.cfg lock.
		<-emhttpdEntered

		collectorDone := make(chan error, 1)
		go func() {
			collectorDone <- cfgCollector.UpdateSystemSettings(&dto.SystemSettings{
				ServerName:  "CoordinatedHost",
				Description: "CoordinatedComment",
			})
		}()

		// ConfigCollector must remain blocked while UpdateSystemTime holds the ident.cfg lock.
		select {
		case colErr := <-collectorDone:
			t.Fatalf("ConfigCollector.UpdateSystemSettings did not wait for shared ident.cfg lock (err=%v)", colErr)
		case <-time.After(40 * time.Millisecond):
		}

		// Release emhttpd so UpdateSystemTime finishes and unlocks ident.cfg.
		close(releaseEmhttpd)

		if updateErr := <-timeErrCh; updateErr != nil {
			t.Fatalf("UpdateSystemTime failed: %v", updateErr)
		}
		if colErr := <-collectorDone; colErr != nil {
			t.Fatalf("ConfigCollector.UpdateSystemSettings failed: %v", colErr)
		}

		finalIdent, readErr := parseKeyValueFile(identCfgPath)
		if readErr != nil {
			t.Fatalf("read final ident.cfg: %v", readErr)
		}
		if finalIdent["timeZone"] != "America/New_York" {
			t.Errorf("final ident.cfg timeZone = %q, want America/New_York", finalIdent["timeZone"])
		}
		if finalIdent["NAME"] != "CoordinatedHost" {
			t.Errorf("final ident.cfg NAME = %q, want CoordinatedHost", finalIdent["NAME"])
		}
		if finalIdent["COMMENT"] != "CoordinatedComment" {
			t.Errorf("final ident.cfg COMMENT = %q, want CoordinatedComment", finalIdent["COMMENT"])
		}
	})

	t.Run("UpdateSSHSettings and ConfigCollector.UpdateSystemSettings serialize cleanly on ident.cfg", func(t *testing.T) {
		dir := t.TempDir()
		varIniPath := filepath.Join(dir, "var.ini")
		identCfgPath := filepath.Join(dir, "ident.cfg")

		initialIdentCfg := "NAME=\"InitialHost\"\nUSE_SSH=\"yes\"\nPORTSSH=\"22\"\n"
		if err := os.WriteFile(varIniPath, []byte(fullManagementAccessVarIni), 0o600); err != nil {
			t.Fatalf("write var.ini: %v", err)
		}
		if err := os.WriteFile(identCfgPath, []byte(initialIdentCfg), 0o600); err != nil {
			t.Fatalf("write ident.cfg: %v", err)
		}

		emhttpdEntered := make(chan struct{})
		releaseEmhttpd := make(chan struct{})

		sockDir, err := os.MkdirTemp("/tmp", "uma-ident-lock-ssh-*")
		if err != nil {
			t.Fatalf("create sock dir: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sockPath := filepath.Join(sockDir, "emhttpd.socket")

		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatalf("listen unix: %v", err)
		}
		srv := &http.Server{
			ReadHeaderTimeout: 5 * time.Second,
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if parseErr := r.ParseForm(); parseErr != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				close(emhttpdEntered)
				<-releaseEmhttpd

				existingIdent, _ := parseKeyValueFile(identCfgPath)
				if existingIdent == nil {
					existingIdent = make(map[string]string)
				}
				existingIdent["USE_SSH"] = r.PostForm.Get("USE_SSH")
				existingIdent["PORTSSH"] = r.PostForm.Get("PORTSSH")
				var identBuf strings.Builder
				for k, v := range existingIdent {
					fmt.Fprintf(&identBuf, "%s=%q\n", k, v)
				}
				_ = os.WriteFile(identCfgPath, []byte(identBuf.String()), 0o600)

				existingVar, _ := parseKeyValueFile(varIniPath)
				if existingVar == nil {
					existingVar = make(map[string]string)
				}
				existingVar["USE_SSH"] = r.PostForm.Get("USE_SSH")
				existingVar["PORTSSH"] = r.PostForm.Get("PORTSSH")
				var varBuf strings.Builder
				for k, v := range existingVar {
					fmt.Fprintf(&varBuf, "%s=%q\n", k, v)
				}
				_ = os.WriteFile(varIniPath, []byte(varBuf.String()), 0o600)
				w.WriteHeader(http.StatusOK)
			}),
		}
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = srv.Shutdown(ctx)
			_ = ln.Close()
		})

		ctrl := NewSystemSettingsController(SystemSettingsOptions{
			SSHPortTaken:      func(int) bool { return false },
			VarIniPath:        varIniPath,
			IdentCfgPath:      identCfgPath,
			EmhttpdSocketPath: sockPath,
			AgentPort:         8043,
			PollInterval:      5 * time.Millisecond,
			PollTimeout:       500 * time.Millisecond,
			ListProcessNames:  func() map[string]struct{} { return map[string]struct{}{"sshd": {}} },
		})
		cfgCollector := collectors.NewConfigCollectorWithDir(dir)

		sshErrCh := make(chan error, 1)
		go func() {
			_, updateErr := ctrl.UpdateSSHSettings(context.Background(), &dto.SSHSettingsUpdateRequest{Port: intPtr(2222)})
			sshErrCh <- updateErr
		}()

		<-emhttpdEntered

		collectorDone := make(chan error, 1)
		go func() {
			collectorDone <- cfgCollector.UpdateSystemSettings(&dto.SystemSettings{
				ServerName: "SSHCoordinatedHost",
			})
		}()

		select {
		case colErr := <-collectorDone:
			t.Fatalf("ConfigCollector.UpdateSystemSettings did not wait for shared ident.cfg lock during SSH update (err=%v)", colErr)
		case <-time.After(40 * time.Millisecond):
		}

		close(releaseEmhttpd)

		if updateErr := <-sshErrCh; updateErr != nil {
			t.Fatalf("UpdateSSHSettings failed: %v", updateErr)
		}
		if colErr := <-collectorDone; colErr != nil {
			t.Fatalf("ConfigCollector.UpdateSystemSettings failed: %v", colErr)
		}

		finalIdent, readErr := parseKeyValueFile(identCfgPath)
		if readErr != nil {
			t.Fatalf("read final ident.cfg: %v", readErr)
		}
		if finalIdent["PORTSSH"] != "2222" {
			t.Errorf("final ident.cfg PORTSSH = %q, want 2222", finalIdent["PORTSSH"])
		}
		if finalIdent["NAME"] != "SSHCoordinatedHost" {
			t.Errorf("final ident.cfg NAME = %q, want SSHCoordinatedHost", finalIdent["NAME"])
		}
	})
}
