package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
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

const mcpSampleApcupsdConf = `## apcupsd.conf v1.1 ##
# Stock comment
UPSNAME LabUPS
UPSCABLE usb
UPSTYPE usb
DEVICE
BATTERYLEVEL 10
MINUTES 10
TIMEOUT 0
NETSERVER on
NISIP 127.0.0.1
MODELNAME APC Back-UPS 1500
`

const mcpSampleDynamixCfg = `SERVICE="enable"
UPSCABLE="usb"
CUSTOMUPSCABLE=""
UPSTYPE="usb"
DEVICE=""
OVERRIDE_UPS_CAPACITY="1000"
BATTERYLEVEL="10"
MINUTES="10"
TIMEOUT="0"
KILLUPS="no"
`

const mcpSampleRc6 = `#!/bin/sh
/sbin/poweroff
`

type mcpFakeUPSRcRunner struct {
	mu        sync.Mutex
	running   bool
	failStart error
	calls     []string
}

func (r *mcpFakeUPSRcRunner) exec(_ context.Context, _ string, args ...string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(args) == 0 {
		return "", errors.New("missing action")
	}
	r.calls = append(r.calls, args[0])
	switch args[0] {
	case "status":
		if r.running {
			return "apcupsd is running\n", nil
		}
		return "apcupsd is not running\n", errors.New("exit status 1")
	case "stop":
		r.running = false
		return "Stopping apcupsd... Done.\n", nil
	case "start":
		if r.failStart != nil {
			return "Starting apcupsd... Failed.\n", r.failStart
		}
		r.running = true
		return "Starting apcupsd... Done.\n", nil
	default:
		return "", errors.New("unknown action")
	}
}

func (r *mcpFakeUPSRcRunner) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func (r *mcpFakeUPSRcRunner) setFailStart(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failStart = err
}

type mcpUPSConfigFixture struct {
	confPath     string
	cfgPath      string
	rcScriptPath string
	rc6Path      string
	runner       *mcpFakeUPSRcRunner
	refreshCount atomic.Int32
}

func newMCPUPSConfigFixture(t *testing.T, writeFiles bool) (*mcpUPSConfigFixture, *controllers.UPSConfigController) {
	t.Helper()
	dir := t.TempDir()
	f := &mcpUPSConfigFixture{
		confPath:     filepath.Join(dir, "etc", "apcupsd", "apcupsd.conf"),
		cfgPath:      filepath.Join(dir, "boot", "config", "plugins", "dynamix.apcupsd", "dynamix.apcupsd.cfg"),
		rcScriptPath: filepath.Join(dir, "etc", "rc.d", "rc.apcupsd"),
		rc6Path:      filepath.Join(dir, "etc", "rc.d", "rc.6"),
		runner:       &mcpFakeUPSRcRunner{running: true},
	}

	if writeFiles {
		for _, p := range []struct {
			path string
			data string
			mode os.FileMode
		}{
			{f.confPath, mcpSampleApcupsdConf, 0o644},
			{f.cfgPath, mcpSampleDynamixCfg, 0o600},
			{f.rcScriptPath, "#!/bin/sh\nexit 0\n", 0o755},
			{f.rc6Path, mcpSampleRc6, 0o755},
		} {
			if err := os.MkdirAll(filepath.Dir(p.path), 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", p.path, err)
			}
			if err := os.WriteFile(p.path, []byte(p.data), p.mode); err != nil {
				t.Fatalf("write %s: %v", p.path, err)
			}
		}
	}

	fixedNow := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	ctrl := controllers.NewUPSConfigController(controllers.UPSConfigOptions{
		ConfPath:      f.confPath,
		PluginCfgPath: f.cfgPath,
		RcScriptPath:  f.rcScriptPath,
		Rc6Path:       f.rc6Path,
		DaemonAlive:   func() bool { return false },
		KillDaemon:    func() {},
		ExecOutput:    f.runner.exec,
		Now:           func() time.Time { return fixedNow },
		OnUpdated: func() {
			f.refreshCount.Add(1)
		},
	})
	return f, ctrl
}

func setupMCPUPSConfigEnv(
	t *testing.T,
	writeFiles bool,
	readOnly bool,
	networkWriteLock bool,
	policies map[string]domain.ToolPolicyValue,
) (*Server, *mcp.ClientSession, *domain.ToolPolicyStore, *mcpUPSConfigFixture) {
	t.Helper()
	fixture, ctrl := newMCPUPSConfigFixture(t, writeFiles)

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
	apiSrv.SetUPSConfigController(ctrl)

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
	return server, cs, store, fixture
}

func TestUPSConfigToolsRegisteredAndSchema(t *testing.T) {
	_, cs, store, _ := setupMCPUPSConfigEnv(t, true, false, false, nil)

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
		{"get_ups_config", true, false},
		{"update_ups_config", false, true},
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
		if item.Category != "ups" || item.ReadOnly != want.readOnly || item.Destructive != want.destructive {
			t.Errorf("catalog %q = %+v, want category=ups readOnly=%v destructive=%v",
				want.name, item, want.readOnly, want.destructive)
		}
	}

	// Verify update_ups_config JSON schema exposes nullable integer override_ups_capacity and marks it optional.
	updateTool := listed["update_ups_config"]
	if updateTool == nil || updateTool.InputSchema == nil {
		t.Fatal("update_ups_config missing InputSchema")
	}
	rawSchema, err := json.Marshal(updateTool.InputSchema)
	if err != nil {
		t.Fatalf("marshal InputSchema: %v", err)
	}
	var schema struct {
		Type       string                    `json:"type"`
		Required   []string                  `json:"required"`
		Properties map[string]map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(rawSchema, &schema); err != nil {
		t.Fatalf("unmarshal InputSchema: %v (raw=%s)", err, string(rawSchema))
	}
	if schema.Type != "object" {
		t.Errorf("schema.type = %q, want object", schema.Type)
	}
	if slices.Contains(schema.Required, "override_ups_capacity") {
		t.Errorf("override_ups_capacity must be optional, not in required: %v", schema.Required)
	}
	if len(schema.Required) != 0 {
		t.Errorf("update_ups_config partial update fields should all be optional, got required=%v", schema.Required)
	}

	wantProps := []string{
		"enabled", "ups_cable", "custom_ups_cable", "ups_type", "device",
		"override_ups_capacity", "battery_level", "minutes", "timeout", "kill_ups", "confirm",
	}
	for _, prop := range wantProps {
		if _, ok := schema.Properties[prop]; !ok {
			t.Errorf("update_ups_config schema missing property %q (raw=%s)", prop, string(rawSchema))
		}
	}

	overrideProp := schema.Properties["override_ups_capacity"]
	typeSlice, ok := overrideProp["type"].([]any)
	if !ok {
		t.Fatalf("override_ups_capacity.type = %#v, want [\"integer\", \"null\"] (raw=%s)", overrideProp["type"], string(rawSchema))
	}
	var gotTypes []string
	for _, item := range typeSlice {
		if s, ok := item.(string); ok {
			gotTypes = append(gotTypes, s)
		}
	}
	if !slices.Contains(gotTypes, "integer") || !slices.Contains(gotTypes, "null") || len(gotTypes) != 2 {
		t.Errorf("override_ups_capacity.type = %v, want [integer null]", gotTypes)
	}
	if desc, _ := overrideProp["description"].(string); desc == "" {
		t.Errorf("override_ups_capacity missing description in schema: %s", string(rawSchema))
	}
}

func TestMCPUPSConfig_GetUPSConfig(t *testing.T) {
	t.Run("reads merged config and live status", func(t *testing.T) {
		_, cs, _, _ := setupMCPUPSConfigEnv(t, true, false, false, nil)

		res, text := callToolJSON(t, cs, "get_ups_config", nil)
		if res.IsError {
			t.Fatalf("get_ups_config returned error: %s", text)
		}
		var got dto.UPSConfig
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("decode get_ups_config: %v (raw=%s)", err, text)
		}
		if !got.Enabled || !got.Running || got.UPSCable != "usb" || got.UPSType != "usb" {
			t.Errorf("unexpected UPSConfig: %+v", got)
		}
		if got.OverrideUPSCapacity == nil || *got.OverrideUPSCapacity != 1000 {
			t.Errorf("override_ups_capacity = %v, want 1000", got.OverrideUPSCapacity)
		}
		if got.NISIP != "127.0.0.1" || got.UPSName != "LabUPS" {
			t.Errorf("unexpected daemon metadata: nis_ip=%q ups_name=%q", got.NISIP, got.UPSName)
		}
	})

	t.Run("returns IsError when apcupsd files are unavailable", func(t *testing.T) {
		_, cs, _, _ := setupMCPUPSConfigEnv(t, false, false, false, nil)

		res, text := callToolJSON(t, cs, "get_ups_config", nil)
		if !res.IsError {
			t.Fatalf("expected IsError when apcupsd unavailable, got: %s", text)
		}
		if !strings.Contains(strings.ToLower(text), "unavailable") && !strings.Contains(strings.ToLower(text), "apcupsd") {
			t.Errorf("expected unavailable error message, got: %q", text)
		}
	})
}

func TestMCPUPSConfig_UpdateTriStateValidationAndRollback(t *testing.T) {
	_, cs, _, fixture := setupMCPUPSConfigEnv(t, true, false, false, nil)

	t.Run("confirm=false blocks update without running rc.apcupsd", func(t *testing.T) {
		before := fixture.runner.callCount()
		res, text := callToolJSON(t, cs, "update_ups_config", map[string]any{
			"battery_level": 20,
		})
		if res.IsError {
			t.Fatalf("expected non-error confirm prompt, got IsError: %s", text)
		}
		if !strings.Contains(text, "confirm=true") {
			t.Fatalf("expected confirm=true message, got: %q", text)
		}
		if fixture.runner.callCount() != before {
			t.Errorf("rc.apcupsd called without confirm")
		}
		if fixture.refreshCount.Load() != 0 {
			t.Errorf("refreshCount = %d, want 0", fixture.refreshCount.Load())
		}
	})

	t.Run("omitted override_ups_capacity preserves existing value", func(t *testing.T) {
		res, text := callToolJSON(t, cs, "update_ups_config", map[string]any{
			"battery_level": 25,
			"confirm":       true,
		})
		if res.IsError {
			t.Fatalf("update_ups_config failed: %s", text)
		}
		var got dto.UPSConfig
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("decode update_ups_config: %v (raw=%s)", err, text)
		}
		if got.BatteryLevel != 25 {
			t.Errorf("battery_level = %d, want 25", got.BatteryLevel)
		}
		if got.OverrideUPSCapacity == nil || *got.OverrideUPSCapacity != 1000 {
			t.Errorf("override_ups_capacity = %v, want preserved 1000", got.OverrideUPSCapacity)
		}
		if fixture.refreshCount.Load() != 1 {
			t.Errorf("refreshCount = %d, want 1", fixture.refreshCount.Load())
		}
	})

	t.Run("integer override_ups_capacity updates value", func(t *testing.T) {
		res, text := callToolJSON(t, cs, "update_ups_config", map[string]any{
			"override_ups_capacity": 1500,
			"confirm":               true,
		})
		if res.IsError {
			t.Fatalf("update_ups_config failed: %s", text)
		}
		var got dto.UPSConfig
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("decode update_ups_config: %v (raw=%s)", err, text)
		}
		if got.OverrideUPSCapacity == nil || *got.OverrideUPSCapacity != 1500 {
			t.Errorf("override_ups_capacity = %v, want 1500", got.OverrideUPSCapacity)
		}
		if fixture.refreshCount.Load() != 2 {
			t.Errorf("refreshCount = %d, want 2", fixture.refreshCount.Load())
		}
	})

	t.Run("explicit null override_ups_capacity clears override", func(t *testing.T) {
		res, text := callToolJSON(t, cs, "update_ups_config", map[string]any{
			"override_ups_capacity": nil,
			"confirm":               true,
		})
		if res.IsError {
			t.Fatalf("update_ups_config with null failed: %s", text)
		}
		var got dto.UPSConfig
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("decode update_ups_config: %v (raw=%s)", err, text)
		}
		if got.OverrideUPSCapacity != nil {
			t.Errorf("override_ups_capacity = %d, want nil", *got.OverrideUPSCapacity)
		}
		if fixture.refreshCount.Load() != 3 {
			t.Errorf("refreshCount = %d, want 3", fixture.refreshCount.Load())
		}
	})

	t.Run("negative override_ups_capacity returns IsError without touching daemon", func(t *testing.T) {
		before := fixture.runner.callCount()
		res, text := callToolJSON(t, cs, "update_ups_config", map[string]any{
			"override_ups_capacity": -5,
			"confirm":               true,
		})
		if !res.IsError {
			t.Fatalf("expected IsError for negative override_ups_capacity, got: %s", text)
		}
		if fixture.runner.callCount() != before {
			t.Errorf("rc.apcupsd should not be called on invalid negative override")
		}
	})

	t.Run("non-integer override_ups_capacity is rejected", func(t *testing.T) {
		before := fixture.runner.callCount()
		for _, badVal := range []any{"1000", 12.5, true} {
			res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
				Name: "update_ups_config",
				Arguments: map[string]any{
					"override_ups_capacity": badVal,
					"confirm":               true,
				},
			})
			if err == nil && (res == nil || !res.IsError) {
				t.Errorf("expected error for invalid override_ups_capacity=%#v, got success", badVal)
			}
		}
		if fixture.runner.callCount() != before {
			t.Errorf("rc.apcupsd should not be called on schema-invalid arguments")
		}
	})

	t.Run("empty update with confirm=true returns IsError", func(t *testing.T) {
		before := fixture.runner.callCount()
		res, text := callToolJSON(t, cs, "update_ups_config", map[string]any{
			"confirm": true,
		})
		if !res.IsError {
			t.Fatalf("expected IsError for empty update, got: %s", text)
		}
		if fixture.runner.callCount() != before {
			t.Errorf("rc.apcupsd should not be called on empty update")
		}
	})

	t.Run("daemon start failure triggers rollback and returns IsError", func(t *testing.T) {
		fixture.runner.setFailStart(errors.New("simulated start error"))
		defer fixture.runner.setFailStart(nil)

		res, text := callToolJSON(t, cs, "update_ups_config", map[string]any{
			"battery_level": 40,
			"confirm":       true,
		})
		if !res.IsError {
			t.Fatalf("expected IsError when rc.apcupsd start fails, got: %s", text)
		}
		if !strings.Contains(strings.ToLower(text), "rollback") && !strings.Contains(strings.ToLower(text), "start") {
			t.Errorf("expected start/rollback error message, got: %q", text)
		}

		// Verify config was rolled back to 25 (not 40).
		fixture.runner.setFailStart(nil)
		_, getText := callToolJSON(t, cs, "get_ups_config", nil)
		var got dto.UPSConfig
		if err := json.Unmarshal([]byte(getText), &got); err != nil {
			t.Fatalf("decode get_ups_config after rollback: %v", err)
		}
		if got.BatteryLevel != 25 {
			t.Errorf("battery_level after rollback = %d, want 25", got.BatteryLevel)
		}
	})
}

func TestMCPUPSConfig_PoliciesReadOnlyAndWriteLock(t *testing.T) {
	t.Run("global read-only mode blocks update_ups_config and allows get_ups_config", func(t *testing.T) {
		_, cs, _, fixture := setupMCPUPSConfigEnv(t, true, true, false, nil)

		res, text := callToolJSON(t, cs, "get_ups_config", nil)
		if res.IsError || !strings.Contains(text, `"ups_cable": "usb"`) {
			t.Fatalf("get_ups_config failed in read-only mode: %s", text)
		}

		before := fixture.runner.callCount()
		_, text = callToolJSON(t, cs, "update_ups_config", map[string]any{
			"battery_level": 20,
			"confirm":       true,
		})
		if text != readOnlyBlockedMessage {
			t.Errorf("update_ups_config in read-only mode = %q, want %q", text, readOnlyBlockedMessage)
		}
		if fixture.runner.callCount() != before {
			t.Errorf("rc.apcupsd called in read-only mode")
		}
	})

	t.Run("network write lock blocks update_ups_config and allows get_ups_config", func(t *testing.T) {
		_, cs, _, fixture := setupMCPUPSConfigEnv(t, true, false, true, nil)

		res, text := callToolJSON(t, cs, "get_ups_config", nil)
		if res.IsError || !strings.Contains(text, `"ups_cable": "usb"`) {
			t.Fatalf("get_ups_config failed under network write lock: %s", text)
		}

		before := fixture.runner.callCount()
		_, text = callToolJSON(t, cs, "update_ups_config", map[string]any{
			"battery_level": 20,
			"confirm":       true,
		})
		if text != writesLockedBlockedMessage {
			t.Errorf("update_ups_config under write lock = %q, want %q", text, writesLockedBlockedMessage)
		}
		if fixture.runner.callCount() != before {
			t.Errorf("rc.apcupsd called under write lock")
		}
	})

	t.Run("per-tool policies hidden, read_only, ask, allow, and default", func(t *testing.T) {
		policies := map[string]domain.ToolPolicyValue{
			"get_ups_config":    domain.PolicyHidden,
			"update_ups_config": domain.PolicyReadOnly,
		}
		_, cs, store, _ := setupMCPUPSConfigEnv(t, true, false, false, policies)

		// PolicyHidden hides get_ups_config from ListTools and rejects CallTool.
		toolsRes, err := cs.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatalf("ListTools failed: %v", err)
		}
		for _, tool := range toolsRes.Tools {
			if tool.Name == "get_ups_config" {
				t.Errorf("hidden tool get_ups_config should not appear in ListTools")
			}
		}
		if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "get_ups_config"}); err == nil {
			t.Errorf("calling hidden tool get_ups_config should fail")
		}

		// PolicyReadOnly blocks update_ups_config.
		_, text := callToolJSON(t, cs, "update_ups_config", map[string]any{
			"battery_level": 20,
			"confirm":       true,
		})
		if !strings.Contains(text, "set to read-only") {
			t.Errorf("expected PolicyReadOnly message, got: %q", text)
		}

		// PolicyAsk requires confirm=true, then succeeds.
		store.Replace(map[string]domain.ToolPolicyValue{
			"update_ups_config": domain.PolicyAsk,
		})
		_, text = callToolJSON(t, cs, "update_ups_config", map[string]any{
			"battery_level": 20,
		})
		if !strings.Contains(text, "confirm=true") {
			t.Errorf("expected PolicyAsk confirm prompt, got: %q", text)
		}
		_, text = callToolJSON(t, cs, "update_ups_config", map[string]any{
			"battery_level": 20,
			"confirm":       true,
		})
		var got dto.UPSConfig
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("expected PolicyAsk + confirm=true to succeed, got: %q (err=%v)", text, err)
		}
		if got.BatteryLevel != 20 {
			t.Errorf("battery_level = %d, want 20", got.BatteryLevel)
		}

		// PolicyAllow bypasses confirm=false.
		store.Replace(map[string]domain.ToolPolicyValue{
			"update_ups_config": domain.PolicyAllow,
		})
		_, text = callToolJSON(t, cs, "update_ups_config", map[string]any{
			"battery_level": 30,
			"confirm":       false,
		})
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("expected PolicyAllow to bypass confirm, got: %q (err=%v)", text, err)
		}
		if got.BatteryLevel != 30 {
			t.Errorf("battery_level = %d, want 30", got.BatteryLevel)
		}

		// PolicyDefault restores confirm=true gate.
		store.Replace(map[string]domain.ToolPolicyValue{
			"update_ups_config": domain.PolicyDefault,
		})
		_, text = callToolJSON(t, cs, "update_ups_config", map[string]any{
			"battery_level": 35,
			"confirm":       false,
		})
		if !strings.Contains(text, "confirm=true") {
			t.Errorf("expected PolicyDefault confirm prompt, got: %q", text)
		}
	})
}

func TestMCPUPSConfig_ControllerSharingAndRaceSafe(t *testing.T) {
	t.Run("api server cache provider shares the exact same controller pointer", func(t *testing.T) {
		ctx := &domain.Context{
			Hub:    domain.NewEventBus(8),
			Config: domain.Config{Version: "test", Port: 8043},
		}
		apiSrv := api.NewServer(ctx)
		t.Cleanup(apiSrv.Stop)

		mcpSrv := NewServer(ctx, apiSrv)
		if mcpSrv.GetUPSConfigController() != apiSrv.GetUPSConfigController() {
			t.Fatalf("MCP controller %p != API controller %p", mcpSrv.GetUPSConfigController(), apiSrv.GetUPSConfigController())
		}
	})

	t.Run("non-api cache provider initializes a single shared controller safely", func(t *testing.T) {
		server := NewServer(&domain.Context{Config: domain.Config{Version: "test", Port: 8043}}, newMockCacheProvider())

		first := server.GetUPSConfigController()
		second := server.GetUPSConfigController()
		if first == nil || first != second {
			t.Fatalf("expected identical non-nil controller across calls: first=%p second=%p", first, second)
		}

		server.SetUPSConfigController(nil)

		const goroutines = 16
		results := make([]*controllers.UPSConfigController, goroutines)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range goroutines {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				results[idx] = server.GetUPSConfigController()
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
	})

	t.Run("api-backed mcp server re-fetches shared controller after SetUPSConfigController(nil)", func(t *testing.T) {
		ctx := &domain.Context{
			Hub:    domain.NewEventBus(8),
			Config: domain.Config{Version: "test", Port: 8043},
		}
		apiSrv := api.NewServer(ctx)
		t.Cleanup(apiSrv.Stop)

		mcpSrv := NewServer(ctx, apiSrv)
		mcpSrv.SetUPSConfigController(nil)
		if got := mcpSrv.GetUPSConfigController(); got != apiSrv.GetUPSConfigController() {
			t.Fatalf("lazy api-backed controller %p != api controller %p", got, apiSrv.GetUPSConfigController())
		}
	})
}

func TestMCPUPSConfig_CredentialMaskingAndSchemaHelper(t *testing.T) {
	t.Run("masks pcnet and snmp credentials in get and update and supports round-trip", func(t *testing.T) {
		_, cs, _, fixture := setupMCPUPSConfigEnv(t, true, false, false, nil)

		res, text := callToolJSON(t, cs, "update_ups_config", map[string]any{
			"ups_type": "pcnet",
			"device":   "192.168.1.10:apc:secretpass",
			"confirm":  true,
		})
		if res.IsError {
			t.Fatalf("update_ups_config pcnet failed: %s", text)
		}
		if strings.Contains(text, "secretpass") {
			t.Fatalf("update_ups_config leaked pcnet passphrase: %s", text)
		}
		var got dto.UPSConfig
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("decode update: %v", err)
		}
		if got.Device != "192.168.1.10:apc:[REDACTED]" {
			t.Fatalf("device = %q, want 192.168.1.10:apc:[REDACTED]", got.Device)
		}

		// GET returns masked credential too.
		getRes, getText := callToolJSON(t, cs, "get_ups_config", nil)
		if getRes.IsError || strings.Contains(getText, "secretpass") {
			t.Fatalf("get_ups_config error or leaked secret: %s", getText)
		}

		// Round-trip echoing masked device preserves real secret on disk.
		rtRes, rtText := callToolJSON(t, cs, "update_ups_config", map[string]any{
			"device":        "192.168.1.10:apc:[REDACTED]",
			"battery_level": 18,
			"confirm":       true,
		})
		if rtRes.IsError {
			t.Fatalf("round-trip update failed: %s", rtText)
		}
		confRaw, err := os.ReadFile(fixture.confPath)
		if err != nil {
			t.Fatalf("read conf: %v", err)
		}
		if !strings.Contains(string(confRaw), "DEVICE 192.168.1.10:apc:secretpass") {
			t.Fatalf("apcupsd.conf lost real pcnet secret:\n%s", string(confRaw))
		}

		// Bogus [REDACTED] fails with IsError.
		badRes, _ := callToolJSON(t, cs, "update_ups_config", map[string]any{
			"device":  "10.0.0.1:apc:[REDACTED]",
			"confirm": true,
		})
		if !badRes.IsError {
			t.Fatalf("expected IsError for mismatched [REDACTED] placeholder")
		}

		// SNMP IPv6 credential masking.
		snmpRes, snmpText := callToolJSON(t, cs, "update_ups_config", map[string]any{
			"ups_type": "snmp",
			"device":   "[2001:db8::5]:161:APC:mycommunity",
			"confirm":  true,
		})
		if snmpRes.IsError || strings.Contains(snmpText, "mycommunity") {
			t.Fatalf("snmp update failed or leaked secret: %s", snmpText)
		}
		if err := json.Unmarshal([]byte(snmpText), &got); err != nil {
			t.Fatalf("decode snmp update: %v", err)
		}
		if got.Device != "[2001:db8::5]:161:APC:[REDACTED]" {
			t.Fatalf("snmp device = %q, want [2001:db8::5]:161:APC:[REDACTED]", got.Device)
		}
	})

	t.Run("stripRequiredField removes target while preserving other fields", func(t *testing.T) {
		if got := stripRequiredField(nil, "override_ups_capacity"); len(got) != 0 {
			t.Errorf("got %v, want empty", got)
		}
		got := stripRequiredField([]string{"enabled", "override_ups_capacity", "confirm"}, "override_ups_capacity")
		if !slices.Equal(got, []string{"enabled", "confirm"}) {
			t.Errorf("got %v, want [enabled confirm]", got)
		}
	})
}
