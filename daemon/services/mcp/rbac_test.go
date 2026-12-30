package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/agent"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/agent/llm"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/agent/memory"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/agent/tools"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/alerting"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/api"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/watchdog"
)

type httpMCPResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func mountRBACMCPTestServer(
	t *testing.T,
	cfg domain.Config,
	tokenStore *domain.TokenStore,
	policies *domain.ToolPolicyStore,
) (*httptest.Server, *api.Server, *Server) {
	t.Helper()
	cfg.Version = "test-1.0.0"
	cfg.Port = 8043
	ctx := &domain.Context{Config: cfg, Hub: domain.NewEventBus(64)}

	apiServer := api.NewServer(ctx)
	if tokenStore != nil {
		apiServer.SetTokenStore(tokenStore)
	}
	mcpServer := NewServer(ctx, newMockCacheProvider())
	mcpServer.SetNetworkWriteLockFunc(apiServer.WritesLocked)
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
	return ts, apiServer, mcpServer
}

func parseMCPHTTPPayload(t *testing.T, contentType string, body []byte) httpMCPResponse {
	t.Helper()
	trimmed := bytes.TrimSpace(body)
	if strings.HasPrefix(contentType, "text/event-stream") {
		var dataLines []string
		for line := range strings.SplitSeq(string(trimmed), "\n") {
			line = strings.TrimRight(line, "\r")
			if after, ok := strings.CutPrefix(line, "data:"); ok {
				dataLines = append(dataLines, strings.TrimSpace(after))
			}
		}
		if len(dataLines) == 0 {
			t.Fatalf("expected SSE data line, got: %s", string(body))
		}
		trimmed = []byte(dataLines[len(dataLines)-1])
	}
	var parsed httpMCPResponse
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		t.Fatalf("failed to parse MCP response (%s): %v", string(trimmed), err)
	}
	return parsed
}

func doMCPJSONRPC(t *testing.T, client *http.Client, endpointURL, bearer, sessionID string, payload map[string]any) (int, httpMCPResponse) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, endpointURL, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s failed: %v", endpointURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, httpMCPResponse{}
	}
	return resp.StatusCode, parseMCPHTTPPayload(t, resp.Header.Get("Content-Type"), body)
}

func listToolsOverHTTP(t *testing.T, client *http.Client, endpointURL, bearer string, stateful bool) map[string]bool {
	t.Helper()
	sessionID := ""
	if stateful {
		sessionID = doInitializeAndGetSession(t, client, endpointURL, bearer)
	}
	status, parsed := doMCPJSONRPC(t, client, endpointURL, bearer, sessionID, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/list",
		"params":  map[string]any{},
	})
	if status != http.StatusOK {
		t.Fatalf("tools/list HTTP status = %d, want 200", status)
	}
	if parsed.Error != nil {
		t.Fatalf("tools/list JSON-RPC error: %+v", parsed.Error)
	}
	var listRes struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(parsed.Result, &listRes); err != nil {
		t.Fatalf("unmarshal tools/list result: %v", err)
	}
	names := make(map[string]bool, len(listRes.Tools))
	for _, tool := range listRes.Tools {
		names[tool.Name] = true
	}
	return names
}

func callToolOverHTTP(t *testing.T, client *http.Client, endpointURL, bearer string, stateful bool, toolName string, args map[string]any) (bool, string, *struct {
	Code    int
	Message string
}) {
	t.Helper()
	sessionID := ""
	if stateful {
		sessionID = doInitializeAndGetSession(t, client, endpointURL, bearer)
	}
	if args == nil {
		args = map[string]any{}
	}
	status, parsed := doMCPJSONRPC(t, client, endpointURL, bearer, sessionID, map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      toolName,
			"arguments": args,
		},
	})
	if status != http.StatusOK {
		t.Fatalf("tools/call(%s) HTTP status = %d, want 200", toolName, status)
	}
	if parsed.Error != nil {
		return false, "", &struct {
			Code    int
			Message string
		}{Code: parsed.Error.Code, Message: parsed.Error.Message}
	}
	var callRes struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(parsed.Result, &callRes); err != nil {
		t.Fatalf("unmarshal tools/call result: %v", err)
	}
	var text strings.Builder
	for _, c := range callRes.Content {
		text.WriteString(c.Text)
	}
	return callRes.IsError, text.String(), nil
}

// TestMCPToolRBACPolicyCoversAllTools enforces that every registered MCP tool
// has an explicit RBAC policy with canonical domains, no stale entries exist,
// and zero token-CRUD MCP tools are registered.
func TestMCPToolRBACPolicyCoversAllTools(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	listed, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}

	registered := make(map[string]*mcp.Tool, len(listed.Tools))
	for _, tool := range listed.Tools {
		registered[tool.Name] = tool

		// Confirm zero token-CRUD MCP tools exist.
		lower := strings.ToLower(tool.Name)
		if strings.Contains(lower, "token") || strings.Contains(lower, "api_key") || strings.Contains(lower, "auth_") {
			t.Errorf("unexpected auth/token management MCP tool registered: %q (token CRUD must be REST-only)", tool.Name)
		}

		policy, ok := mcpToolRBACPolicies[tool.Name]
		if !ok {
			t.Errorf("registered MCP tool %q is missing from mcpToolRBACPolicies", tool.Name)
			continue
		}
		if policy.level == mcpRBACOperator {
			if len(policy.domains) == 0 {
				t.Errorf("operator MCP tool %q must declare at least one canonical domain", tool.Name)
			}
			for _, d := range policy.domains {
				if !domain.IsCanonicalAuthDomain(d) {
					t.Errorf("MCP tool %q references non-canonical domain %q", tool.Name, d)
				}
			}
		}
		if tool.Name == "get_user_script" {
			// Reads only, but script bodies can contain credentials.
			if policy.level != mcpRBACOperator || !slices.Equal(policy.domains, []string{"scripts"}) {
				t.Errorf("get_user_script policy = %+v, want operator with the scripts domain", policy)
			}
			continue
		}
		// Read-only annotated tools must be mapped as read_only.
		if tool.Annotations != nil && tool.Annotations.ReadOnlyHint && policy.level != mcpRBACReadOnly {
			t.Errorf("read-only annotated tool %q has RBAC level %v, want read_only", tool.Name, policy.level)
		}
	}

	for name := range mcpToolRBACPolicies {
		if _, ok := registered[name]; !ok {
			t.Errorf("mcpToolRBACPolicies contains stale entry %q not registered on MCP server", name)
		}
	}

	// Unknown tools must fail closed as admin-only for non-admin principals.
	roPrincipal := &domain.AuthPrincipal{Role: domain.AuthRoleReadOnly, Source: domain.AuthSourceManagedToken}
	opPrincipal := &domain.AuthPrincipal{Role: domain.AuthRoleOperator, Source: domain.AuthSourceManagedToken}
	adminPrincipal := &domain.AuthPrincipal{Role: domain.AuthRoleAdmin, Source: domain.AuthSourceManagedToken}
	if mcpToolAllowedForPrincipal("unmapped_future_tool", roPrincipal) {
		t.Error("unmapped tool must fail closed for read_only principal")
	}
	if mcpToolAllowedForPrincipal("unmapped_future_tool", opPrincipal) {
		t.Error("unmapped tool must fail closed for operator principal")
	}
	if !mcpToolAllowedForPrincipal("unmapped_future_tool", adminPrincipal) {
		t.Error("unmapped tool should pass RBAC check for admin principal")
	}
}

func TestHTTPMCPRBACRoleAndDomainEnforcement(t *testing.T) {
	store := domain.NewTokenStore(t.TempDir())
	roTok, err := store.Create(domain.CreateTokenInput{Name: "grafana", Role: domain.AuthRoleReadOnly})
	if err != nil {
		t.Fatalf("create read_only token: %v", err)
	}
	dockerOpTok, err := store.Create(domain.CreateTokenInput{Name: "ha-docker", Role: domain.AuthRoleOperator, Domains: []string{"docker"}})
	if err != nil {
		t.Fatalf("create docker operator token: %v", err)
	}
	vmOpTok, err := store.Create(domain.CreateTokenInput{Name: "ha-vm", Role: domain.AuthRoleOperator, Domains: []string{"vm"}})
	if err != nil {
		t.Fatalf("create vm operator token: %v", err)
	}
	upsOpTok, err := store.Create(domain.CreateTokenInput{Name: "ups-op", Role: domain.AuthRoleOperator, Domains: []string{"ups"}})
	if err != nil {
		t.Fatalf("create ups operator token: %v", err)
	}
	systemOpTok, err := store.Create(domain.CreateTokenInput{Name: "sys-op", Role: domain.AuthRoleOperator, Domains: []string{"system"}})
	if err != nil {
		t.Fatalf("create system operator token: %v", err)
	}
	unscopedOpTok, err := store.Create(domain.CreateTokenInput{Name: "ops-all", Role: domain.AuthRoleOperator})
	if err != nil {
		t.Fatalf("create unscoped operator token: %v", err)
	}
	adminTok, err := store.Create(domain.CreateTokenInput{Name: "admin-cli", Role: domain.AuthRoleAdmin})
	if err != nil {
		t.Fatalf("create admin token: %v", err)
	}

	const (
		legacyToken = "legacy-admin-api-token-123456"
		mcpSecret   = "mcp_secret_rbac_test_0123456789abcdef" // pragma: allowlist secret
	)

	transports := []struct {
		name     string
		path     string
		stateful bool
	}{
		{name: "stateful", path: "/mcp", stateful: true},
		{name: "stateless", path: "/mcp-stateless", stateful: false},
	}

	for _, tr := range transports {
		t.Run(tr.name, func(t *testing.T) {
			client := &http.Client{Timeout: 5 * time.Second}
			newEndpoint := func(t *testing.T) string {
				t.Helper()
				ts, _, _ := mountRBACMCPTestServer(t, domain.Config{
					APIToken:         legacyToken,
					MCPConnectSecret: mcpSecret,
				}, store, nil)
				return ts.URL + tr.path
			}

			t.Run("read_only token filters tools/list and blocks writes", func(t *testing.T) {
				endpoint := newEndpoint(t)
				tools := listToolsOverHTTP(t, client, endpoint, roTok.Token, tr.stateful)
				if !tools["get_system_info"] || !tools["list_containers"] {
					t.Error("expected read-only monitoring tools to be visible to read_only token")
				}
				if !tools["system_health_report"] || !tools["run_runbook"] {
					t.Error("expected dual-mode tools system_health_report and run_runbook to remain visible to read_only token")
				}
				for _, disallowed := range []string{
					"container_action",
					"vm_action",
					"array_action",
					"service_action",
					"prepare_community_app_install",
					"install_plugin",
					"update_plugin",
					"update_all_plugins",
					"remove_plugin",
					"cancel_plugin_operation",
					"backup_flash_drive",
					"get_user_script",
				} {
					if tools[disallowed] {
						t.Errorf("disallowed tool %q should be filtered from tools/list for read_only token", disallowed)
					}
				}

				// Read tool succeeds.
				isErr, text, rpcErr := callToolOverHTTP(t, client, endpoint, roTok.Token, tr.stateful, "get_system_info", nil)
				if rpcErr != nil || isErr || !strings.Contains(text, "test-unraid") {
					t.Errorf("get_system_info failed for read_only token: isErr=%v rpcErr=%v text=%s", isErr, rpcErr, text)
				}

				// Write and admin tools rejected with permission error.
				for _, tool := range []string{"container_action", "vm_action", "prepare_community_app_install", "install_plugin", "backup_flash_drive", "get_user_script"} {
					isErr, text, rpcErr := callToolOverHTTP(t, client, endpoint, roTok.Token, tr.stateful, tool, map[string]any{"confirm": true})
					if rpcErr != nil {
						t.Errorf("%s unexpected RPC error: %+v", tool, rpcErr)
					}
					if !isErr || !strings.Contains(strings.ToLower(text), "permission denied") {
						t.Errorf("%s for read_only token: isErr=%v text=%q, want permission denied error", tool, isErr, text)
					}
				}

				// Dual-mode read/dry-run succeeds.
				isErr, text, rpcErr = callToolOverHTTP(t, client, endpoint, roTok.Token, tr.stateful, "system_health_report", map[string]any{})
				if rpcErr != nil || isErr || !strings.Contains(text, `"executed": false`) {
					t.Errorf("system_health_report read-only call failed: isErr=%v rpcErr=%v text=%s", isErr, rpcErr, text)
				}
				isErr, text, rpcErr = callToolOverHTTP(t, client, endpoint, roTok.Token, tr.stateful, "run_runbook", map[string]any{
					"name":    "restart_unhealthy_containers",
					"confirm": false,
				})
				if rpcErr != nil || isErr || !strings.Contains(text, `"executed": false`) {
					t.Errorf("run_runbook dry-run failed: isErr=%v rpcErr=%v text=%s", isErr, rpcErr, text)
				}

				// Dual-mode confirm=true execution is rejected for read_only token.
				isErr, text, rpcErr = callToolOverHTTP(t, client, endpoint, roTok.Token, tr.stateful, "system_health_report", map[string]any{
					"confirm": true,
					"actions": []map[string]any{{"action": "restart_container", "target": "abc123def456"}}, // pragma: allowlist secret
				})
				if rpcErr != nil || !isErr || !strings.Contains(strings.ToLower(text), "permission denied") {
					t.Errorf("system_health_report confirm=true for read_only: isErr=%v rpcErr=%v text=%q", isErr, rpcErr, text)
				}
				isErr, text, rpcErr = callToolOverHTTP(t, client, endpoint, roTok.Token, tr.stateful, "run_runbook", map[string]any{
					"name":    "restart_unhealthy_containers",
					"confirm": true,
				})
				if rpcErr != nil || !isErr || !strings.Contains(strings.ToLower(text), "permission denied") {
					t.Errorf("run_runbook confirm=true for read_only: isErr=%v rpcErr=%v text=%q", isErr, rpcErr, text)
				}
			})

			t.Run("domain-scoped docker operator enforces domain allowlist and blocks admin tools", func(t *testing.T) {
				endpoint := newEndpoint(t)
				tools := listToolsOverHTTP(t, client, endpoint, dockerOpTok.Token, tr.stateful)
				for _, wantVisible := range []string{"get_system_info", "container_action", "update_container", "prepare_community_app_install", "system_health_report", "run_runbook"} {
					if !tools[wantVisible] {
						t.Errorf("expected %q to be visible to docker operator", wantVisible)
					}
				}
				for _, wantHidden := range []string{"vm_action", "array_action", "update_ups_config", "install_plugin", "backup_flash_drive", "get_user_script"} {
					if tools[wantHidden] {
						t.Errorf("expected %q to be filtered from tools/list for docker operator", wantHidden)
					}
				}

				// In-domain docker tool reaches handler (confirm gate or validation, NOT RBAC denial).
				isErr, text, rpcErr := callToolOverHTTP(t, client, endpoint, dockerOpTok.Token, tr.stateful, "update_all_containers", map[string]any{"confirm": false})
				if rpcErr != nil || isErr || strings.Contains(strings.ToLower(text), "permission denied") {
					t.Errorf("in-domain docker tool should pass RBAC: isErr=%v rpcErr=%v text=%q", isErr, rpcErr, text)
				}

				// Out-of-domain and admin tools rejected.
				for _, blocked := range []string{"vm_action", "array_action", "install_plugin", "remove_plugin", "backup_flash_drive"} {
					isErr, text, rpcErr := callToolOverHTTP(t, client, endpoint, dockerOpTok.Token, tr.stateful, blocked, map[string]any{"confirm": true})
					if rpcErr != nil || !isErr || !strings.Contains(strings.ToLower(text), "permission denied") {
						t.Errorf("expected %q to be denied for docker operator: isErr=%v rpcErr=%v text=%q", blocked, isErr, rpcErr, text)
					}
				}

				// Dual-mode system_health_report: docker action passes RBAC, vm action is rejected.
				isErr, text, rpcErr = callToolOverHTTP(t, client, endpoint, dockerOpTok.Token, tr.stateful, "system_health_report", map[string]any{
					"confirm": true,
					"actions": []map[string]any{{"action": "stop_container", "target": "abc123def456"}}, // pragma: allowlist secret
				})
				if rpcErr != nil || isErr || strings.Contains(strings.ToLower(text), "permission denied") || !strings.Contains(text, `"executed": true`) {
					t.Errorf("system_health_report with docker action should pass RBAC for docker operator: isErr=%v rpcErr=%v text=%q", isErr, rpcErr, text)
				}

				isErr, text, rpcErr = callToolOverHTTP(t, client, endpoint, dockerOpTok.Token, tr.stateful, "system_health_report", map[string]any{
					"confirm": true,
					"actions": []map[string]any{{"action": "restart_vm", "target": "win11"}},
				})
				if rpcErr != nil || !isErr || !strings.Contains(strings.ToLower(text), "permission denied") {
					t.Errorf("system_health_report with vm action should be denied for docker operator: isErr=%v rpcErr=%v text=%q", isErr, rpcErr, text)
				}

				isErr, text, rpcErr = callToolOverHTTP(t, client, endpoint, dockerOpTok.Token, tr.stateful, "system_health_report", map[string]any{
					"confirm": true,
					"actions": []map[string]any{{"action": "force_stop_vm", "target": "win11"}},
				})
				if rpcErr != nil || !isErr || !strings.Contains(strings.ToLower(text), "permission denied") {
					t.Errorf("system_health_report with force_stop_vm should be denied for docker operator: isErr=%v rpcErr=%v text=%q", isErr, rpcErr, text)
				}

				// Dual-mode run_runbook: docker runbook allowed for docker operator, rejected for vm operator.
				isErr, text, rpcErr = callToolOverHTTP(t, client, endpoint, dockerOpTok.Token, tr.stateful, "run_runbook", map[string]any{
					"name":    "update_outdated_containers",
					"confirm": true,
					"targets": []string{"abc123def456"}, // pragma: allowlist secret
				})
				if rpcErr != nil || isErr || !strings.Contains(text, `"executed": true`) {
					t.Errorf("run_runbook docker runbook should pass RBAC for docker operator: isErr=%v rpcErr=%v text=%q", isErr, rpcErr, text)
				}

				isErr, text, rpcErr = callToolOverHTTP(t, client, endpoint, vmOpTok.Token, tr.stateful, "run_runbook", map[string]any{
					"name":    "restart_unhealthy_containers",
					"confirm": true,
				})
				if rpcErr != nil || !isErr || !strings.Contains(strings.ToLower(text), "permission denied") {
					t.Errorf("run_runbook docker runbook should be denied for vm operator: isErr=%v rpcErr=%v text=%q", isErr, rpcErr, text)
				}
			})

			t.Run("system-only operator cannot bypass docker/vm domain isolation via dual-mode tools", func(t *testing.T) {
				endpoint := newEndpoint(t)
				for _, action := range []map[string]any{
					{"action": "stop_container", "target": "abc123def456"}, // pragma: allowlist secret
					{"action": "force_stop_vm", "target": "win11"},
				} {
					isErr, text, rpcErr := callToolOverHTTP(t, client, endpoint, systemOpTok.Token, tr.stateful, "system_health_report", map[string]any{
						"confirm": true,
						"actions": []map[string]any{action},
					})
					if rpcErr != nil || !isErr || !strings.Contains(strings.ToLower(text), "permission denied") {
						t.Errorf("system-only operator system_health_report(%v): isErr=%v rpcErr=%v text=%q, want permission denied", action["action"], isErr, rpcErr, text)
					}
				}

				for _, runbook := range []string{"restart_unhealthy_containers", "update_outdated_containers"} {
					isErr, text, rpcErr := callToolOverHTTP(t, client, endpoint, systemOpTok.Token, tr.stateful, "run_runbook", map[string]any{
						"name":    runbook,
						"confirm": true,
					})
					if rpcErr != nil || !isErr || !strings.Contains(strings.ToLower(text), "permission denied") {
						t.Errorf("system-only operator run_runbook(%q): isErr=%v rpcErr=%v text=%q, want permission denied", runbook, isErr, rpcErr, text)
					}
				}
			})

			t.Run("ups domain operator can access update_ups_config but not update_ssh_settings", func(t *testing.T) {
				endpoint := newEndpoint(t)
				tools := listToolsOverHTTP(t, client, endpoint, upsOpTok.Token, tr.stateful)
				if !tools["update_ups_config"] {
					t.Error("expected update_ups_config visible to ups operator")
				}
				if tools["update_ssh_settings"] {
					t.Error("expected update_ssh_settings hidden from ups-only operator")
				}
			})

			t.Run("unscoped operator sees all operator tools but stays blocked from all 6 admin tools", func(t *testing.T) {
				endpoint := newEndpoint(t)
				tools := listToolsOverHTTP(t, client, endpoint, unscopedOpTok.Token, tr.stateful)
				for _, wantVisible := range []string{"container_action", "vm_action", "array_action", "service_action", "update_ups_config", "execute_user_script"} {
					if !tools[wantVisible] {
						t.Errorf("expected operator tool %q visible to unscoped operator", wantVisible)
					}
				}
				adminTools := []string{
					"install_plugin",
					"update_plugin",
					"update_all_plugins",
					"remove_plugin",
					"cancel_plugin_operation",
					"backup_flash_drive",
				}
				for _, adminTool := range adminTools {
					if tools[adminTool] {
						t.Errorf("admin tool %q must be filtered from tools/list for unscoped operator", adminTool)
					}
					isErr, text, rpcErr := callToolOverHTTP(t, client, endpoint, unscopedOpTok.Token, tr.stateful, adminTool, map[string]any{"confirm": true})
					if rpcErr != nil || !isErr || !strings.Contains(strings.ToLower(text), "admin") {
						t.Errorf("admin tool %q for unscoped operator: isErr=%v rpcErr=%v text=%q", adminTool, isErr, rpcErr, text)
					}
				}
			})

			t.Run("admin managed token and legacy API_TOKEN see all tools and pass RBAC for admin tools", func(t *testing.T) {
				endpoint := newEndpoint(t)
				for _, tc := range []struct {
					label string
					tok   string
				}{
					{label: "managed admin", tok: adminTok.Token},
					{label: "legacy API_TOKEN", tok: legacyToken},
				} {
					t.Run(tc.label, func(t *testing.T) {
						tools := listToolsOverHTTP(t, client, endpoint, tc.tok, tr.stateful)
						if !tools["install_plugin"] || !tools["backup_flash_drive"] || !tools["container_action"] {
							t.Error("expected admin/legacy token to see admin and operator tools")
						}
						// Confirm gate reached (not RBAC permission denied) on backup_flash_drive.
						isErr, text, rpcErr := callToolOverHTTP(t, client, endpoint, tc.tok, tr.stateful, "backup_flash_drive", map[string]any{
							"destination_dir": "/mnt/user/backups/flash",
							"confirm":         false,
						})
						if rpcErr != nil || isErr || !strings.Contains(text, "confirm=true") {
							t.Errorf("backup_flash_drive confirm gate for %s: isErr=%v rpcErr=%v text=%q", tc.label, isErr, rpcErr, text)
						}
					})
				}
			})
		})
	}

	t.Run("MCP_CONNECT_SECRET remains compatible per ADR 0005", func(t *testing.T) {
		ts, _, _ := mountRBACMCPTestServer(t, domain.Config{
			APIToken:         legacyToken,
			MCPConnectSecret: mcpSecret,
		}, store, nil)
		client := &http.Client{Timeout: 5 * time.Second}
		secretEndpoint := ts.URL + "/mcp/" + mcpSecret // pragma: allowlist secret
		tools := listToolsOverHTTP(t, client, secretEndpoint, "", true)
		if !tools["get_system_info"] || !tools["container_action"] || !tools["backup_flash_drive"] {
			t.Error("expected MCP_CONNECT_SECRET to keep ADR 0005 MCP tool access")
		}
		isErr, text, rpcErr := callToolOverHTTP(t, client, secretEndpoint, "", true, "backup_flash_drive", map[string]any{
			"destination_dir": "/mnt/user/backups/flash",
			"confirm":         false,
		})
		if rpcErr != nil || isErr || !strings.Contains(text, "confirm=true") {
			t.Errorf("MCP_CONNECT_SECRET backup_flash_drive confirm gate: isErr=%v rpcErr=%v text=%q", isErr, rpcErr, text)
		}
	})
}

func TestHTTPMCPRBACMostRestrictiveIntersection(t *testing.T) {
	store := domain.NewTokenStore(t.TempDir())
	roTok, err := store.Create(domain.CreateTokenInput{Name: "ro", Role: domain.AuthRoleReadOnly})
	if err != nil {
		t.Fatalf("create ro: %v", err)
	}
	dockerOpTok, err := store.Create(domain.CreateTokenInput{Name: "docker", Role: domain.AuthRoleOperator, Domains: []string{"docker"}})
	if err != nil {
		t.Fatalf("create docker op: %v", err)
	}
	adminTok, err := store.Create(domain.CreateTokenInput{Name: "admin", Role: domain.AuthRoleAdmin})
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}

	client := &http.Client{Timeout: 5 * time.Second}

	t.Run("ToolPolicy allow never escalates read_only or out-of-scope operator; hidden/read_only/ask still restrict admin and in-scope operator", func(t *testing.T) {
		policyStore := domain.NewToolPolicyStore(t.TempDir(), map[string]domain.ToolPolicyValue{
			"container_action":     domain.PolicyAllow,
			"vm_action":            domain.PolicyAllow,
			"backup_flash_drive":   domain.PolicyAllow,
			"system_health_report": domain.PolicyAllow,
			"system_reboot":        domain.PolicyHidden,
			"update_container":     domain.PolicyReadOnly,
			"update_containers":    domain.PolicyAsk,
		})
		ts, _, _ := mountRBACMCPTestServer(t, domain.Config{}, store, policyStore)
		endpoint := ts.URL + "/mcp-stateless"

		// PolicyAllow cannot escalate read_only token on container_action or system_health_report.
		isErr, text, rpcErr := callToolOverHTTP(t, client, endpoint, roTok.Token, false, "container_action", map[string]any{
			"container_id": "abc123def456", // pragma: allowlist secret
			"action":       "stop",
		})
		if rpcErr != nil || !isErr || !strings.Contains(strings.ToLower(text), "permission denied") {
			t.Errorf("PolicyAllow must not escalate read_only on container_action: isErr=%v rpcErr=%v text=%q", isErr, rpcErr, text)
		}
		isErr, text, rpcErr = callToolOverHTTP(t, client, endpoint, roTok.Token, false, "system_health_report", map[string]any{
			"actions": []map[string]any{{"action": "restart_container", "target": "abc123def456"}}, // pragma: allowlist secret
		})
		if rpcErr != nil || !isErr || !strings.Contains(strings.ToLower(text), "permission denied") {
			t.Errorf("PolicyAllow must not escalate read_only on system_health_report actions: isErr=%v rpcErr=%v text=%q", isErr, rpcErr, text)
		}

		// PolicyAllow cannot escalate docker operator on vm_action or backup_flash_drive.
		isErr, text, rpcErr = callToolOverHTTP(t, client, endpoint, dockerOpTok.Token, false, "vm_action", map[string]any{
			"vm_name": "win11",
			"action":  "stop",
		})
		if rpcErr != nil || !isErr || !strings.Contains(strings.ToLower(text), "permission denied") {
			t.Errorf("PolicyAllow must not escalate docker operator on vm_action: isErr=%v rpcErr=%v text=%q", isErr, rpcErr, text)
		}
		isErr, text, rpcErr = callToolOverHTTP(t, client, endpoint, dockerOpTok.Token, false, "backup_flash_drive", map[string]any{
			"destination_dir": "/mnt/user/backups/flash",
		})
		if rpcErr != nil || !isErr || !strings.Contains(strings.ToLower(text), "admin") {
			t.Errorf("PolicyAllow must not escalate docker operator on backup_flash_drive: isErr=%v rpcErr=%v text=%q", isErr, rpcErr, text)
		}

		// PolicyHidden still hides system_reboot from admin and returns unknown tool RPC error.
		adminTools := listToolsOverHTTP(t, client, endpoint, adminTok.Token, false)
		if adminTools["system_reboot"] {
			t.Error("PolicyHidden must still hide system_reboot from admin")
		}
		_, _, rpcErr = callToolOverHTTP(t, client, endpoint, adminTok.Token, false, "system_reboot", map[string]any{"confirm": true})
		if rpcErr == nil || !strings.Contains(rpcErr.Message, "unknown tool") {
			t.Errorf("PolicyHidden must still return unknown tool for admin, got rpcErr=%+v", rpcErr)
		}

		// PolicyReadOnly still blocks in-scope docker operator.
		_, text, rpcErr = callToolOverHTTP(t, client, endpoint, dockerOpTok.Token, false, "update_container", map[string]any{
			"container_id": "abc123def456", // pragma: allowlist secret
			"confirm":      true,
		})
		if rpcErr != nil || !strings.Contains(text, "set to read-only") {
			t.Errorf("PolicyReadOnly must still block in-scope docker operator: rpcErr=%v text=%q", rpcErr, text)
		}

		// PolicyAsk still demands confirm=true from in-scope docker operator.
		_, text, rpcErr = callToolOverHTTP(t, client, endpoint, dockerOpTok.Token, false, "update_containers", map[string]any{
			"containers": []string{"abc123def456"}, // pragma: allowlist secret
		})
		if rpcErr != nil || !strings.Contains(text, "Confirmation required") {
			t.Errorf("PolicyAsk must still require confirm=true for in-scope docker operator: rpcErr=%v text=%q", rpcErr, text)
		}
	})

	t.Run("Global ReadOnly mode still blocks in-scope operator and admin", func(t *testing.T) {
		ts, _, _ := mountRBACMCPTestServer(t, domain.Config{ReadOnly: true}, store, nil)
		endpoint := ts.URL + "/mcp-stateless"

		for _, tc := range []struct {
			label string
			tok   string
		}{
			{label: "docker operator", tok: dockerOpTok.Token},
			{label: "admin", tok: adminTok.Token},
		} {
			_, text, rpcErr := callToolOverHTTP(t, client, endpoint, tc.tok, false, "container_action", map[string]any{
				"container_id": "abc123def456", // pragma: allowlist secret
				"action":       "stop",
			})
			if rpcErr != nil || text != readOnlyBlockedMessage {
				t.Errorf("global ReadOnly for %s: rpcErr=%v text=%q, want %q", tc.label, rpcErr, text, readOnlyBlockedMessage)
			}
		}
	})
}

func TestHTTPMCPDynamicNetworkWriteLock(t *testing.T) {
	store := domain.NewTokenStore(t.TempDir())
	ts, _, _ := mountRBACMCPTestServer(t, domain.Config{}, store, nil)
	client := &http.Client{Timeout: 5 * time.Second}
	endpoint := ts.URL + "/mcp-stateless"

	// 1. Tokenless startup: network write lock is active -> write tool blocked.
	_, text, rpcErr := callToolOverHTTP(t, client, endpoint, "", false, "update_all_containers", map[string]any{"confirm": false})
	if rpcErr != nil || text != writesLockedBlockedMessage {
		t.Fatalf("tokenless write tool: rpcErr=%v text=%q, want %q", rpcErr, text, writesLockedBlockedMessage)
	}

	// 2. Mint an admin token at runtime: auth activates and write lock dynamically lifts.
	adminTok, err := store.Create(domain.CreateTokenInput{Name: "runtime-admin", Role: domain.AuthRoleAdmin})
	if err != nil {
		t.Fatalf("create runtime admin: %v", err)
	}

	// Unauthenticated request is now rejected with 401 by HTTP auth middleware.
	status, _ := doMCPJSONRPC(t, client, endpoint, "", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/list",
		"params":  map[string]any{},
	})
	if status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated MCP after token creation: HTTP status = %d, want 401", status)
	}

	// Authenticated admin call reaches the tool confirm gate (NOT writesLockedBlockedMessage).
	_, text, rpcErr = callToolOverHTTP(t, client, endpoint, adminTok.Token, false, "update_all_containers", map[string]any{"confirm": false})
	if rpcErr != nil || text == writesLockedBlockedMessage {
		t.Fatalf("authenticated admin after runtime token creation should not hit write lock: rpcErr=%v text=%q", rpcErr, text)
	}
	if !strings.Contains(strings.ToLower(text), "confirm") {
		t.Errorf("expected confirm gate message, got: %q", text)
	}

	// 3. Revoke the token (simulating legacy fallback check with legacy=true): write lock re-engages dynamically.
	if _, err := store.Revoke(adminTok.Metadata.ID, true); err != nil {
		t.Fatalf("revoke runtime admin: %v", err)
	}
	_, text, rpcErr = callToolOverHTTP(t, client, endpoint, "", false, "update_all_containers", map[string]any{"confirm": false})
	if rpcErr != nil || text != writesLockedBlockedMessage {
		t.Fatalf("tokenless write tool after revocation: rpcErr=%v text=%q, want %q", rpcErr, text, writesLockedBlockedMessage)
	}
}

func TestHTTPMCPAlertAndWatchdogActionDomainRBAC(t *testing.T) {
	store := domain.NewTokenStore(t.TempDir())
	alertsOnly, err := store.Create(domain.CreateTokenInput{Name: "alerts-only", Role: domain.AuthRoleOperator, Domains: []string{"alerts"}})
	if err != nil {
		t.Fatalf("create alerts-only: %v", err)
	}
	alertsVM, err := store.Create(domain.CreateTokenInput{Name: "alerts-vm", Role: domain.AuthRoleOperator, Domains: []string{"alerts", "vm"}})
	if err != nil {
		t.Fatalf("create alerts-vm: %v", err)
	}
	wdOnly, err := store.Create(domain.CreateTokenInput{Name: "wd-only", Role: domain.AuthRoleOperator, Domains: []string{"watchdog"}})
	if err != nil {
		t.Fatalf("create wd-only: %v", err)
	}
	wdDocker, err := store.Create(domain.CreateTokenInput{Name: "wd-docker", Role: domain.AuthRoleOperator, Domains: []string{"watchdog", "docker"}})
	if err != nil {
		t.Fatalf("create wd-docker: %v", err)
	}

	ts, apiServer, mcpServer := mountRBACMCPTestServer(t, domain.Config{}, store, nil)
	alertStore := alerting.NewStore(t.TempDir())
	alertEngine := alerting.NewEngine(alertStore, apiServer)
	mcpServer.SetAlertEngine(alertEngine, alertStore)

	wdStore := watchdog.NewStore(t.TempDir())
	wdRunner := watchdog.NewRunner(wdStore)
	mcpServer.SetWatchdog(wdRunner, wdStore)

	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer okSrv.Close()
	if err := wdStore.CreateCheck(dto.HealthCheck{
		ID: "hc-docker-mcp", Name: "Docker MCP", Type: dto.HealthCheckHTTP, Target: okSrv.URL, OnFail: "restart_container:plex", Enabled: true,
	}); err != nil {
		t.Fatalf("seed hc-docker-mcp: %v", err)
	}

	client := &http.Client{Timeout: 5 * time.Second}
	endpoint := ts.URL + "/mcp-stateless"

	// alerts-only CANNOT create_alert_rule or enable_alert_template with vm/docker/unknown action channels.
	for _, ch := range []string{"action://stop_vm/win11", "action://restart_container/plex", "action://custom/x"} {
		isErr, text, rpcErr := callToolOverHTTP(t, client, endpoint, alertsOnly.Token, false, "create_alert_rule", map[string]any{
			"id":         "r-" + ch,
			"name":       "Action Rule",
			"expression": "CPU > 90",
			"channels":   []string{ch},
			"enabled":    true,
		})
		if rpcErr != nil || !isErr || !strings.Contains(strings.ToLower(text), "permission denied") {
			t.Errorf("alerts-only create_alert_rule(%s): isErr=%v rpcErr=%v text=%q, want permission denied", ch, isErr, rpcErr, text)
		}

		isErr, text, rpcErr = callToolOverHTTP(t, client, endpoint, alertsOnly.Token, false, "enable_alert_template", map[string]any{
			"template_id": "tmpl-array-fill",
			"channels":    []string{ch},
		})
		if rpcErr != nil || !isErr || !strings.Contains(strings.ToLower(text), "permission denied") {
			t.Errorf("alerts-only enable_alert_template(%s): isErr=%v rpcErr=%v text=%q, want permission denied", ch, isErr, rpcErr, text)
		}
	}

	// alerts+vm CAN create/enable vm action, but NOT docker action.
	isErr, text, rpcErr := callToolOverHTTP(t, client, endpoint, alertsVM.Token, false, "create_alert_rule", map[string]any{
		"id":         "r-vm-ok",
		"name":       "Stop VM",
		"expression": "CPU > 90",
		"channels":   []string{"action://stop_vm/win11"},
		"enabled":    true,
	})
	if rpcErr != nil || isErr || !strings.Contains(text, "created successfully") {
		t.Errorf("alerts+vm create_alert_rule(stop_vm): isErr=%v rpcErr=%v text=%q", isErr, rpcErr, text)
	}
	// alerts+vm CANNOT create_alert_rule with restart_container (docker domain).
	isErr, text, rpcErr = callToolOverHTTP(t, client, endpoint, alertsVM.Token, false, "create_alert_rule", map[string]any{
		"id":         "r-vm-no-docker",
		"name":       "Restart Plex",
		"expression": "CPU > 90",
		"channels":   []string{"action://restart_container/plex"},
		"enabled":    true,
	})
	if rpcErr != nil || !isErr || !strings.Contains(strings.ToLower(text), "permission denied") {
		t.Errorf("alerts+vm create_alert_rule(restart_container): isErr=%v rpcErr=%v text=%q, want permission denied", isErr, rpcErr, text)
	}
	// alerts-only CANNOT enable_alert_template with action://stop_vm or unknown action://.
	for _, ch := range []string{"action://stop_vm/win11", "action://unknown_op/x"} {
		isErr, text, rpcErr = callToolOverHTTP(t, client, endpoint, alertsOnly.Token, false, "enable_alert_template", map[string]any{
			"template_id": "high_cpu",
			"channels":    []string{ch},
		})
		if rpcErr != nil || !isErr || !strings.Contains(strings.ToLower(text), "permission denied") {
			t.Errorf("alerts-only enable_alert_template(%s): isErr=%v rpcErr=%v text=%q, want permission denied", ch, isErr, rpcErr, text)
		}
	}

	// watchdog-only CANNOT create_health_check with restart_container/unknown or run_health_check on hc-docker-mcp.
	for _, onFail := range []string{"restart_container:plex", "exec:reboot"} {
		isErr, text, rpcErr := callToolOverHTTP(t, client, endpoint, wdOnly.Token, false, "create_health_check", map[string]any{
			"id":      "hc-denied-" + onFail,
			"name":    "Denied",
			"type":    "http",
			"target":  okSrv.URL,
			"on_fail": onFail,
			"enabled": true,
		})
		if rpcErr != nil || !isErr || !strings.Contains(strings.ToLower(text), "permission denied") {
			t.Errorf("wd-only create_health_check(%s): isErr=%v rpcErr=%v text=%q, want permission denied", onFail, isErr, rpcErr, text)
		}
	}
	isErr, text, rpcErr = callToolOverHTTP(t, client, endpoint, wdOnly.Token, false, "run_health_check", map[string]any{
		"check_id": "hc-docker-mcp",
	})
	if rpcErr != nil || !isErr || !strings.Contains(strings.ToLower(text), "permission denied") {
		t.Errorf("wd-only run_health_check(hc-docker-mcp): isErr=%v rpcErr=%v text=%q, want permission denied", isErr, rpcErr, text)
	}

	// watchdog+docker CAN create and run restart_container check.
	isErr, text, rpcErr = callToolOverHTTP(t, client, endpoint, wdDocker.Token, false, "create_health_check", map[string]any{
		"id":      "hc-docker-new",
		"name":    "Allowed Docker",
		"type":    "http",
		"target":  okSrv.URL,
		"on_fail": "restart_container:plex",
		"enabled": true,
	})
	if rpcErr != nil || isErr || !strings.Contains(text, "created") {
		t.Errorf("wd+docker create_health_check: isErr=%v rpcErr=%v text=%q", isErr, rpcErr, text)
	}
	isErr, text, rpcErr = callToolOverHTTP(t, client, endpoint, wdDocker.Token, false, "run_health_check", map[string]any{
		"check_id": "hc-docker-mcp",
	})
	if rpcErr != nil || isErr || !strings.Contains(text, `"healthy": true`) {
		t.Errorf("wd+docker run_health_check: isErr=%v rpcErr=%v text=%q", isErr, rpcErr, text)
	}
}

type mcpAgentTestState struct{}

func (mcpAgentTestState) SystemJSON() (any, bool) { return map[string]string{"host": "tower"}, true }
func (mcpAgentTestState) ArrayJSON() (any, bool)  { return map[string]string{"state": "STARTED"}, true }
func (mcpAgentTestState) DockerJSON() (any, bool) { return []string{"plex"}, true }

type mcpAgentTestDocker struct{ restarts []string }

func (d *mcpAgentTestDocker) Restart(id string) error {
	d.restarts = append(d.restarts, id)
	return nil
}

func TestHTTPMCPAgentDomainScopeEnforcement(t *testing.T) {
	store := domain.NewTokenStore(t.TempDir())
	sysOnly, err := store.Create(domain.CreateTokenInput{Name: "sys-only", Role: domain.AuthRoleOperator, Domains: []string{"system"}})
	if err != nil {
		t.Fatalf("create sys-only: %v", err)
	}
	sysDocker, err := store.Create(domain.CreateTokenInput{Name: "sys-docker", Role: domain.AuthRoleOperator, Domains: []string{"system", "docker"}})
	if err != nil {
		t.Fatalf("create sys-docker: %v", err)
	}
	adminTok, err := store.Create(domain.CreateTokenInput{Name: "admin", Role: domain.AuthRoleAdmin})
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}

	ts, apiServer, mcpServer := mountRBACMCPTestServer(t, domain.Config{}, store, nil)
	docker := &mcpAgentTestDocker{}
	cfg := dto.DefaultAgentConfig()
	cfg.Enabled = true
	cfg.Autonomy[dto.RiskLow] = dto.ModeApprove
	p := llm.NewMockProvider(
		// 1. sys-only start session -> restart_container refused by scope (does not pause or execute)
		&llm.ChatResponse{Text: "[]"},
		&llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "s1", Name: "restart_container", Args: `{"container_id":"0123456789ab"}`}}},
		&llm.ChatResponse{Text: "Refused by scope."},
		// 2. admin start session -> pauses for approval on restart_container
		&llm.ChatResponse{Text: "[]"},
		&llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "a1", Name: "restart_container", Args: `{"container_id":"0123456789ab"}`}}},
		&llm.ChatResponse{Text: "Restarted after approval."},
	)
	mem := memory.NewStore(t.TempDir(), 0)
	mem.AddPreference(dto.AgentPreference{
		ID:      "pref-mcp-1",
		Kind:    dto.KindAutoApproveTool,
		Subject: "restart_container",
		Status:  dto.PreferencePending,
	})
	reg := tools.BuildDefault(mcpAgentTestState{}, docker)
	agentSvc := agent.NewService(cfg, p, reg, agent.NewStore(t.TempDir()), mem, apiServer)
	mcpServer.SetAgent(agentSvc)

	client := &http.Client{Timeout: 5 * time.Second}
	endpoint := ts.URL + "/mcp-stateless"

	// 1. system-only starts session -> restart_container is refused, never hits Docker.
	isErr, text, rpcErr := callToolOverHTTP(t, client, endpoint, sysOnly.Token, false, "agent_start_session", map[string]any{
		"goal": "restart plex",
	})
	if rpcErr != nil || isErr || !strings.Contains(text, `"completed"`) {
		t.Fatalf("sys-only agent_start_session: isErr=%v rpcErr=%v text=%q", isErr, rpcErr, text)
	}
	if len(docker.restarts) != 0 {
		t.Fatalf("sys-only must not restart container via MCP agent, got %v", docker.restarts)
	}

	// 2. Admin starts session -> pauses awaiting approval on restart_container.
	isErr, text, rpcErr = callToolOverHTTP(t, client, endpoint, adminTok.Token, false, "agent_start_session", map[string]any{
		"goal": "restart plex",
	})
	if rpcErr != nil || isErr {
		t.Fatalf("admin agent_start_session: isErr=%v rpcErr=%v text=%q", isErr, rpcErr, text)
	}
	var paused dto.AgentSession
	if err := json.Unmarshal([]byte(text), &paused); err != nil || paused.Status != dto.SessionAwaitingApproval {
		t.Fatalf("expected awaiting_approval, got %q (err=%v)", text, err)
	}

	// 3. system-only CANNOT approve restart_container via MCP -> IsError permission error.
	isErr, text, rpcErr = callToolOverHTTP(t, client, endpoint, sysOnly.Token, false, "agent_approve_action", map[string]any{
		"session_id": paused.ID,
		"action_id":  "a1",
		"approve":    true,
	})
	if rpcErr != nil || !isErr || !strings.Contains(strings.ToLower(text), "permission denied") {
		t.Errorf("sys-only agent_approve_action: isErr=%v rpcErr=%v text=%q, want permission denied", isErr, rpcErr, text)
	}

	// 4. system-only CANNOT confirm auto_approve_tool for restart_container via MCP -> IsError permission error.
	isErr, text, rpcErr = callToolOverHTTP(t, client, endpoint, sysOnly.Token, false, "agent_confirm_preference", map[string]any{
		"preference_id": "pref-mcp-1",
	})
	if rpcErr != nil || !isErr || !strings.Contains(strings.ToLower(text), "permission denied") {
		t.Errorf("sys-only agent_confirm_preference: isErr=%v rpcErr=%v text=%q, want permission denied", isErr, rpcErr, text)
	}

	// 5. system+docker CAN approve and confirm preference.
	isErr, text, rpcErr = callToolOverHTTP(t, client, endpoint, sysDocker.Token, false, "agent_approve_action", map[string]any{
		"session_id": paused.ID,
		"action_id":  "a1",
		"approve":    true,
	})
	if rpcErr != nil || isErr || len(docker.restarts) != 1 {
		t.Fatalf("sys+docker agent_approve_action: isErr=%v rpcErr=%v restarts=%v text=%q", isErr, rpcErr, docker.restarts, text)
	}
	isErr, text, rpcErr = callToolOverHTTP(t, client, endpoint, sysDocker.Token, false, "agent_confirm_preference", map[string]any{
		"preference_id": "pref-mcp-1",
	})
	if rpcErr != nil || isErr || !strings.Contains(text, "Preference confirmed") {
		t.Fatalf("sys+docker agent_confirm_preference: isErr=%v rpcErr=%v text=%q", isErr, rpcErr, text)
	}
}

func TestHTTPMCPContainerSecretsRequireAdmin(t *testing.T) {
	const legacyToken = "legacy-admin-secret-token-123456"
	engine := httptest.NewServer(&mcpDockerPR2Engine{apiVersion: "1.48"})
	t.Cleanup(engine.Close)
	t.Setenv("DOCKER_HOST", engine.URL)

	store := domain.NewTokenStore(t.TempDir())
	ts, _, _ := mountRBACMCPTestServer(t, domain.Config{APIToken: legacyToken}, store, nil)
	create := func(role domain.AuthRole) string {
		t.Helper()
		tok, err := store.Create(domain.CreateTokenInput{Name: string(role), Role: role})
		if err != nil {
			t.Fatal(err)
		}
		return tok.Token
	}
	const secret = "secret-abc" // pragma: allowlist secret
	for _, tt := range []struct {
		name, token    string
		includeSecrets bool
		wantDenied     bool
		wantSecret     bool
	}{
		{"read_only secrets", create(domain.AuthRoleReadOnly), true, true, false},
		{"operator secrets", create(domain.AuthRoleOperator), true, true, false},
		{"admin secrets", legacyToken, true, false, true},
		{"admin redacted", legacyToken, false, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_container_config","arguments":{"container_id":"plex","include_secrets":%t}}}`, tt.includeSecrets)
			req, err := http.NewRequest(http.MethodPost, ts.URL+"/mcp-stateless", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+tt.token)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close() //nolint:errcheck
			raw, _ := io.ReadAll(resp.Body)
			if got := strings.Contains(string(raw), "Permission denied"); got != tt.wantDenied {
				t.Errorf("denied = %v, want %v: %s", got, tt.wantDenied, raw)
			}
			if got := strings.Contains(string(raw), secret); got != tt.wantSecret {
				t.Errorf("secret present = %v, want %v", got, tt.wantSecret)
			}
		})
	}
}

func TestMCPRBACHelperNilAndUnknownBranches(t *testing.T) {
	if got := mcpRequestPrincipal(nil); got != nil {
		t.Fatalf("mcpRequestPrincipal(nil) = %+v, want nil", got)
	}
	if res := checkHealthReportExecutionRBAC(nil, nil); res != nil {
		t.Fatalf("checkHealthReportExecutionRBAC(nil) = %+v, want nil", res)
	}
	if res := checkRunbookExecutionRBAC(nil, "restart_unhealthy_containers"); res != nil {
		t.Fatalf("checkRunbookExecutionRBAC(nil) = %+v, want nil", res)
	}
	if res := checkAlertChannelsMCP(nil, []string{"action://restart_container/plex"}); res != nil {
		t.Fatalf("checkAlertChannelsMCP(nil) = %+v, want nil", res)
	}
	if res := checkWatchdogOnFailMCP(nil, "restart_container:plex"); res != nil {
		t.Fatalf("checkWatchdogOnFailMCP(nil) = %+v, want nil", res)
	}
	if got := runbookRequiredDomains("unknown_custom_runbook"); len(got) != 1 || got[0] != "system" {
		t.Fatalf("runbookRequiredDomains(unknown) = %v, want [system]", got)
	}
	if got := remediationActionDomain("custom_action"); got != "" {
		t.Fatalf("remediationActionDomain(custom_action) = %q, want empty", got)
	}
}
