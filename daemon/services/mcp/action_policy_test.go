package mcp

import (
	"strings"
	"testing"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/alerting"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/api"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/watchdog"
)

func setupActionPolicyServer(t *testing.T, policies map[string]domain.ToolPolicyValue) *Server {
	t.Helper()
	ctx := &domain.Context{
		Hub:    domain.NewEventBus(16),
		Config: domain.Config{Version: "test-1.0.0", Port: 8043, ToolPolicy: policies},
	}
	apiSrv := api.NewServer(ctx)
	t.Cleanup(apiSrv.Stop)

	server := NewServer(ctx, apiSrv)
	server.SetToolPolicyStore(domain.NewToolPolicyStore(t.TempDir(), policies))
	alertStore := alerting.NewStore(t.TempDir())
	server.SetAlertEngine(alerting.NewEngine(alertStore, apiSrv), alertStore)
	wdStore := watchdog.NewStore(t.TempDir())
	server.SetWatchdog(watchdog.NewRunner(wdStore), wdStore)
	if err := server.Initialize(); err != nil {
		t.Fatalf("Initialize MCP server: %v", err)
	}
	return server
}

// An automated action restarts a container or stops a VM later, with nobody
// asking. It must not be creatable while the matching control tool is hidden,
// read-only, or set to ask (nobody is there to confirm an unattended action).
func TestAutomatedActionsFollowControlToolPolicy(t *testing.T) {
	calls := []struct {
		tool string
		args map[string]any
	}{
		{"create_alert_rule", map[string]any{"id": "r1", "name": "r1", "expression": "CPU > 90", "channels": []string{"action://restart_container/plex"}}},
		{"create_alert_rule", map[string]any{"id": "r2", "name": "r2", "expression": "CPU > 90", "channels": []string{"action://force_stop_vm/win11"}}},
		{"enable_alert_template", map[string]any{"template_id": "tmpl-array-fill", "channels": []string{"action://stop_container/plex"}}},
		{"create_health_check", map[string]any{"id": "hc1", "name": "hc1", "type": "http", "target": "http://127.0.0.1:1", "on_fail": "restart_container:plex"}},
	}

	for _, policy := range []domain.ToolPolicyValue{domain.PolicyHidden, domain.PolicyReadOnly, domain.PolicyAsk} {
		blocked := setupActionPolicyServer(t, map[string]domain.ToolPolicyValue{"container_action": policy, "vm_action": policy})
		cs, cleanup := connectClientToServer(t, blocked)
		for _, tc := range calls {
			if _, text := callToolJSON(t, cs, tc.tool, tc.args); !strings.Contains(text, "tool access policy") {
				t.Errorf("policy %s: %s %v was not blocked: %s", policy, tc.tool, tc.args, text)
			}
		}
		_, rules := callToolJSON(t, cs, "list_alert_rules", nil)
		_, checks := callToolJSON(t, cs, "list_health_checks", nil)
		if strings.Contains(rules, "action://") || strings.Contains(checks, "restart_container") {
			t.Errorf("policy %s: a refused action was still saved: rules=%s checks=%s", policy, rules, checks)
		}
		if _, text := callToolJSON(t, cs, "create_alert_rule", map[string]any{"id": "r3", "name": "r3", "expression": "CPU > 90", "channels": []string{"unraid"}}); strings.Contains(text, "tool access policy") {
			t.Errorf("policy %s: a rule with no action channel was blocked: %s", policy, text)
		}
		cleanup()
	}

	open := setupActionPolicyServer(t, nil)
	csOpen, cleanupOpen := connectClientToServer(t, open)
	defer cleanupOpen()
	for _, tc := range calls {
		if _, text := callToolJSON(t, csOpen, tc.tool, tc.args); strings.Contains(text, "tool access policy") {
			t.Errorf("%s %v was blocked with default policies: %s", tc.tool, tc.args, text)
		}
	}
}
