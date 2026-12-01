package mcp

import (
	"strings"
	"testing"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
)

func TestMCPGetAndExecuteUserScriptValidation(t *testing.T) {
	// Read-only server must still expose get_user_script.
	mockCache := &MockCacheProvider{}
	roServer := NewServer(&domain.Context{Config: domain.Config{ReadOnly: true}}, mockCache)
	if err := roServer.Initialize(); err != nil {
		t.Fatalf("Initialize read-only failed: %v", err)
	}
	roClient, cleanupRO := connectClientToServer(t, roServer)
	defer cleanupRO()

	_, emptyGet := callToolJSON(t, roClient, "get_user_script", map[string]any{"script_name": ""})
	if !strings.Contains(emptyGet, "script_name is required") {
		t.Fatalf("expected script_name is required, got %q", emptyGet)
	}

	_, badGet := callToolJSON(t, roClient, "get_user_script", map[string]any{"script_name": "../etc/passwd"})
	if !strings.Contains(badGet, "invalid user script") {
		t.Fatalf("expected invalid user script error, got %q", badGet)
	}

	// Writable server validates confirm & args on execute_user_script (no duplicate user_script_run tool).
	rwServer, _ := setupInitializedServer(t)
	rwClient, cleanupRW := connectClientToServer(t, rwServer)
	defer cleanupRW()

	_, noConfirm := callToolJSON(t, rwClient, "execute_user_script", map[string]any{
		"script_name": "my-script",
		"args":        []string{"one", "two"},
		"confirm":     false,
	})
	if !strings.Contains(noConfirm, "not confirmed") {
		t.Fatalf("expected confirm guardrail, got %q", noConfirm)
	}

	_, nulArg := callToolJSON(t, rwClient, "execute_user_script", map[string]any{
		"script_name": "my-script",
		"args":        []string{"bad\x00arg"},
		"confirm":     true,
	})
	if !strings.Contains(nulArg, "Invalid script arguments") {
		t.Fatalf("expected invalid args rejection, got %q", nulArg)
	}

	_, missingExec := callToolJSON(t, rwClient, "execute_user_script", map[string]any{
		"script_name": "nonexistent-pr3-script",
		"args":        []string{"--dry-run"},
		"confirm":     true,
	})
	if !strings.Contains(missingExec, "Failed to execute script") {
		t.Fatalf("expected execution error for missing script, got %q", missingExec)
	}
}
