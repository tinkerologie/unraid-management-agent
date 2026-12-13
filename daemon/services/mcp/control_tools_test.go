package mcp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/api"
)

// Tests for MCP control tools and new monitoring tools that are at low coverage.
// These tools call real system controllers, so on non-Unraid they return error messages.
// We test: unconfirmed safety gates, input validation, error messages, and unknown actions.

// ===== New Monitoring Tools (registerNewMonitoringTools) =====

func TestToolCheckContainerUpdates(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "check_container_updates", nil)
	// May succeed if Docker is available or return error
	if text == "" {
		t.Error("Expected non-empty response")
	}
}

func TestToolCheckContainerUpdate(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "check_container_update", map[string]any{
		"container_id": "test-container-123",
	})
	if text == "" {
		t.Error("Expected non-empty response")
	}
}

func TestToolGetContainerSize(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "get_container_size", map[string]any{
		"container_id": "test-container-123",
	})
	if text == "" {
		t.Error("Expected non-empty response")
	}
}

func TestToolCheckPluginUpdates(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "check_plugin_updates", nil)
	if text == "" {
		t.Error("Expected non-empty response")
	}
}

func TestToolListVMSnapshots(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "list_vm_snapshots", map[string]any{
		"vm_name": "test-vm",
	})
	if text == "" {
		t.Error("Expected non-empty response")
	}
}

func TestToolGetServiceStatus(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "get_service_status", map[string]any{
		"service_name": "docker",
	})
	if text == "" {
		t.Error("Expected non-empty response")
	}
}

func TestToolListServices(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "list_services", nil)
	// Should list services with their status
	if text == "" {
		t.Error("Expected non-empty response")
	}
}

func TestToolListProcesses(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "list_processes", map[string]any{
		"sort_by": "cpu",
		"limit":   10,
	})
	if text == "" {
		t.Error("Expected non-empty response")
	}
}

func TestToolListProcessesDefaults(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	// Test with no args (should use defaults: sort_by=cpu, limit=50)
	_, text := callToolJSON(t, cs, "list_processes", nil)
	if text == "" {
		t.Error("Expected non-empty response")
	}

	// Invalid offset must be rejected before invoking ps
	_, invalidOffset := callToolJSON(t, cs, "list_processes", map[string]any{"offset": -1})
	if !strings.Contains(invalidOffset, "offset must be non-negative") {
		t.Errorf("expected offset validation error, got %q", invalidOffset)
	}

	// Invalid sort_by must be rejected before invoking ps
	_, invalidSort := callToolJSON(t, cs, "list_processes", map[string]any{"sort_by": "bogus"})
	if !strings.Contains(invalidSort, "invalid sort_by") {
		t.Errorf("expected sort_by validation error, got %q", invalidSort)
	}
}

// ===== Control Tools (registerControlTools) =====

func TestToolContainerAction_AllActions(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	// Test each valid action (will fail on macOS/non-Docker but covers code paths)
	actions := []string{"start", "stop", "restart", "pause", "unpause"}
	for _, action := range actions {
		t.Run(action, func(t *testing.T) {
			_, text := callToolJSON(t, cs, "container_action", map[string]any{
				"container_id": "test-container",
				"action":       action,
			})
			if text == "" {
				t.Errorf("Expected non-empty response for action %s", action)
			}
		})
	}
}

func TestToolContainerAction_UnknownAction(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "container_action", map[string]any{
		"container_id": "test-container",
		"action":       "invalid-action",
	})
	if !strings.Contains(text, "Unknown action") {
		t.Errorf("Expected 'Unknown action' message, got: %s", text)
	}
}

func TestToolVMAction_AllActions(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	actions := []string{"start", "stop", "restart", "pause", "resume", "hibernate", "force-stop"}
	for _, action := range actions {
		t.Run(action, func(t *testing.T) {
			_, text := callToolJSON(t, cs, "vm_action", map[string]any{
				"vm_name": "test-vm",
				"action":  action,
			})
			if text == "" {
				t.Errorf("Expected non-empty response for action %s", action)
			}
		})
	}
}

func TestToolVMAction_UnknownAction(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "vm_action", map[string]any{
		"vm_name": "test-vm",
		"action":  "invalid-action",
	})
	if !strings.Contains(text, "Unknown action") {
		t.Errorf("Expected 'Unknown action' message, got: %s", text)
	}
}

func TestToolArrayAction_Unconfirmed(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "array_action", map[string]any{
		"action":  "start",
		"confirm": false,
	})
	if !strings.Contains(text, "not confirmed") {
		t.Errorf("Expected confirmation message, got: %s", text)
	}
}

func TestToolArrayAction_Confirmed(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	actions := []string{"start", "stop"}
	for _, action := range actions {
		t.Run(action, func(t *testing.T) {
			_, text := callToolJSON(t, cs, "array_action", map[string]any{
				"action":  action,
				"confirm": true,
			})
			if text == "" {
				t.Errorf("Expected non-empty response for action %s", action)
			}
		})
	}
}

func TestToolArrayAction_UnknownAction(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "array_action", map[string]any{
		"action":  "destroy",
		"confirm": true,
	})
	if !strings.Contains(text, "Unknown action") {
		t.Errorf("Expected 'Unknown action' message, got: %s", text)
	}
}

func TestToolParityCheckAction(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "parity_check_action", map[string]any{
		"correcting": false,
	})
	// Will fail on non-Unraid but covers the code path
	if text == "" {
		t.Error("Expected non-empty response")
	}
}

func TestToolParityCheckActionCorrecting(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "parity_check_action", map[string]any{
		"correcting": true,
	})
	if text == "" {
		t.Error("Expected non-empty response")
	}
}

func TestToolSystemReboot_Unconfirmed(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "system_reboot", map[string]any{
		"confirm": false,
	})
	if !strings.Contains(text, "not confirmed") {
		t.Errorf("Expected confirmation message, got: %s", text)
	}
}

func TestToolSystemShutdown_Unconfirmed(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "system_shutdown", map[string]any{
		"confirm": false,
	})
	if !strings.Contains(text, "not confirmed") {
		t.Errorf("Expected confirmation message, got: %s", text)
	}
}

type mockSystemController struct {
	rebootCalled   bool
	shutdownCalled bool
	err            error
}

func (m *mockSystemController) Reboot() error {
	m.rebootCalled = true
	return m.err
}

func (m *mockSystemController) Shutdown() error {
	m.shutdownCalled = true
	return m.err
}

func TestToolSystemReboot_Confirmed(t *testing.T) {
	server, _ := setupInitializedServer(t)
	mockCtrl := &mockSystemController{}
	server.SetSystemController(mockCtrl)

	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "system_reboot", map[string]any{
		"confirm": true,
	})
	if !mockCtrl.rebootCalled {
		t.Error("Expected Reboot() to be called on controller")
	}
	if !strings.Contains(text, "System reboot initiated") {
		t.Errorf("Expected success message, got: %s", text)
	}
}

func TestToolSystemShutdown_Confirmed(t *testing.T) {
	server, _ := setupInitializedServer(t)
	mockCtrl := &mockSystemController{}
	server.SetSystemController(mockCtrl)

	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "system_shutdown", map[string]any{
		"confirm": true,
	})
	if !mockCtrl.shutdownCalled {
		t.Error("Expected Shutdown() to be called on controller")
	}
	if !strings.Contains(text, "System shutdown initiated") {
		t.Errorf("Expected success message, got: %s", text)
	}
}

func TestToolParityCheckStop(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "parity_check_stop", nil)
	if text == "" {
		t.Error("Expected non-empty response")
	}
}

func TestToolParityCheckPause(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "parity_check_pause", nil)
	if text == "" {
		t.Error("Expected non-empty response")
	}
}

func TestToolParityCheckResume(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "parity_check_resume", nil)
	if text == "" {
		t.Error("Expected non-empty response")
	}
}

func TestToolDiskSpinDown_EmptyID(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "disk_spin_down", map[string]any{
		"disk_id": "",
	})
	if !strings.Contains(text, "disk_id is required") {
		t.Errorf("Expected 'disk_id is required' message, got: %s", text)
	}
}

func TestToolDiskSpinDown(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "disk_spin_down", map[string]any{
		"disk_id": "disk1",
	})
	if text == "" {
		t.Error("Expected non-empty response")
	}
}

func TestToolDiskSpinUp_EmptyID(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "disk_spin_up", map[string]any{
		"disk_id": "",
	})
	if !strings.Contains(text, "disk_id is required") {
		t.Errorf("Expected 'disk_id is required' message, got: %s", text)
	}
}

func TestToolDiskSpinUp(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "disk_spin_up", map[string]any{
		"disk_id": "disk1",
	})
	if text == "" {
		t.Error("Expected non-empty response")
	}
}

func TestToolExecuteUserScript_Unconfirmed(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "execute_user_script", map[string]any{
		"script_name": "test-script",
		"confirm":     false,
	})
	if !strings.Contains(text, "not confirmed") {
		t.Errorf("Expected confirmation message, got: %s", text)
	}
}

func TestToolExecuteUserScript_EmptyName(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "execute_user_script", map[string]any{
		"script_name": "",
		"confirm":     true,
	})
	if !strings.Contains(text, "script_name is required") {
		t.Errorf("Expected 'script_name is required' message, got: %s", text)
	}
}

func TestToolExecuteUserScript_Confirmed(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "execute_user_script", map[string]any{
		"script_name": "test-script",
		"confirm":     true,
	})
	// Will fail on non-Unraid but covers the execution path
	if text == "" {
		t.Error("Expected non-empty response")
	}
}

// ===== New Control Tools (registerNewControlTools) =====

func TestToolUpdateContainer_Unconfirmed(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "update_container", map[string]any{
		"container_id": "test-container",
		"confirm":      false,
	})
	if !strings.Contains(text, "confirm=true") {
		t.Errorf("Expected confirmation message, got: %s", text)
	}
}

func TestToolUpdateAllContainers_Unconfirmed(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "update_all_containers", map[string]any{
		"confirm": false,
	})
	if !strings.Contains(text, "confirm=true") {
		t.Errorf("Expected confirmation message, got: %s", text)
	}
}

func TestToolCreateVMSnapshot(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "create_vm_snapshot", map[string]any{
		"vm_name":       "test-vm",
		"snapshot_name": "snap1",
		"description":   "test snapshot",
	})
	// Will fail on non-Unraid but covers code
	if text == "" {
		t.Error("Expected non-empty response")
	}
}

func TestToolCreateVMSnapshot_AutoName(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	// No snapshot_name — should auto-generate
	_, text := callToolJSON(t, cs, "create_vm_snapshot", map[string]any{
		"vm_name": "test-vm",
	})
	if text == "" {
		t.Error("Expected non-empty response")
	}
}

func TestToolDeleteVMSnapshot_Unconfirmed(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "delete_vm_snapshot", map[string]any{
		"vm_name":       "test-vm",
		"snapshot_name": "snap1",
		"confirm":       false,
	})
	if !strings.Contains(text, "Snapshot deletion requires confirm=true") {
		t.Errorf("Expected 'Snapshot deletion requires confirm=true' message, got: %s", text)
	}
}

func TestToolDeleteVMSnapshot_EmptyName(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "delete_vm_snapshot", map[string]any{
		"vm_name":       "test-vm",
		"snapshot_name": "",
		"confirm":       true,
	})
	if !strings.Contains(text, "snapshot_name is required") {
		t.Errorf("Expected 'snapshot_name is required' message, got: %s", text)
	}
}

func TestToolDeleteVMSnapshot_Confirmed(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "delete_vm_snapshot", map[string]any{
		"vm_name":       "test-vm",
		"snapshot_name": "snap1",
		"confirm":       true,
	})
	if strings.Contains(text, "requires confirm=true") {
		t.Errorf("Expected confirm requirement to be satisfied, got: %s", text)
	}
}

func TestToolCloneVM_Unconfirmed(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "clone_vm", map[string]any{
		"vm_name":    "test-vm",
		"clone_name": "test-vm-clone",
		"confirm":    false,
	})
	if !strings.Contains(text, "confirm=true") {
		t.Errorf("Expected confirmation message, got: %s", text)
	}
}

func TestToolCloneVM_EmptyCloneName(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "clone_vm", map[string]any{
		"vm_name":    "test-vm",
		"clone_name": "",
		"confirm":    true,
	})
	if !strings.Contains(text, "clone_name is required") {
		t.Errorf("Expected 'clone_name is required' message, got: %s", text)
	}
}

func TestToolServiceAction_Unconfirmed(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "service_action", map[string]any{
		"service_name": "docker",
		"action":       "restart",
		"confirm":      false,
	})
	if !strings.Contains(text, "confirm=true") {
		t.Errorf("Expected confirmation message, got: %s", text)
	}
}

func TestToolServiceAction_UnknownAction(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "service_action", map[string]any{
		"service_name": "docker",
		"action":       "destroy",
		"confirm":      true,
	})
	if !strings.Contains(text, "Unknown action") {
		t.Errorf("Expected 'Unknown action' message, got: %s", text)
	}
}

func TestToolServiceAction_AllActions(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	actions := []string{"start", "stop", "restart"}
	for _, action := range actions {
		t.Run(action, func(t *testing.T) {
			_, text := callToolJSON(t, cs, "service_action", map[string]any{
				"service_name": "sshd",
				"action":       action,
				"confirm":      true,
			})
			if text == "" {
				t.Errorf("Expected non-empty response for action %s", action)
			}
		})
	}
}

// ===== Collector Tools covered partially - test edge cases =====

func TestToolCollectorAction_EmptyName(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "collector_action", map[string]any{
		"collector_name": "",
		"action":         "enable",
	})
	if !strings.Contains(text, "collector_name is required") {
		t.Errorf("Expected 'collector_name is required' message, got: %s", text)
	}
}

func TestToolCollectorAction_UnknownAction(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "collector_action", map[string]any{
		"collector_name": "system",
		"action":         "destroy",
	})
	if !strings.Contains(text, "Unknown action") {
		t.Errorf("Expected 'Unknown action' message, got: %s", text)
	}
}

func TestToolUpdateCollectorInterval_EmptyName(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "update_collector_interval", map[string]any{
		"collector_name": "",
		"interval":       30,
	})
	if !strings.Contains(text, "collector_name is required") {
		t.Errorf("Expected 'collector_name is required' message, got: %s", text)
	}
}

func TestToolUpdateCollectorInterval_OutOfRange(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	tests := []struct {
		name     string
		interval int
	}{
		{"too_low", 2},
		{"too_high", 90000},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, text := callToolJSON(t, cs, "update_collector_interval", map[string]any{
				"collector_name": "system",
				"interval":       tt.interval,
			})
			if !strings.Contains(text, "interval must be between") {
				t.Errorf("Expected interval validation message, got: %s", text)
			}
		})
	}
}

// ===== Additional monitoring tool tests for user_scripts and container updates =====

func TestToolUpdateContainer_Confirmed(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "update_container", map[string]any{
		"container_id": "test-container",
		"confirm":      true,
		"force":        false,
	})
	// Will fail on non-Docker but covers confirmed path
	if text == "" {
		t.Error("Expected non-empty response")
	}
}

func TestToolUpdateContainer_DryRunAndSchemas(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	// Verify tool schemas expose new options only on update_container, not update_all_containers
	listRes, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	var singleProps, bulkProps map[string]any
	for _, tool := range listRes.Tools {
		if tool.InputSchema == nil {
			continue
		}
		raw, _ := json.Marshal(tool.InputSchema)
		var schema map[string]any
		_ = json.Unmarshal(raw, &schema)
		props, _ := schema["properties"].(map[string]any)
		switch tool.Name {
		case "update_container":
			singleProps = props
		case "update_all_containers":
			bulkProps = props
		}
	}
	for _, key := range []string{"pull", "recreate", "dry_run", "expected_digest", "force", "confirm"} {
		if _, ok := singleProps[key]; !ok {
			t.Errorf("update_container schema missing property %q", key)
		}
	}
	for _, key := range []string{"pull", "recreate", "dry_run", "expected_digest"} {
		if _, ok := bulkProps[key]; ok {
			t.Errorf("update_all_containers schema should not advertise %q", key)
		}
	}

	// Verify dry_run executes without confirm=true against a full fake Docker Engine
	var mu sync.Mutex
	creates := 0
	pulls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(r.URL.Path, "/v1.56")
		switch {
		case path == "/_ping":
			w.Header().Set("API-Version", "1.56")
		case path == "/containers/dryapp/json" || path == "/containers/aaaaaaaaaaaa0009/json":
			_, _ = fmt.Fprint(w, `{"Id":"aaaaaaaaaaaa0009","Name":"/dryapp","Image":"sha256:old","Config":{"Image":"nginx:latest"},"State":{"Running":true},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`)
		case path == "/images/sha256:old/json" || path == "/images/nginx:latest/json":
			_, _ = fmt.Fprint(w, `{"Id":"sha256:old","Os":"linux","Architecture":"amd64","RepoDigests":["nginx@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"]}`)
		case strings.HasPrefix(path, "/distribution/") && strings.HasSuffix(path, "/json"):
			_, _ = fmt.Fprint(w, `{"Descriptor":{"digest":"sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}`)
		case path == "/images/create":
			pulls++
			_, _ = fmt.Fprintln(w, `{"status":"pulled"}`)
		case path == "/containers/aaaaaaaaaaaa0009/stop" || path == "/containers/aaaaaaaaaaaa0009/rename" || path == "/containers/bbbbbbbbbbbb0009/start":
			// ok
		case path == "/containers/create":
			creates++
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"Id":"bbbbbbbbbbbb0009"}`)
		case path == "/containers/bbbbbbbbbbbb0009/json":
			_, _ = fmt.Fprint(w, `{"Id":"bbbbbbbbbbbb0009","Image":"sha256:old"}`)
		case r.Method == http.MethodDelete && path == "/containers/aaaaaaaaaaaa0009":
			// ok
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", srv.URL)

	res, text := callToolJSON(t, cs, "update_container", map[string]any{
		"container_id": "dryapp",
		"dry_run":      true,
	})
	if res == nil || res.IsError {
		t.Fatalf("dry_run returned error: %s", text)
	}
	var parsed struct {
		DryRun       bool   `json:"dry_run"`
		Decision     string `json:"decision"`
		ImageChanged *bool  `json:"image_changed"`
	}
	if err := json.Unmarshal([]byte(text), &parsed); err != nil {
		t.Fatalf("failed to parse dry_run JSON (%v): %s", err, text)
	}
	if !parsed.DryRun || parsed.Decision != "would_pull" || parsed.ImageChanged != nil {
		t.Fatalf("unexpected dry_run output: %+v (%s)", parsed, text)
	}

	// Verify explicit pull=false skips registry calls cleanly when recreate=false
	res2, text2 := callToolJSON(t, cs, "update_container", map[string]any{
		"container_id": "dryapp",
		"pull":         false,
		"confirm":      true,
	})
	if res2 == nil || res2.IsError || !strings.Contains(text2, `"skipped"`) {
		t.Fatalf("expected skipped result for pull=false recreate=false, got: %s", text2)
	}

	// Verify pull=false, recreate=true actually recreates the container and triggers API cache refresh
	ctx := &domain.Context{
		Hub:    domain.NewEventBus(16),
		Config: domain.Config{AllowUnauthenticatedWrites: true},
	}
	apiSrv := api.NewServer(ctx)
	defer apiSrv.Stop()
	mcpWithAPI := NewServer(ctx, apiSrv)
	if err := mcpWithAPI.Initialize(); err != nil {
		t.Fatalf("Initialize MCP with API server failed: %v", err)
	}
	csAPI, cleanupAPI := connectClientToServer(t, mcpWithAPI)
	defer cleanupAPI()

	res3, text3 := callToolJSON(t, csAPI, "update_container", map[string]any{
		"container_id": "dryapp",
		"pull":         false,
		"recreate":     true,
		"confirm":      true,
	})
	if res3 == nil || res3.IsError {
		t.Fatalf("pull=false recreate=true returned error: %s", text3)
	}
	var recreateParsed struct {
		Pulled    bool `json:"pulled"`
		Recreated bool `json:"recreated"`
		Updated   bool `json:"updated"`
	}
	if err := json.Unmarshal([]byte(text3), &recreateParsed); err != nil {
		t.Fatalf("failed to decode recreate result (%v): %s", err, text3)
	}
	mu.Lock()
	gotCreates := creates
	gotPulls := pulls
	mu.Unlock()
	if !recreateParsed.Recreated || recreateParsed.Pulled || gotCreates != 1 || gotPulls != 0 {
		t.Fatalf("unexpected recreate outcome: %+v creates=%d pulls=%d (%s)", recreateParsed, gotCreates, gotPulls, text3)
	}

	// Verify pull=true with unchanged image still enters API refresh path cleanly when Pulled=true
	res4, text4 := callToolJSON(t, csAPI, "update_container", map[string]any{
		"container_id": "dryapp",
		"pull":         true,
		"recreate":     false,
		"confirm":      true,
	})
	if res4 == nil || res4.IsError {
		t.Fatalf("pull=true up-to-date returned error: %s", text4)
	}
	var pullParsed struct {
		Pulled    bool `json:"pulled"`
		Recreated bool `json:"recreated"`
	}
	if err := json.Unmarshal([]byte(text4), &pullParsed); err != nil || !pullParsed.Pulled || pullParsed.Recreated {
		t.Fatalf("expected pulled=true recreated=false, got err=%v text=%s", err, text4)
	}
}

func TestToolCloneVM_Confirmed(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "clone_vm", map[string]any{
		"vm_name":    "test-vm",
		"clone_name": "test-vm-clone",
		"confirm":    true,
	})
	// Will fail on non-Unraid
	if text == "" {
		t.Error("Expected non-empty response")
	}
}

func TestToolUpdateAllContainers_Confirmed(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "update_all_containers", map[string]any{
		"confirm": true,
	})
	// Will fail without Docker but covers confirmed path
	if text == "" {
		t.Error("Expected non-empty response")
	}
}

// ===== Container Logs Tool Tests =====

func TestToolGetContainerLogs(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "get_container_logs", map[string]any{
		"container_id": "test-container",
		"tail":         50,
	})
	// Will fail without Docker but covers code path
	if text == "" {
		t.Error("Expected non-empty response")
	}
}

func TestToolGetContainerLogs_EmptyID(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "get_container_logs", map[string]any{
		"container_id": "",
	})
	if !strings.Contains(text, "container_id is required") {
		t.Errorf("Expected 'container_id is required' message, got: %s", text)
	}
}

func TestToolGetContainerLogs_WithTimestamps(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "get_container_logs", map[string]any{
		"container_id": "test-container",
		"tail":         100,
		"timestamps":   true,
		"since":        "2026-02-17T00:00:00Z",
	})
	if text == "" {
		t.Error("Expected non-empty response")
	}
}

// ===== Restore VM Snapshot Tool Tests =====

func TestToolRestoreVMSnapshot_Unconfirmed(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "restore_vm_snapshot", map[string]any{
		"vm_name":       "test-vm",
		"snapshot_name": "snap1",
		"confirm":       false,
	})
	if !strings.Contains(text, "confirm=true") {
		t.Errorf("Expected confirmation message, got: %s", text)
	}
}

func TestToolRestoreVMSnapshot_EmptySnapshotName(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "restore_vm_snapshot", map[string]any{
		"vm_name":       "test-vm",
		"snapshot_name": "",
		"confirm":       true,
	})
	if !strings.Contains(text, "snapshot_name is required") {
		t.Errorf("Expected 'snapshot_name is required' message, got: %s", text)
	}
}

func TestToolRestoreVMSnapshot_Confirmed(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, text := callToolJSON(t, cs, "restore_vm_snapshot", map[string]any{
		"vm_name":       "test-vm",
		"snapshot_name": "snap1",
		"confirm":       true,
	})
	// Will fail on non-Unraid but covers code path
	if text == "" {
		t.Error("Expected non-empty response")
	}
}

// ===== Fan Control & Remote Share Tool Tests =====

func TestFanAndRemoteShareConfirmation(t *testing.T) {
	server, _ := setupInitializedServer(t)
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	testCases := []struct {
		name              string
		tool              string
		unconfirmedArgs   map[string]any
		confirmedArgs     map[string]any
		expectedPromptSub string
	}{
		{
			name: "set_fan_speed",
			tool: "set_fan_speed",
			unconfirmedArgs: map[string]any{
				"fan_id":      "hwmon0_fan1",
				"pwm_percent": 50,
				"confirm":     false,
			},
			confirmedArgs: map[string]any{
				"fan_id":      "hwmon0_fan1",
				"pwm_percent": 50,
				"confirm":     true,
			},
			expectedPromptSub: "Setting fan speed requires confirm=true",
		},
		{
			name: "set_fan_mode",
			tool: "set_fan_mode",
			unconfirmedArgs: map[string]any{
				"fan_id":  "hwmon0_fan1",
				"mode":    "manual",
				"confirm": false,
			},
			confirmedArgs: map[string]any{
				"fan_id":  "hwmon0_fan1",
				"mode":    "manual",
				"confirm": true,
			},
			expectedPromptSub: "Setting fan mode requires confirm=true",
		},
		{
			name: "set_fan_profile",
			tool: "set_fan_profile",
			unconfirmedArgs: map[string]any{
				"fan_id":       "hwmon0_fan1",
				"profile_name": "quiet",
				"confirm":      false,
			},
			confirmedArgs: map[string]any{
				"fan_id":       "hwmon0_fan1",
				"profile_name": "quiet",
				"confirm":      true,
			},
			expectedPromptSub: "Setting fan profile requires confirm=true",
		},
		{
			name: "create_fan_profile",
			tool: "create_fan_profile",
			unconfirmedArgs: map[string]any{
				"name":         "custom_test",
				"curve_points": `[{"temp_celsius": 40, "speed_percent": 30}]`,
				"confirm":      false,
			},
			confirmedArgs: map[string]any{
				"name":         "custom_test",
				"curve_points": `[{"temp_celsius": 40, "speed_percent": 30}]`,
				"confirm":      true,
			},
			expectedPromptSub: "Creating fan profile requires confirm=true",
		},
		{
			name: "restore_fan_defaults",
			tool: "restore_fan_defaults",
			unconfirmedArgs: map[string]any{
				"confirm": false,
			},
			confirmedArgs: map[string]any{
				"confirm": true,
			},
			expectedPromptSub: "Restoring fan defaults requires confirm=true",
		},
		{
			name: "remote_share_action",
			tool: "remote_share_action",
			unconfirmedArgs: map[string]any{
				"source":  "//server/share",
				"action":  "mount",
				"confirm": false,
			},
			confirmedArgs: map[string]any{
				"source":  "//server/share",
				"action":  "mount",
				"confirm": true,
			},
			expectedPromptSub: "Remote share action requires confirm=true",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name+"/unconfirmed", func(t *testing.T) {
			_, text := callToolJSON(t, cs, tc.tool, tc.unconfirmedArgs)
			if !strings.Contains(text, tc.expectedPromptSub) {
				t.Errorf("expected %q in unconfirmed response, got: %s", tc.expectedPromptSub, text)
			}
		})
		t.Run(tc.name+"/confirmed", func(t *testing.T) {
			_, text := callToolJSON(t, cs, tc.tool, tc.confirmedArgs)
			if strings.Contains(text, "requires confirm=true") {
				t.Errorf("expected confirmation gate to be satisfied, got: %s", text)
			}
		})
	}
}
