package mcp

import (
	"context"
	"encoding/json"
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

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/api"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

const mcpTestVarIni = `csrf_token="MCP_CSRF_SECRET_777"
timeZone="UTC"
USE_NTP="yes"
NTP_SERVER1="time1.google.com"
NTP_SERVER2="time2.google.com"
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

const mcpTestTimezonesKey = `UTC|(UTC+00:00) Coordinated Universal Time
America/New_York|(UTC-05:00) Eastern Time (US & Canada)
Australia/Brisbane|(UTC+10:00) Brisbane
`

type mcpFakeEmhttpd struct {
	sockPath         string
	varIniPath       string
	identCfgPath     string
	timezonesKeyPath string

	mu           sync.Mutex
	forms        []url.Values
	responseCode int
	responseBody string
}

func newMCPFakeEmhttpd(t *testing.T, varIni, identCfg, tzTable string) *mcpFakeEmhttpd {
	t.Helper()
	dir := t.TempDir()
	h := &mcpFakeEmhttpd{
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

	sockDir, err := os.MkdirTemp("/tmp", "uma-mcp-emhttpd-*")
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

func (h *mcpFakeEmhttpd) serveHTTP(w http.ResponseWriter, r *http.Request) {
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
	code := h.responseCode
	body := h.responseBody
	h.mu.Unlock()

	if code == http.StatusOK && body == "" {
		switch {
		case cloned.Get("setDateTime") == "apply":
			content := fmt.Sprintf(
				"csrf_token=\"%s\"\ntimeZone=\"%s\"\nUSE_NTP=\"%s\"\nNTP_SERVER1=\"%s\"\nNTP_SERVER2=\"%s\"\nNTP_SERVER3=\"%s\"\nNTP_SERVER4=\"%s\"\nSTART_PAGE=\"Main\"\nUSE_SSL=\"no\"\nPORT=\"80\"\nPORTSSL=\"443\"\nUSE_TELNET=\"yes\"\nPORTTELNET=\"23\"\nUSE_UPNP=\"no\"\nLOCAL_TLD=\"local\"\nUSE_SSH=\"yes\"\nPORTSSH=\"22\"\n",
				cloned.Get("csrf_token"),
				cloned.Get("timeZone"),
				cloned.Get("USE_NTP"),
				cloned.Get("NTP_SERVER1"),
				cloned.Get("NTP_SERVER2"),
				cloned.Get("NTP_SERVER3"),
				cloned.Get("NTP_SERVER4"),
			)
			_ = os.WriteFile(h.varIniPath, []byte(content), 0o600)
		case cloned.Get("changePorts") == "Apply":
			content := fmt.Sprintf(
				"csrf_token=\"%s\"\ntimeZone=\"UTC\"\nUSE_NTP=\"yes\"\nNTP_SERVER1=\"time1.google.com\"\nSTART_PAGE=\"%s\"\nUSE_SSL=\"%s\"\nPORT=\"%s\"\nPORTSSL=\"%s\"\nUSE_TELNET=\"%s\"\nPORTTELNET=\"%s\"\nUSE_UPNP=\"%s\"\nLOCAL_TLD=\"%s\"\nUSE_SSH=\"%s\"\nPORTSSH=\"%s\"\n",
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
	}

	w.WriteHeader(code)
	if body != "" {
		_, _ = w.Write([]byte(body))
	}
}

func (h *mcpFakeEmhttpd) formCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.forms)
}

func (h *mcpFakeEmhttpd) lastForm() url.Values {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.forms) == 0 {
		return nil
	}
	return h.forms[len(h.forms)-1]
}

func newTestSystemSettingsController(h *mcpFakeEmhttpd, now time.Time, onUpdated func()) *controllers.SystemSettingsController {
	return controllers.NewSystemSettingsController(controllers.SystemSettingsOptions{
		SSHPortTaken:      func(int) bool { return false },
		VarIniPath:        h.varIniPath,
		IdentCfgPath:      h.identCfgPath,
		TimezonesKeyPath:  h.timezonesKeyPath,
		EmhttpdSocketPath: h.sockPath,
		AgentPort:         8043,
		Now:               func() time.Time { return now },
		ListProcessNames: func() map[string]struct{} {
			return map[string]struct{}{"ntpd": {}, "sshd": {}}
		},
		ResetTZ:           func(context.Context) error { return nil },
		PollInterval:      5 * time.Millisecond,
		PollTimeout:       500 * time.Millisecond,
		OnSettingsUpdated: onUpdated,
	})
}

func setupMCPSystemSettingsEnv(
	t *testing.T,
	readOnly bool,
	networkWriteLock bool,
	policies map[string]domain.ToolPolicyValue,
) (*Server, *mcp.ClientSession, *domain.ToolPolicyStore, *mcpFakeEmhttpd, *atomic.Int32) {
	t.Helper()
	h := newMCPFakeEmhttpd(t, mcpTestVarIni, "", mcpTestTimezonesKey)
	fixedNow := time.Date(2026, 4, 12, 16, 0, 0, 0, time.UTC)
	var refreshCount atomic.Int32

	ctx := &domain.Context{
		Hub: domain.NewEventBus(16),
		Config: domain.Config{
			Version:    "test-1.0.0",
			Port:       8043,
			ReadOnly:   readOnly,
			ToolPolicy: policies,
		},
	}
	apiSrv := api.NewServer(ctx)
	t.Cleanup(apiSrv.Stop)
	apiSrv.SetSystemSettingsController(newTestSystemSettingsController(h, fixedNow, func() {
		refreshCount.Add(1)
	}))

	server := NewServer(ctx, apiSrv)
	store := domain.NewToolPolicyStore(t.TempDir(), policies)
	server.SetToolPolicyStore(store)
	if networkWriteLock {
		server.SetNetworkWriteLock(true)
	}
	if err := server.Initialize(); err != nil {
		t.Fatalf("Initialize MCP server: %v", err)
	}
	cs, cleanup := connectClientToServer(t, server)
	t.Cleanup(cleanup)
	return server, cs, store, h, &refreshCount
}

func TestSystemSettingsToolsRegisteredAndCatalogMetadata(t *testing.T) {
	_, cs, store, _, _ := setupMCPSystemSettingsEnv(t, false, false, nil)

	toolsRes, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	listed := make(map[string]*mcp.Tool, len(toolsRes.Tools))
	for _, tool := range toolsRes.Tools {
		listed[tool.Name] = tool
	}

	catalog := make(map[string]dto.MCPToolCatalogItem)
	for _, item := range store.GetCatalog(false) {
		catalog[item.Name] = item
	}

	expected := []struct {
		name        string
		readOnly    bool
		destructive bool
	}{
		{"get_system_time", true, false},
		{"list_timezones", true, false},
		{"get_ssh_settings", true, false},
		{"update_system_time", false, false},
		{"update_ssh_settings", false, true},
	}

	for _, want := range expected {
		tool, ok := listed[want.name]
		if !ok {
			t.Errorf("expected tool %q to be registered in ListTools", want.name)
			continue
		}
		gotReadOnly := tool.Annotations != nil && tool.Annotations.ReadOnlyHint
		gotDestructive := tool.Annotations != nil && tool.Annotations.DestructiveHint != nil && *tool.Annotations.DestructiveHint
		if gotReadOnly != want.readOnly || gotDestructive != want.destructive {
			t.Errorf("tool %q annotations readOnly=%v destructive=%v, want readOnly=%v destructive=%v",
				want.name, gotReadOnly, gotDestructive, want.readOnly, want.destructive)
		}

		item, inCatalog := catalog[want.name]
		if !inCatalog {
			t.Errorf("expected tool %q in ToolPolicyStore catalog", want.name)
			continue
		}
		if item.Category != "system" || item.ReadOnly != want.readOnly || item.Destructive != want.destructive {
			t.Errorf("catalog %q = %+v, want category=system readOnly=%v destructive=%v",
				want.name, item, want.readOnly, want.destructive)
		}
	}
}

func TestMCPSystemSettings_ReadTools(t *testing.T) {
	_, cs, _, _, _ := setupMCPSystemSettingsEnv(t, false, false, nil)

	t.Run("get_system_time", func(t *testing.T) {
		_, text := callToolJSON(t, cs, "get_system_time", nil)
		var got dto.SystemTime
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("decode get_system_time: %v (raw=%s)", err, text)
		}
		if got.TimeZone != "UTC" || !got.UseNTP || !got.NTPRunning {
			t.Errorf("unexpected SystemTime: %+v", got)
		}
		wantServers := []string{"time1.google.com", "time2.google.com", "", ""}
		if !reflect.DeepEqual(got.NTPServers, wantServers) {
			t.Errorf("NTPServers = %v, want %v", got.NTPServers, wantServers)
		}
	})

	t.Run("list_timezones", func(t *testing.T) {
		_, text := callToolJSON(t, cs, "list_timezones", nil)
		var got dto.TimezoneList
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("decode list_timezones: %v (raw=%s)", err, text)
		}
		if got.Count != 3 || len(got.Timezones) != 3 {
			t.Fatalf("TimezoneList count=%d len=%d, want 3", got.Count, len(got.Timezones))
		}
		if got.Timezones[1].Value != "America/New_York" {
			t.Errorf("second timezone = %+v, want America/New_York", got.Timezones[1])
		}
	})

	t.Run("get_ssh_settings", func(t *testing.T) {
		_, text := callToolJSON(t, cs, "get_ssh_settings", nil)
		var got dto.SSHSettings
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("decode get_ssh_settings: %v (raw=%s)", err, text)
		}
		if !got.Enabled || !got.Running || got.Port != 22 {
			t.Errorf("unexpected SSHSettings: %+v", got)
		}
	})
}

func TestMCPSystemSettings_WriteToolsConfirmAndExecution(t *testing.T) {
	_, cs, _, h, refreshCount := setupMCPSystemSettingsEnv(t, false, false, nil)

	t.Run("update_system_time requires confirm=true", func(t *testing.T) {
		_, text := callToolJSON(t, cs, "update_system_time", map[string]any{
			"time_zone": "America/New_York",
		})
		if !strings.Contains(text, "confirm=true") {
			t.Fatalf("expected confirm=true message, got: %q", text)
		}
		if h.formCount() != 0 {
			t.Fatalf("emhttpd called %d times without confirm, want 0", h.formCount())
		}
	})

	t.Run("update_system_time applies with confirm=true and supports empty ntp_servers fallback", func(t *testing.T) {
		_, text := callToolJSON(t, cs, "update_system_time", map[string]any{
			"time_zone":   "America/New_York",
			"ntp_servers": []string{},
			"confirm":     true,
		})
		var got dto.SystemTime
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("decode update_system_time: %v (raw=%s)", err, text)
		}
		if got.TimeZone != "America/New_York" || !got.UseNTP {
			t.Errorf("unexpected updated SystemTime: %+v", got)
		}
		wantServers := []string{"pool.ntp.org", "", "", ""}
		if !reflect.DeepEqual(got.NTPServers, wantServers) {
			t.Errorf("NTPServers = %v, want %v", got.NTPServers, wantServers)
		}
		if refreshCount.Load() != 1 {
			t.Errorf("refreshCount = %d, want 1", refreshCount.Load())
		}
	})

	t.Run("update_ssh_settings requires confirm=true", func(t *testing.T) {
		before := h.formCount()
		_, text := callToolJSON(t, cs, "update_ssh_settings", map[string]any{
			"port": 2222,
		})
		if !strings.Contains(text, "confirm=true") {
			t.Fatalf("expected confirm=true message, got: %q", text)
		}
		if h.formCount() != before {
			t.Fatalf("emhttpd called without confirm")
		}
	})

	t.Run("update_ssh_settings applies with confirm=true and enforces collisions without leaking csrf", func(t *testing.T) {
		// Port collision with agent port 8043 -> rejected before emhttpd
		before := h.formCount()
		_, text := callToolJSON(t, cs, "update_ssh_settings", map[string]any{
			"port":    8043,
			"confirm": true,
		})
		if !strings.Contains(strings.ToLower(text), "conflict") && !strings.Contains(strings.ToLower(text), "port") {
			t.Fatalf("expected port conflict error, got: %q", text)
		}
		if h.formCount() != before {
			t.Fatalf("emhttpd should not be called on port conflict")
		}

		// Valid port update
		_, text = callToolJSON(t, cs, "update_ssh_settings", map[string]any{
			"port":    2222,
			"confirm": true,
		})
		var got dto.SSHSettings
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("decode update_ssh_settings: %v (raw=%s)", err, text)
		}
		if !got.Enabled || got.Port != 2222 {
			t.Errorf("unexpected updated SSHSettings: %+v", got)
		}
		if refreshCount.Load() != 2 {
			t.Errorf("refreshCount = %d, want 2", refreshCount.Load())
		}
		if strings.Contains(text, "MCP_CSRF_SECRET_777") {
			t.Errorf("response leaked csrf_token: %s", text)
		}

		// Emhttpd error response never leaks csrf_token
		h.mu.Lock()
		h.responseBody = "emhttpd failure with csrf_token=MCP_CSRF_SECRET_777"
		h.mu.Unlock()
		_, errText := callToolJSON(t, cs, "update_ssh_settings", map[string]any{
			"port":    2223,
			"confirm": true,
		})
		if strings.Contains(errText, "MCP_CSRF_SECRET_777") {
			t.Errorf("error text leaked csrf_token: %s", errText)
		}
	})
}

func TestMCPSystemSettings_PoliciesReadOnlyAndWriteLock(t *testing.T) {
	t.Run("global read-only mode blocks writes and allows reads", func(t *testing.T) {
		_, cs, _, h, _ := setupMCPSystemSettingsEnv(t, true, false, nil)

		_, text := callToolJSON(t, cs, "get_system_time", nil)
		if !strings.Contains(text, `"time_zone": "UTC"`) {
			t.Fatalf("get_system_time failed in read-only mode: %s", text)
		}
		_, text = callToolJSON(t, cs, "list_timezones", nil)
		if !strings.Contains(text, `"America/New_York"`) {
			t.Fatalf("list_timezones failed in read-only mode: %s", text)
		}
		_, text = callToolJSON(t, cs, "get_ssh_settings", nil)
		if !strings.Contains(text, `"port": 22`) {
			t.Fatalf("get_ssh_settings failed in read-only mode: %s", text)
		}

		_, text = callToolJSON(t, cs, "update_system_time", map[string]any{"time_zone": "America/New_York", "confirm": true})
		if text != readOnlyBlockedMessage {
			t.Errorf("update_system_time in read-only mode = %q, want %q", text, readOnlyBlockedMessage)
		}
		_, text = callToolJSON(t, cs, "update_ssh_settings", map[string]any{"port": 2222, "confirm": true})
		if text != readOnlyBlockedMessage {
			t.Errorf("update_ssh_settings in read-only mode = %q, want %q", text, readOnlyBlockedMessage)
		}
		if h.formCount() != 0 {
			t.Errorf("emhttpd called %d times in read-only mode, want 0", h.formCount())
		}
	})

	t.Run("network write lock blocks writes and allows reads", func(t *testing.T) {
		_, cs, _, h, _ := setupMCPSystemSettingsEnv(t, false, true, nil)

		_, text := callToolJSON(t, cs, "get_ssh_settings", nil)
		if !strings.Contains(text, `"port": 22`) {
			t.Fatalf("get_ssh_settings failed under network write lock: %s", text)
		}
		_, text = callToolJSON(t, cs, "update_system_time", map[string]any{"time_zone": "America/New_York", "confirm": true})
		if text != writesLockedBlockedMessage {
			t.Errorf("update_system_time under write lock = %q, want %q", text, writesLockedBlockedMessage)
		}
		_, text = callToolJSON(t, cs, "update_ssh_settings", map[string]any{"port": 2222, "confirm": true})
		if text != writesLockedBlockedMessage {
			t.Errorf("update_ssh_settings under write lock = %q, want %q", text, writesLockedBlockedMessage)
		}
		if h.formCount() != 0 {
			t.Errorf("emhttpd called %d times under write lock, want 0", h.formCount())
		}
	})

	t.Run("per-tool PolicyHidden, PolicyReadOnly, PolicyAsk, and PolicyAllow", func(t *testing.T) {
		policies := map[string]domain.ToolPolicyValue{
			"list_timezones":      domain.PolicyHidden,
			"update_system_time":  domain.PolicyAllow,
			"update_ssh_settings": domain.PolicyReadOnly,
		}
		_, cs, store, h, _ := setupMCPSystemSettingsEnv(t, false, false, policies)

		// PolicyHidden hides list_timezones from ListTools and rejects CallTool
		toolsRes, err := cs.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatalf("ListTools failed: %v", err)
		}
		for _, tool := range toolsRes.Tools {
			if tool.Name == "list_timezones" {
				t.Errorf("hidden tool list_timezones should not appear in ListTools")
			}
		}
		if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_timezones"}); err == nil {
			t.Errorf("calling hidden tool list_timezones should fail")
		}

		// PolicyAllow bypasses confirm=true on update_system_time
		_, text := callToolJSON(t, cs, "update_system_time", map[string]any{
			"time_zone": "Australia/Brisbane",
			"confirm":   false,
		})
		var gotTime dto.SystemTime
		if err := json.Unmarshal([]byte(text), &gotTime); err != nil {
			t.Fatalf("expected PolicyAllow to bypass confirm and return JSON, got: %q (err=%v)", text, err)
		}
		if gotTime.TimeZone != "Australia/Brisbane" {
			t.Errorf("time_zone = %q, want Australia/Brisbane", gotTime.TimeZone)
		}

		// PolicyReadOnly blocks update_ssh_settings
		_, text = callToolJSON(t, cs, "update_ssh_settings", map[string]any{
			"port":    2222,
			"confirm": true,
		})
		if !strings.Contains(text, "set to read-only") {
			t.Errorf("expected PolicyReadOnly block message, got: %q", text)
		}

		// Dynamically switch update_ssh_settings to PolicyAsk -> requires confirm, then succeeds
		store.Replace(map[string]domain.ToolPolicyValue{
			"update_ssh_settings": domain.PolicyAsk,
		})
		_, text = callToolJSON(t, cs, "update_ssh_settings", map[string]any{
			"port": 2222,
		})
		if !strings.Contains(text, "confirm=true") {
			t.Errorf("expected PolicyAsk confirm prompt, got: %q", text)
		}
		_, text = callToolJSON(t, cs, "update_ssh_settings", map[string]any{
			"port":    2222,
			"confirm": true,
		})
		var gotSSH dto.SSHSettings
		if err := json.Unmarshal([]byte(text), &gotSSH); err != nil {
			t.Fatalf("expected PolicyAsk + confirm=true to succeed, got: %q (err=%v)", text, err)
		}
		if gotSSH.Port != 2222 {
			t.Errorf("port = %d, want 2222", gotSSH.Port)
		}

		// Dynamically switch update_ssh_settings to PolicyAllow -> bypasses confirm
		store.Replace(map[string]domain.ToolPolicyValue{
			"update_ssh_settings": domain.PolicyAllow,
		})
		_, text = callToolJSON(t, cs, "update_ssh_settings", map[string]any{
			"port":    2224,
			"confirm": false,
		})
		if err := json.Unmarshal([]byte(text), &gotSSH); err != nil {
			t.Fatalf("expected PolicyAllow on update_ssh_settings to bypass confirm, got: %q (err=%v)", text, err)
		}
		if gotSSH.Port != 2224 {
			t.Errorf("port = %d, want 2224", gotSSH.Port)
		}
		if h.lastForm().Get("PORTSSH") != "2224" {
			t.Errorf("last form PORTSSH = %q, want 2224", h.lastForm().Get("PORTSSH"))
		}
	})
}

func TestMCPSystemSettings_SetSystemSettingsControllerWithMockCache(t *testing.T) {
	h := newMCPFakeEmhttpd(t, mcpTestVarIni, "", mcpTestTimezonesKey)
	fixedNow := time.Date(2026, 4, 12, 16, 0, 0, 0, time.UTC)

	server := NewServer(&domain.Context{Config: domain.Config{Version: "test", Port: 8043}}, newMockCacheProvider())
	server.SetSystemSettingsController(newTestSystemSettingsController(h, fixedNow, nil))
	if err := server.Initialize(); err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "get_ssh_settings", nil)
	var got dto.SSHSettings
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatalf("decode get_ssh_settings: %v (raw=%s)", err, text)
	}
	if !got.Enabled || got.Port != 22 {
		t.Errorf("unexpected SSHSettings via SetSystemSettingsController: %+v", got)
	}
}

func TestMCPSystemSettings_ControllerSingletonAndRaceSafe(t *testing.T) {
	t.Run("non-api cache provider initializes a single shared controller", func(t *testing.T) {
		server := NewServer(&domain.Context{Config: domain.Config{Version: "test", Port: 8043}}, newMockCacheProvider())

		first := server.GetSystemSettingsController()
		second := server.GetSystemSettingsController()
		if first == nil || first != second {
			t.Fatalf("expected identical non-nil controller across calls: first=%p second=%p", first, second)
		}

		// Clearing and racing concurrent getters must lazily allocate exactly one controller.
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
	})

	t.Run("api server cache provider shares the exact same controller pointer", func(t *testing.T) {
		ctx := &domain.Context{
			Hub:    domain.NewEventBus(8),
			Config: domain.Config{Version: "test", Port: 8043},
		}
		apiSrv := api.NewServer(ctx)
		t.Cleanup(apiSrv.Stop)

		mcpSrv := NewServer(ctx, apiSrv)
		if mcpSrv.GetSystemSettingsController() != apiSrv.GetSystemSettingsController() {
			t.Fatalf("MCP controller %p != API controller %p", mcpSrv.GetSystemSettingsController(), apiSrv.GetSystemSettingsController())
		}
	})
}
