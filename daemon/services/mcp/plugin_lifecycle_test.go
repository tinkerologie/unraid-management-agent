package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/api"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/plugininventory"
)

type pluginMCPFixture struct {
	runtimeDir    string
	bootDir       string
	candidateDir  string
	osVersionPath string
	resolver      plugininventory.Resolver
}

func newPluginMCPFixture(t *testing.T) *pluginMCPFixture {
	t.Helper()
	root := t.TempDir()
	runtimeDir := filepath.Join(root, "var-log-plugins")
	bootDir := filepath.Join(root, "boot-config-plugins")
	candidateDir := filepath.Join(root, "tmp-plugins")
	osVersionPath := filepath.Join(root, "unraid-version")

	for _, dir := range []string{runtimeDir, bootDir, candidateDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	if err := os.WriteFile(osVersionPath, []byte(`version="7.4.0"`+"\n"), 0o644); err != nil {
		t.Fatalf("write os version: %v", err)
	}

	return &pluginMCPFixture{
		runtimeDir:    runtimeDir,
		bootDir:       bootDir,
		candidateDir:  candidateDir,
		osVersionPath: osVersionPath,
		resolver: plugininventory.Resolver{
			RuntimeDir:    runtimeDir,
			CandidateDir:  candidateDir,
			OSVersionPath: osVersionPath,
		},
	}
}

func (f *pluginMCPFixture) installManifest(t *testing.T, filename, name, version, pluginURL string) {
	t.Helper()
	manifest := fmt.Sprintf(`<?xml version="1.0" standalone="yes"?>
<PLUGIN name="%s" author="Tester" version="%s" pluginURL="%s">
</PLUGIN>
`, name, version, pluginURL)
	bootPath := filepath.Join(f.bootDir, filename)
	if err := os.WriteFile(bootPath, []byte(manifest), 0o644); err != nil {
		t.Fatalf("write manifest %s: %v", filename, err)
	}
	linkPath := filepath.Join(f.runtimeDir, filename)
	_ = os.Remove(linkPath)
	if err := os.Symlink(bootPath, linkPath); err != nil {
		t.Fatalf("symlink %s: %v", filename, err)
	}
}

func (f *pluginMCPFixture) addCandidate(t *testing.T, filename, name, version, minOS string) {
	t.Helper()
	minAttr := ""
	if minOS != "" {
		minAttr = fmt.Sprintf(` min="%s"`, minOS)
	}
	manifest := fmt.Sprintf(`<?xml version="1.0" standalone="yes"?>
<PLUGIN name="%s" author="Tester" version="%s"%s>
</PLUGIN>
`, name, version, minAttr)
	if err := os.WriteFile(filepath.Join(f.candidateDir, filename), []byte(manifest), 0o644); err != nil {
		t.Fatalf("write candidate %s: %v", filename, err)
	}
}

func newTestPluginLifecycleService(t *testing.T, fix *pluginMCPFixture, runner controllers.PluginStreamRunner) *controllers.PluginLifecycleService {
	t.Helper()
	if runner == nil {
		runner = func(_ context.Context, onLine func(string, bool), _ string, args ...string) error {
			onLine("executed: "+strings.Join(args, " "), false)
			return nil
		}
	}
	svc := controllers.NewPluginLifecycleService(controllers.PluginLifecycleOptions{
		Resolver: &fix.resolver,
		Runner:   runner,
		DownloadManifest: func(_ context.Context, rawURL, filename string) (string, func(), error) {
			dir := t.TempDir()
			localPath := filepath.Join(dir, filename)
			name := strings.TrimSuffix(filename, filepath.Ext(filename))
			manifest := fmt.Sprintf(`<PLUGIN name=%q version="2026.01.01" pluginURL=%q/>`, name, rawURL)
			if err := os.WriteFile(localPath, []byte(manifest), 0o600); err != nil {
				return "", nil, err
			}
			return localPath, func() { _ = os.RemoveAll(dir) }, nil
		},
		LookupIP: func(_ context.Context, _ string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("93.184.216.34")}, nil
		},
		Slot: make(chan struct{}, 1),
	})
	t.Cleanup(svc.Close)
	return svc
}

func mountMCPTestServerWithPluginLifecycle(
	t *testing.T,
	config domain.Config,
	policies *domain.ToolPolicyStore,
	service *controllers.PluginLifecycleService,
) (*httptest.Server, *api.Server) {
	t.Helper()
	config.Version = "test-1.0.0"
	config.Port = 8043
	ctx := &domain.Context{Config: config, Hub: domain.NewEventBus(64)}

	apiServer := api.NewServer(ctx)
	if service != nil {
		apiServer.SetPluginLifecycleService(service)
	}
	mcpServer := NewServer(ctx, apiServer)
	mcpServer.SetNetworkWriteLock(ctx.WritesLocked())
	mcpServer.SetToolPolicyStore(policies)
	if err := mcpServer.Initialize(); err != nil {
		t.Fatalf("Initialize() failed: %v", err)
	}
	apiServer.RegisterMCPRoutes(mcpServer.GetHTTPHandler())
	apiServer.RegisterMCPStatelessRoute(mcpServer.GetStatelessHTTPHandler())

	ts := httptest.NewServer(apiServer.GetRouter())
	t.Cleanup(func() {
		ts.Close()
		apiServer.Stop()
	})
	return ts, apiServer
}

func waitForMCPOperationTerminal(t *testing.T, session *mcp.ClientSession, opID string) dto.PluginOperation {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		result, content := callToolJSON(t, session, "get_plugin_operation", map[string]any{"operation_id": opID})
		if result.IsError {
			t.Fatalf("get_plugin_operation(%s) failed: %s", opID, content)
		}
		var op dto.PluginOperation
		if err := json.Unmarshal([]byte(content), &op); err != nil {
			t.Fatalf("unmarshal operation: %v (%s)", err, content)
		}
		if op.Status != dto.PluginOperationStatusRunning {
			return op
		}
		if time.Now().After(deadline) {
			t.Fatalf("operation %s did not finish in time: %+v", opID, op)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPluginLifecycleMCPUsesAPIService(t *testing.T) {
	ctx := &domain.Context{Config: domain.Config{WebSocketDisabled: true}}
	apiServer := api.NewServer(ctx)
	t.Cleanup(apiServer.Stop)

	svc := apiServer.PluginLifecycle()
	mcpServer := NewServer(ctx, apiServer)
	if svc == nil || mcpServer.pluginLifecycleService != svc {
		t.Fatal("REST and MCP do not share the same PluginLifecycleService instance")
	}
}

func TestPluginLifecycleMCPReadToolsWorkInReadOnlyAndWritesLocked(t *testing.T) {
	fix := newPluginMCPFixture(t)
	svc := newTestPluginLifecycleService(t, fix, nil)
	op, err := svc.InstallPlugin(t.Context(), "https://plugins.example.com/demo.plg", false)
	if err != nil {
		t.Fatalf("seed InstallPlugin: %v", err)
	}

	server := NewServer(&domain.Context{ReadOnly: true}, newMockCacheProvider())
	server.SetNetworkWriteLock(true)
	server.SetPluginLifecycleService(svc)
	if err := server.Initialize(); err != nil {
		t.Fatal(err)
	}
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	tools, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"list_plugin_operations", "get_plugin_operation"} {
		if !slices.ContainsFunc(tools.Tools, func(tool *mcp.Tool) bool {
			return tool.Name == name && tool.Annotations != nil && tool.Annotations.ReadOnlyHint
		}) {
			t.Fatalf("%s is unavailable or not annotated readOnlyHint=true", name)
		}
	}

	// List operations succeeds under read-only and write lock.
	listRes, listText := callToolJSON(t, cs, "list_plugin_operations", nil)
	if listRes.IsError {
		t.Fatalf("list_plugin_operations returned error: %s", listText)
	}
	var opList dto.PluginOperationList
	if err := json.Unmarshal([]byte(listText), &opList); err != nil || opList.TotalCount != 1 || opList.Operations[0].ID != op.ID {
		t.Fatalf("unexpected operation list: %+v, err=%v, raw=%s", opList, err, listText)
	}

	// Get operation accepts both "id" and "operation_id".
	for _, argKey := range []string{"id", "operation_id"} {
		getRes, getText := callToolJSON(t, cs, "get_plugin_operation", map[string]any{argKey: op.ID})
		if getRes.IsError {
			t.Fatalf("get_plugin_operation(%s) returned error: %s", argKey, getText)
		}
		var got dto.PluginOperation
		if err := json.Unmarshal([]byte(getText), &got); err != nil || got.ID != op.ID {
			t.Fatalf("get_plugin_operation(%s) = %+v, err=%v", argKey, got, err)
		}
	}

	// Missing operation returns structured error.
	errRes, errText := callToolJSON(t, cs, "get_plugin_operation", map[string]any{"id": "plgop_missing"})
	var errBody dto.PluginOperationErrorResponse
	if !errRes.IsError || json.Unmarshal([]byte(errText), &errBody) != nil || errBody.Code != "operation_not_found" {
		t.Fatalf("expected operation_not_found error, got isError=%v body=%s", errRes.IsError, errText)
	}

	// Empty ID returns structured invalid_request error.
	emptyRes, emptyText := callToolJSON(t, cs, "get_plugin_operation", map[string]any{})
	var emptyBody dto.PluginOperationErrorResponse
	if !emptyRes.IsError || json.Unmarshal([]byte(emptyText), &emptyBody) != nil || emptyBody.Code != "invalid_request" {
		t.Fatalf("expected invalid_request for empty id, got isError=%v body=%s", emptyRes.IsError, emptyText)
	}

	// Conflicting id and operation_id returns structured invalid_request error.
	conflictRes, conflictText := callToolJSON(t, cs, "get_plugin_operation", map[string]any{
		"id":           "plgop_one",
		"operation_id": "plgop_two",
	})
	var conflictBody dto.PluginOperationErrorResponse
	if !conflictRes.IsError || json.Unmarshal([]byte(conflictText), &conflictBody) != nil || conflictBody.Code != "invalid_request" {
		t.Fatalf("expected invalid_request for conflicting ids, got isError=%v body=%s", conflictRes.IsError, conflictText)
	}
}

func TestPluginLifecycleMCPAuthAndPolicyEnforcement(t *testing.T) {
	const (
		token  = "test-plugin-api-token"
		secret = "mcp_plugin_secret_1234567890abcdef" // pragma: allowlist secret (synthetic test credential)
	)

	controlCases := []struct {
		tool        string
		destructive bool
		baseArgs    map[string]any
	}{
		{
			tool:        "install_plugin",
			destructive: true,
			baseArgs:    map[string]any{"url": "https://plugins.example.com/fresh.plg"},
		},
		{
			tool:        "update_plugin",
			destructive: true,
			baseArgs:    map[string]any{"name": "alpha"},
		},
		{
			tool:        "update_all_plugins",
			destructive: true,
			baseArgs:    map[string]any{},
		},
		{
			tool:        "remove_plugin",
			destructive: true,
			baseArgs:    map[string]any{"name": "alpha"},
		},
		{
			tool:        "cancel_plugin_operation",
			destructive: false,
			baseArgs:    map[string]any{"operation_id": "plgop_nonexistent"},
		},
	}

	newFixtureService := func(t *testing.T) *controllers.PluginLifecycleService {
		t.Helper()
		fix := newPluginMCPFixture(t)
		fix.installManifest(t, "alpha.plg", "alpha", "2026.01.01", "https://plugins.example.com/alpha.plg")
		fix.addCandidate(t, "alpha.plg", "alpha", "2026.02.01", "7.0.0")
		return newTestPluginLifecycleService(t, fix, nil)
	}

	cloneArgs := func(src map[string]any, extra map[string]any) map[string]any {
		out := make(map[string]any, len(src)+len(extra))
		for k, v := range src {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}

	for _, tc := range controlCases {
		t.Run(tc.tool, func(t *testing.T) {
			t.Run("unauthenticated HTTP rejected even with ALLOW_UNAUTHENTICATED_WRITES", func(t *testing.T) {
				svc := newFixtureService(t)
				ts, _ := mountMCPTestServerWithPluginLifecycle(t, domain.Config{AllowUnauthenticatedWrites: true}, nil, svc)
				session := connectMCPHTTP(t, ts, "/mcp-stateless", "", "2026-07-28")
				res, text := callToolJSON(t, session, tc.tool, cloneArgs(tc.baseArgs, map[string]any{"confirm": true}))
				var errResp dto.PluginOperationErrorResponse
				if !res.IsError || json.Unmarshal([]byte(text), &errResp) != nil || errResp.Code != "credential_required" {
					t.Fatalf("expected credential_required error, got isError=%v text=%s", res.IsError, text)
				}
			})

			t.Run("STDIO / in-process transport rejected with credential_required", func(t *testing.T) {
				svc := newFixtureService(t)
				server := NewServer(&domain.Context{}, newMockCacheProvider())
				server.SetPluginLifecycleService(svc)
				if err := server.Initialize(); err != nil {
					t.Fatal(err)
				}
				session, cleanup := connectClientToServer(t, server)
				defer cleanup()
				res, text := callToolJSON(t, session, tc.tool, cloneArgs(tc.baseArgs, map[string]any{"confirm": true}))
				var errResp dto.PluginOperationErrorResponse
				if !res.IsError || json.Unmarshal([]byte(text), &errResp) != nil || errResp.Code != "credential_required" {
					t.Fatalf("expected credential_required for STDIO, got isError=%v text=%s", res.IsError, text)
				}
			})

			t.Run("network write lock blocks unauthenticated connect secret", func(t *testing.T) {
				svc := newFixtureService(t)
				ts, _ := mountMCPTestServerWithPluginLifecycle(t, domain.Config{MCPConnectSecret: secret}, nil, svc)
				session := connectMCPHTTP(t, ts, "/mcp/"+secret, "", "2025-11-25")
				_, text := callToolJSON(t, session, tc.tool, cloneArgs(tc.baseArgs, map[string]any{"confirm": true}))
				if !strings.Contains(text, writesLockedBlockedMessage) {
					t.Fatalf("expected network write lock message, got: %s", text)
				}
			})

			t.Run("MCP read-only mode blocks even with valid bearer", func(t *testing.T) {
				svc := newFixtureService(t)
				ts, _ := mountMCPTestServerWithPluginLifecycle(t, domain.Config{APIToken: token, ReadOnly: true}, nil, svc)
				session := connectMCPHTTP(t, ts, "/mcp-stateless", token, "2026-07-28")
				_, text := callToolJSON(t, session, tc.tool, cloneArgs(tc.baseArgs, map[string]any{"confirm": true}))
				if !strings.Contains(text, readOnlyBlockedMessage) {
					t.Fatalf("expected read-only blocked message, got: %s", text)
				}
			})

			t.Run("per-tool PolicyReadOnly blocks", func(t *testing.T) {
				svc := newFixtureService(t)
				policies := domain.NewToolPolicyStore(t.TempDir(), map[string]domain.ToolPolicyValue{
					tc.tool: domain.PolicyReadOnly,
				})
				ts, _ := mountMCPTestServerWithPluginLifecycle(t, domain.Config{APIToken: token}, policies, svc)
				session := connectMCPHTTP(t, ts, "/mcp-stateless", token, "2026-07-28")
				_, text := callToolJSON(t, session, tc.tool, cloneArgs(tc.baseArgs, map[string]any{"confirm": true}))
				if !strings.Contains(text, "set to read-only") {
					t.Fatalf("expected per-tool read-only message, got: %s", text)
				}
			})

			t.Run("per-tool PolicyHidden hides from ListTools and rejects CallTool", func(t *testing.T) {
				svc := newFixtureService(t)
				policies := domain.NewToolPolicyStore(t.TempDir(), map[string]domain.ToolPolicyValue{
					tc.tool: domain.PolicyHidden,
				})
				ts, _ := mountMCPTestServerWithPluginLifecycle(t, domain.Config{APIToken: token}, policies, svc)
				session := connectMCPHTTP(t, ts, "/mcp-stateless", token, "2026-07-28")
				toolsRes, err := session.ListTools(t.Context(), nil)
				if err != nil {
					t.Fatalf("ListTools: %v", err)
				}
				if slices.ContainsFunc(toolsRes.Tools, func(tool *mcp.Tool) bool { return tool.Name == tc.tool }) {
					t.Fatalf("hidden tool %s was returned by ListTools", tc.tool)
				}
				if _, err := session.CallTool(t.Context(), &mcp.CallToolParams{
					Name:      tc.tool,
					Arguments: cloneArgs(tc.baseArgs, map[string]any{"confirm": true}),
				}); err == nil {
					t.Fatalf("expected CallTool for hidden tool %s to fail", tc.tool)
				}
			})

			t.Run("PolicyDefault confirm gate matches destructive flag", func(t *testing.T) {
				svc := newFixtureService(t)
				ts, _ := mountMCPTestServerWithPluginLifecycle(t, domain.Config{APIToken: token}, nil, svc)
				session := connectMCPHTTP(t, ts, "/mcp-stateless", token, "2026-07-28")
				res, text := callToolJSON(t, session, tc.tool, cloneArgs(tc.baseArgs, nil))
				if tc.destructive {
					if !strings.Contains(text, "confirm=true") {
						t.Fatalf("destructive tool %s under default policy did not require confirm=true: %s", tc.tool, text)
					}
				} else {
					// cancel_plugin_operation reaches the service without confirm=true and returns operation_not_found
					var errResp dto.PluginOperationErrorResponse
					if !res.IsError || json.Unmarshal([]byte(text), &errResp) != nil || errResp.Code != "operation_not_found" {
						t.Fatalf("non-destructive tool %s should reach service without confirm=true, got isError=%v text=%s", tc.tool, res.IsError, text)
					}
				}
			})

			t.Run("PolicyAsk requires confirm=true and proceeds with confirm=true", func(t *testing.T) {
				svc := newFixtureService(t)
				policies := domain.NewToolPolicyStore(t.TempDir(), map[string]domain.ToolPolicyValue{
					tc.tool: domain.PolicyAsk,
				})
				ts, _ := mountMCPTestServerWithPluginLifecycle(t, domain.Config{APIToken: token}, policies, svc)
				session := connectMCPHTTP(t, ts, "/mcp-stateless", token, "2026-07-28")
				_, text := callToolJSON(t, session, tc.tool, cloneArgs(tc.baseArgs, nil))
				if !strings.Contains(text, "confirm=true") {
					t.Fatalf("tool %s under PolicyAsk did not require confirm=true: %s", tc.tool, text)
				}
				res, text := callToolJSON(t, session, tc.tool, cloneArgs(tc.baseArgs, map[string]any{"confirm": true}))
				if strings.Contains(text, "confirm=true") {
					t.Fatalf("tool %s under PolicyAsk with confirm=true was still gated: %s", tc.tool, text)
				}
				if tc.destructive {
					if res.IsError {
						t.Fatalf("tool %s under PolicyAsk with confirm=true failed: %s", tc.tool, text)
					}
					var accepted dto.PluginOperationAccepted
					if err := json.Unmarshal([]byte(text), &accepted); err != nil || accepted.OperationID == "" {
						t.Fatalf("tool %s under PolicyAsk with confirm=true did not start op: %s", tc.tool, text)
					}
					waitForMCPOperationTerminal(t, session, accepted.OperationID)
				}
			})

			t.Run("PolicyAllow bypasses confirm gate", func(t *testing.T) {
				svc := newFixtureService(t)
				policies := domain.NewToolPolicyStore(t.TempDir(), map[string]domain.ToolPolicyValue{
					tc.tool: domain.PolicyAllow,
				})
				ts, _ := mountMCPTestServerWithPluginLifecycle(t, domain.Config{APIToken: token}, policies, svc)
				session := connectMCPHTTP(t, ts, "/mcp-stateless", token, "2026-07-28")
				res, text := callToolJSON(t, session, tc.tool, cloneArgs(tc.baseArgs, nil))
				if strings.Contains(text, "confirm=true") {
					t.Fatalf("tool %s under PolicyAllow should bypass confirm=true: %s", tc.tool, text)
				}
				if tc.destructive {
					if res.IsError {
						t.Fatalf("tool %s under PolicyAllow failed unexpectedly: %s", tc.tool, text)
					}
					var accepted dto.PluginOperationAccepted
					if err := json.Unmarshal([]byte(text), &accepted); err != nil || !accepted.Success || accepted.OperationID == "" {
						t.Fatalf("tool %s under PolicyAllow did not start operation: %s", tc.tool, text)
					}
					waitForMCPOperationTerminal(t, session, accepted.OperationID)
				}
			})
		})
	}
}

func TestPluginLifecycleMCPEndToEndInstallUpdateRemoveBatchAndCancel(t *testing.T) {
	const token = "e2e-plugin-bearer-token"

	t.Run("install update remove and error mapping", func(t *testing.T) {
		fix := newPluginMCPFixture(t)
		fix.installManifest(t, "alpha.plg", "alpha", "2026.01.01", "https://plugins.example.com/alpha.plg")
		fix.addCandidate(t, "alpha.plg", "alpha", "2026.02.01", "9.9.9") // incompatible with 7.4.0
		fix.installManifest(t, "unraid-management-agent.plg", "unraid-management-agent", "2026.12.01", "https://plugins.example.com/unraid-management-agent.plg")

		svc := newTestPluginLifecycleService(t, fix, nil)
		ts, _ := mountMCPTestServerWithPluginLifecycle(t, domain.Config{APIToken: token}, nil, svc)
		session := connectMCPHTTP(t, ts, "/mcp-stateless", token, "2026-07-28")

		// 1. Install new plugin succeeds and completes.
		res, text := callToolJSON(t, session, "install_plugin", map[string]any{
			"url":     "https://plugins.example.com/newtool.plg",
			"confirm": true,
		})
		if res.IsError {
			t.Fatalf("install_plugin failed: %s", text)
		}
		var accepted dto.PluginOperationAccepted
		if err := json.Unmarshal([]byte(text), &accepted); err != nil || accepted.OperationID == "" || accepted.Operation.Action != dto.PluginOperationActionInstall {
			t.Fatalf("unexpected install response: %s", text)
		}
		done := waitForMCPOperationTerminal(t, session, accepted.OperationID)
		if done.Status != dto.PluginOperationStatusSucceeded {
			t.Fatalf("install op status = %s, want succeeded (%+v)", done.Status, done)
		}

		// 2. Duplicate install without forced fails with plugin_already_installed.
		dupRes, dupText := callToolJSON(t, session, "install_plugin", map[string]any{
			"url":     "https://plugins.example.com/alpha.plg",
			"confirm": true,
		})
		var errResp dto.PluginOperationErrorResponse
		if !dupRes.IsError || json.Unmarshal([]byte(dupText), &errResp) != nil || errResp.Code != "plugin_already_installed" {
			t.Fatalf("expected plugin_already_installed, got isError=%v text=%s", dupRes.IsError, dupText)
		}

		// 3. Incompatible single update blocked with and without force.
		blockedRes, blockedText := callToolJSON(t, session, "update_plugin", map[string]any{
			"name":    "alpha",
			"confirm": true,
		})
		if !blockedRes.IsError || json.Unmarshal([]byte(blockedText), &errResp) != nil || errResp.Code != "plugin_update_blocked" {
			t.Fatalf("expected plugin_update_blocked, got isError=%v text=%s", blockedRes.IsError, blockedText)
		}
		forceRes, forceText := callToolJSON(t, session, "update_plugin", map[string]any{
			"name":    "alpha",
			"force":   true,
			"confirm": true,
		})
		if !forceRes.IsError || json.Unmarshal([]byte(forceText), &errResp) != nil || errResp.Code != "plugin_update_blocked" {
			t.Fatalf("expected plugin_update_blocked with force=true, got isError=%v text=%s", forceRes.IsError, forceText)
		}

		fix.addCandidate(t, "alpha.plg", "alpha", "2026.02.01", "7.0.0")
		updRes, updText := callToolJSON(t, session, "update_plugin", map[string]any{"name": "alpha", "confirm": true})
		if updRes.IsError {
			t.Fatalf("update_plugin failed: %s", updText)
		}
		var updAccepted dto.PluginOperationAccepted
		if err := json.Unmarshal([]byte(updText), &updAccepted); err != nil || updAccepted.Operation.Action != dto.PluginOperationActionUpdate {
			t.Fatalf("unexpected update response: %s", updText)
		}
		done = waitForMCPOperationTerminal(t, session, updAccepted.OperationID)
		if done.Status != dto.PluginOperationStatusSucceeded {
			t.Fatalf("update op status = %s, want succeeded", done.Status)
		}

		// 4. Protected plugin removal rejected with protected_plugin.
		protRes, protText := callToolJSON(t, session, "remove_plugin", map[string]any{
			"name":    "unraid-management-agent",
			"confirm": true,
		})
		if !protRes.IsError || json.Unmarshal([]byte(protText), &errResp) != nil || errResp.Code != "protected_plugin" {
			t.Fatalf("expected protected_plugin, got isError=%v text=%s", protRes.IsError, protText)
		}

		// 5. Remove installed user plugin succeeds.
		remRes, remText := callToolJSON(t, session, "remove_plugin", map[string]any{
			"name":    "alpha",
			"confirm": true,
		})
		if remRes.IsError {
			t.Fatalf("remove_plugin failed: %s", remText)
		}
		var remAccepted dto.PluginOperationAccepted
		if err := json.Unmarshal([]byte(remText), &remAccepted); err != nil || remAccepted.Operation.Action != dto.PluginOperationActionRemove {
			t.Fatalf("unexpected remove response: %s", remText)
		}
		done = waitForMCPOperationTerminal(t, session, remAccepted.OperationID)
		if done.Status != dto.PluginOperationStatusSucceeded {
			t.Fatalf("remove op status = %s, want succeeded", done.Status)
		}
	})

	t.Run("update_all_plugins no-op and eligible batch", func(t *testing.T) {
		fix := newPluginMCPFixture(t)
		fix.installManifest(t, "alpha.plg", "alpha", "2026.01.01", "https://plugins.example.com/alpha.plg")
		fix.addCandidate(t, "alpha.plg", "alpha", "2026.02.01", "9.9.9") // incompatible -> skipped

		svc := newTestPluginLifecycleService(t, fix, nil)
		ts, _ := mountMCPTestServerWithPluginLifecycle(t, domain.Config{APIToken: token}, nil, svc)
		session := connectMCPHTTP(t, ts, "/mcp-stateless", token, "2026-07-28")

		// No eligible updates -> synchronous PluginUpdateAllResponse without starting an operation.
		res, text := callToolJSON(t, session, "update_all_plugins", map[string]any{"confirm": true})
		if res.IsError {
			t.Fatalf("update_all_plugins no-op failed: %s", text)
		}
		var noOp dto.PluginUpdateAllResponse
		if err := json.Unmarshal([]byte(text), &noOp); err != nil || !noOp.Success || noOp.Updated != 0 || noOp.Skipped != 1 || len(noOp.Results) != 1 {
			t.Fatalf("unexpected update_all no-op response: %+v, raw=%s", noOp, text)
		}

		// Add eligible plugin -> starts tracked batch operation.
		fix.installManifest(t, "beta.plg", "beta", "2026.01.01", "https://plugins.example.com/beta.plg")
		fix.addCandidate(t, "beta.plg", "beta", "2026.02.01", "7.0.0")
		res, text = callToolJSON(t, session, "update_all_plugins", map[string]any{"confirm": true})
		if res.IsError {
			t.Fatalf("update_all_plugins batch failed: %s", text)
		}
		var accepted dto.PluginOperationAccepted
		if err := json.Unmarshal([]byte(text), &accepted); err != nil || accepted.Operation.Action != dto.PluginOperationActionUpdateAll {
			t.Fatalf("unexpected update_all accepted response: %s", text)
		}
		done := waitForMCPOperationTerminal(t, session, accepted.OperationID)
		if done.Status != dto.PluginOperationStatusSucceeded || len(done.Results) != 2 {
			t.Fatalf("unexpected batch completion: %+v", done)
		}
	})

	t.Run("concurrent conflict includes operation_id and cancel terminates running op", func(t *testing.T) {
		fix := newPluginMCPFixture(t)
		started := make(chan struct{})
		svc := newTestPluginLifecycleService(t, fix, func(ctx context.Context, onLine func(string, bool), _ string, _ ...string) error {
			onLine("starting slow install", false)
			close(started)
			<-ctx.Done()
			return errors.New("cancelled")
		})
		ts, _ := mountMCPTestServerWithPluginLifecycle(t, domain.Config{APIToken: token}, nil, svc)
		session := connectMCPHTTP(t, ts, "/mcp", token, "2025-11-25")

		res, text := callToolJSON(t, session, "install_plugin", map[string]any{
			"url":     "https://plugins.example.com/slow.plg",
			"confirm": true,
		})
		if res.IsError {
			t.Fatalf("install_plugin failed: %s", text)
		}
		var accepted dto.PluginOperationAccepted
		if err := json.Unmarshal([]byte(text), &accepted); err != nil {
			t.Fatalf("unmarshal accepted: %v", err)
		}
		<-started

		// Second concurrent mutation reports operation_in_progress with active operation_id.
		conflictRes, conflictText := callToolJSON(t, session, "install_plugin", map[string]any{
			"url":     "https://plugins.example.com/second.plg",
			"confirm": true,
		})
		var conflictErr dto.PluginOperationErrorResponse
		if !conflictRes.IsError || json.Unmarshal([]byte(conflictText), &conflictErr) != nil ||
			conflictErr.Code != "operation_in_progress" || conflictErr.OperationID != accepted.OperationID {
			t.Fatalf("expected operation_in_progress with operation_id=%s, got isError=%v text=%s", accepted.OperationID, conflictRes.IsError, conflictText)
		}

		// Cancel running operation without confirm=true (non-destructive under default policy).
		cancelRes, cancelText := callToolJSON(t, session, "cancel_plugin_operation", map[string]any{
			"id": accepted.OperationID,
		})
		if cancelRes.IsError {
			t.Fatalf("cancel_plugin_operation failed: %s", cancelText)
		}
		done := waitForMCPOperationTerminal(t, session, accepted.OperationID)
		if done.Status != dto.PluginOperationStatusCancelled {
			t.Fatalf("status = %s, want cancelled", done.Status)
		}

		// Cancelling again returns operation_not_running.
		againRes, againText := callToolJSON(t, session, "cancel_plugin_operation", map[string]any{
			"operation_id": accepted.OperationID,
		})
		var againErr dto.PluginOperationErrorResponse
		if !againRes.IsError || json.Unmarshal([]byte(againText), &againErr) != nil || againErr.Code != "operation_not_running" {
			t.Fatalf("expected operation_not_running, got isError=%v text=%s", againRes.IsError, againText)
		}
	})
}

func TestRequirePluginLifecycleCredentialRejectsNonAdmin(t *testing.T) {
	store := domain.NewTokenStore(t.TempDir())
	opTok, err := store.Create(domain.CreateTokenInput{Name: "op", Role: domain.AuthRoleOperator})
	if err != nil {
		t.Fatalf("Create(operator): %v", err)
	}
	adminTok, err := store.Create(domain.CreateTokenInput{Name: "adm", Role: domain.AuthRoleAdmin})
	if err != nil {
		t.Fatalf("Create(admin): %v", err)
	}

	apiServer := api.NewServer(&domain.Context{Config: domain.Config{Port: 8043, WebSocketDisabled: true}})
	t.Cleanup(apiServer.Stop)
	apiServer.SetTokenStore(store)

	var captured *auth.TokenInfo
	apiServer.RegisterMCPStatelessRoute(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured = auth.TokenInfoFromContext(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}))

	captureTokenInfo := func(bearer string) *auth.TokenInfo {
		captured = nil
		req := httptest.NewRequest(http.MethodPost, "/mcp-stateless", nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		rr := httptest.NewRecorder()
		apiServer.GetRouter().ServeHTTP(rr, req)
		if rr.Code != http.StatusNoContent || captured == nil {
			t.Fatalf("capture TokenInfo failed: code=%d tokenInfo=%v", rr.Code, captured)
		}
		return captured
	}

	opProblem := requirePluginLifecycleCredential(&mcp.CallToolRequest{
		Extra: &mcp.RequestExtra{
			Header:    http.Header{},
			TokenInfo: captureTokenInfo(opTok.Token),
		},
	})
	if opProblem == nil || opProblem.Code != "forbidden" || !strings.Contains(opProblem.Message, "admin role") {
		t.Fatalf("operator requirePluginLifecycleCredential = %+v, want forbidden admin role error", opProblem)
	}

	adminProblem := requirePluginLifecycleCredential(&mcp.CallToolRequest{
		Extra: &mcp.RequestExtra{
			Header:    http.Header{},
			TokenInfo: captureTokenInfo(adminTok.Token),
		},
	})
	if adminProblem != nil {
		t.Fatalf("admin requirePluginLifecycleCredential = %+v, want nil", adminProblem)
	}
}
