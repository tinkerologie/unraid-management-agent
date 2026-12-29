package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/api"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

type mcpNotificationsEnv struct {
	server     *Server
	apiServer  *api.Server
	cs         *mcp.ClientSession
	store      *domain.ToolPolicyStore
	unreadDir  string
	archiveDir string
}

func setupMCPNotificationsEnv(
	t *testing.T,
	readOnly bool,
	networkWriteLock bool,
	policies map[string]domain.ToolPolicyValue,
) *mcpNotificationsEnv {
	t.Helper()

	root := t.TempDir()
	unreadDir := filepath.Join(root, "unread")
	archiveDir := filepath.Join(root, "archive")
	if err := os.MkdirAll(unreadDir, 0o755); err != nil {
		t.Fatalf("mkdir unread: %v", err)
	}
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	restoreDirs := controllers.SetNotificationDirsForTest(unreadDir, archiveDir)
	t.Cleanup(restoreDirs)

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

	return &mcpNotificationsEnv{
		server:     server,
		apiServer:  apiSrv,
		cs:         cs,
		store:      store,
		unreadDir:  unreadDir,
		archiveDir: archiveDir,
	}
}

func writeTestNotifyFile(t *testing.T, dir, filename string, ts int64, event, subject, description, importance, link string) {
	t.Helper()
	content := strings.Join([]string{
		"timestamp=" + strconv.FormatInt(ts, 10),
		`event="` + event + `"`,
		`subject="` + subject + `"`,
		`description="` + description + `"`,
		`importance="` + importance + `"`,
		`link="` + link + `"`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, filename), []byte(content), 0o644); err != nil {
		t.Fatalf("write notify file %s: %v", filename, err)
	}
}

func TestNotificationToolsRegisteredAndCatalogMetadata(t *testing.T) {
	env := setupMCPNotificationsEnv(t, false, false, nil)

	toolsRes, err := env.cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	listed := make(map[string]*mcp.Tool, len(toolsRes.Tools))
	for _, tool := range toolsRes.Tools {
		listed[tool.Name] = tool
	}

	catalog := make(map[string]dto.MCPToolCatalogItem)
	for _, item := range env.store.GetCatalog(false) {
		catalog[item.Name] = item
	}

	expected := []struct {
		name        string
		readOnly    bool
		destructive bool
	}{
		{"get_warnings_and_alerts", true, false},
		{"create_notification", false, false},
		{"archive_notifications", false, false},
		{"unarchive_notifications", false, false},
		{"delete_archived_notifications", false, true},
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
		if item.Category != "notification" || item.ReadOnly != want.readOnly || item.Destructive != want.destructive {
			t.Errorf("catalog %q = %+v, want category=notification readOnly=%v destructive=%v",
				want.name, item, want.readOnly, want.destructive)
		}
	}
}

func TestMCPGetWarningsAndAlerts(t *testing.T) {
	env := setupMCPNotificationsEnv(t, false, false, nil)

	t.Run("empty cache returns empty JSON response", func(t *testing.T) {
		res, text := callToolJSON(t, env.cs, "get_warnings_and_alerts", nil)
		if res.IsError {
			t.Fatalf("unexpected tool error: %s", text)
		}
		var got dto.WarningsAndAlertsResponse
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("unmarshal response: %v (raw: %s)", err, text)
		}
		if got.Notifications == nil || len(got.Notifications) != 0 || got.Count != 0 || got.TotalUnique != 0 {
			t.Errorf("unexpected empty response: %+v", got)
		}
	})

	writeTestNotifyFile(t, env.unreadDir, "dup_old.notify", 1700000100, "Disk Temp", "High Temp", "Disk 1 hot", "alert", "/Main")
	writeTestNotifyFile(t, env.unreadDir, "dup_new.notify", 1700000300, "Disk Temp", "High Temp", "Disk 1 hot", "alert", "/Main")
	writeTestNotifyFile(t, env.unreadDir, "warn_mid.notify", 1700000200, "Parity", "Parity Warning", "Slow speed", "warning", "")
	writeTestNotifyFile(t, env.unreadDir, "info_only.notify", 1700000400, "Info", "OK", "All fine", "info", "")
	writeTestNotifyFile(t, env.unreadDir, "normal_only.notify", 1700000500, "Normal", "OK", "All fine", "normal", "")
	writeTestNotifyFile(t, env.archiveDir, "archived_alert.notify", 1700000600, "Old Alert", "Archived", "Already handled", "alert", "")
	env.apiServer.RefreshNotificationsCache()

	t.Run("deduplicates unread warnings and alerts newest-first", func(t *testing.T) {
		res, text := callToolJSON(t, env.cs, "get_warnings_and_alerts", nil)
		if res.IsError {
			t.Fatalf("unexpected tool error: %s", text)
		}
		var got dto.WarningsAndAlertsResponse
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("unmarshal response: %v (raw: %s)", err, text)
		}
		if got.Count != 2 || got.TotalUnique != 2 || len(got.Notifications) != 2 {
			t.Fatalf("got count=%d total_unique=%d len=%d, want 2/2/2", got.Count, got.TotalUnique, len(got.Notifications))
		}
		if got.Notifications[0].ID != "dup_new.notify" {
			t.Errorf("first notification = %q, want dup_new.notify", got.Notifications[0].ID)
		}
		if got.Notifications[1].ID != "warn_mid.notify" {
			t.Errorf("second notification = %q, want warn_mid.notify", got.Notifications[1].ID)
		}
	})

	t.Run("respects optional limit and preserves total_unique", func(t *testing.T) {
		res, text := callToolJSON(t, env.cs, "get_warnings_and_alerts", map[string]any{"limit": 1})
		if res.IsError {
			t.Fatalf("unexpected tool error: %s", text)
		}
		var got dto.WarningsAndAlertsResponse
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("unmarshal response: %v (raw: %s)", err, text)
		}
		if got.Count != 1 || got.TotalUnique != 2 || len(got.Notifications) != 1 {
			t.Fatalf("got count=%d total_unique=%d len=%d, want 1/2/1", got.Count, got.TotalUnique, len(got.Notifications))
		}
	})

	t.Run("rejects invalid limit bounds", func(t *testing.T) {
		for _, badLimit := range []int{0, -5, 201} {
			res, text := callToolJSON(t, env.cs, "get_warnings_and_alerts", map[string]any{"limit": badLimit})
			if !res.IsError {
				t.Errorf("limit=%d expected IsError=true, got text: %s", badLimit, text)
			}
		}
	})
}

func TestMCPCreateNotification(t *testing.T) {
	env := setupMCPNotificationsEnv(t, false, false, nil)

	t.Run("validates required title and importance", func(t *testing.T) {
		cases := []struct {
			name string
			args map[string]any
		}{
			{"missing title", map[string]any{"title": "   ", "importance": "alert"}},
			{"missing importance", map[string]any{"title": "Disk Alert", "importance": ""}},
			{"invalid importance", map[string]any{"title": "Disk Alert", "importance": "critical"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				res, text := callToolJSON(t, env.cs, "create_notification", tc.args)
				if !res.IsError {
					t.Errorf("expected IsError=true for %s, got: %s", tc.name, text)
				}
			})
		}
	})

	t.Run("creates notification, refreshes cache, and deduplicates with if_unique", func(t *testing.T) {
		res, text := callToolJSON(t, env.cs, "create_notification", map[string]any{
			"title":       "SMART Alert",
			"subject":     "Disk 1",
			"description": "Reallocated sectors increased",
			"importance":  "alert",
			"link":        "/Main",
			"if_unique":   true,
		})
		if res.IsError {
			t.Fatalf("unexpected error: %s", text)
		}
		var created dto.NotificationCreateResponse
		if err := json.Unmarshal([]byte(text), &created); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !created.Created || created.Deduplicated || created.ID == "" {
			t.Fatalf("unexpected create response: %+v", created)
		}

		// Cache must already contain the created alert without any manual refresh.
		wRes, wText := callToolJSON(t, env.cs, "get_warnings_and_alerts", nil)
		if wRes.IsError {
			t.Fatalf("get_warnings_and_alerts error: %s", wText)
		}
		var warnings dto.WarningsAndAlertsResponse
		if err := json.Unmarshal([]byte(wText), &warnings); err != nil {
			t.Fatalf("unmarshal warnings: %v", err)
		}
		if warnings.Count != 1 || warnings.Notifications[0].ID != created.ID {
			t.Errorf("cache not refreshed immediately: %+v", warnings)
		}

		// Calling again with if_unique=true must deduplicate against live unread file.
		dupRes, dupText := callToolJSON(t, env.cs, "create_notification", map[string]any{
			"title":       "SMART Alert",
			"subject":     "Disk 1",
			"description": "Reallocated sectors increased",
			"importance":  "alert",
			"link":        "/Main",
			"if_unique":   true,
		})
		if dupRes.IsError {
			t.Fatalf("unexpected error on deduplicated call: %s", dupText)
		}
		var dedup dto.NotificationCreateResponse
		if err := json.Unmarshal([]byte(dupText), &dedup); err != nil {
			t.Fatalf("unmarshal dedup: %v", err)
		}
		if dedup.Created || !dedup.Deduplicated || dedup.ExistingID != created.ID {
			t.Errorf("expected deduplicated response referencing %q, got: %+v", created.ID, dedup)
		}
	})
}

func TestMCPArchiveNotifications(t *testing.T) {
	env := setupMCPNotificationsEnv(t, false, false, nil)

	writeTestNotifyFile(t, env.unreadDir, "a_warn.notify", 1700000100, "Warn A", "Sub", "Desc", "warning", "")
	writeTestNotifyFile(t, env.unreadDir, "b_info.notify", 1700000200, "Info B", "Sub", "Desc", "info", "")
	writeTestNotifyFile(t, env.unreadDir, "c_normal.notify", 1700000300, "Normal C", "Sub", "Desc", "normal", "")
	env.apiServer.RefreshNotificationsCache()

	t.Run("rejects invalid argument combinations", func(t *testing.T) {
		cases := []struct {
			name string
			args map[string]any
		}{
			{"neither ids nor all", map[string]any{}},
			{"both ids and all", map[string]any{"ids": []string{"a_warn.notify"}, "all": true, "confirm": true}},
			{"importance with ids", map[string]any{"ids": []string{"a_warn.notify"}, "importance": "warning"}},
			{"empty ids slice", map[string]any{"ids": []string{}}},
			{"traversal id aborts batch", map[string]any{"ids": []string{"a_warn.notify", "../evil.notify"}}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				res, text := callToolJSON(t, env.cs, "archive_notifications", tc.args)
				if !res.IsError {
					t.Errorf("expected IsError=true for %s, got: %s", tc.name, text)
				}
			})
		}
		// Ensure fail-fast traversal check did not move a_warn.notify.
		if _, err := os.Stat(filepath.Join(env.unreadDir, "a_warn.notify")); err != nil {
			t.Fatalf("a_warn.notify should remain unread after fail-fast error: %v", err)
		}
	})

	t.Run("batch ids archives found items, reports missing, refreshes cache", func(t *testing.T) {
		res, text := callToolJSON(t, env.cs, "archive_notifications", map[string]any{
			"ids": []string{"a_warn.notify", "missing.notify"},
		})
		if res.IsError {
			t.Fatalf("unexpected error: %s", text)
		}
		var batch dto.NotificationBatchResponse
		if err := json.Unmarshal([]byte(text), &batch); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if batch.Succeeded != 1 || batch.Failed != 1 || batch.Overview.Unread.Total != 2 || batch.Overview.Archive.Total != 1 {
			t.Errorf("unexpected batch result: %+v", batch)
		}
		if env.apiServer.GetNotificationsCache().Overview.Unread.Total != 2 {
			t.Errorf("cache not refreshed after batch archive")
		}
	})

	t.Run("all=true requires confirm=true and supports normalized importance filter", func(t *testing.T) {
		_, promptText := callToolJSON(t, env.cs, "archive_notifications", map[string]any{
			"all":        true,
			"importance": "info",
		})
		if !strings.Contains(promptText, "confirm=true") {
			t.Fatalf("expected confirm=true prompt, got: %s", promptText)
		}
		// Nothing moved yet.
		if _, err := os.Stat(filepath.Join(env.unreadDir, "b_info.notify")); err != nil {
			t.Fatalf("b_info.notify moved despite missing confirm: %v", err)
		}

		res, text := callToolJSON(t, env.cs, "archive_notifications", map[string]any{
			"all":        true,
			"importance": "info",
			"confirm":    true,
		})
		if res.IsError {
			t.Fatalf("unexpected error: %s", text)
		}
		var bulk dto.NotificationBulkResponse
		if err := json.Unmarshal([]byte(text), &bulk); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		// Both "info" and "normal" normalize to "info".
		if bulk.AffectedCount != 2 || bulk.Overview.Unread.Total != 0 || bulk.Overview.Archive.Total != 3 {
			t.Errorf("unexpected bulk archive result: %+v", bulk)
		}
		if env.apiServer.GetNotificationsCache().Overview.Unread.Total != 0 {
			t.Errorf("cache not refreshed after bulk archive")
		}
	})
}

func TestMCPUnarchiveNotifications(t *testing.T) {
	env := setupMCPNotificationsEnv(t, false, false, nil)

	// Creation copy protection: keep.notify exists in both unread (with link) and archive.
	writeTestNotifyFile(t, env.unreadDir, "keep.notify", 1700000100, "Keep", "Live", "With link", "alert", "/Dashboard")
	writeTestNotifyFile(t, env.archiveDir, "keep.notify", 1700000100, "Keep", "Copy", "Without link", "alert", "")
	writeTestNotifyFile(t, env.archiveDir, "arch_warn.notify", 1700000200, "Warn", "Archived", "Desc", "warning", "")
	writeTestNotifyFile(t, env.archiveDir, "arch_info.notify", 1700000300, "Info", "Archived", "Desc", "normal", "")
	env.apiServer.RefreshNotificationsCache()

	t.Run("rejects invalid argument combinations", func(t *testing.T) {
		for _, args := range []map[string]any{
			{},
			{"ids": []string{"arch_warn.notify"}, "all": true, "confirm": true},
			{"ids": []string{"arch_warn.notify"}, "importance": "warning"},
			{"ids": []string{"../escape.notify"}},
		} {
			res, text := callToolJSON(t, env.cs, "unarchive_notifications", args)
			if !res.IsError {
				t.Errorf("expected IsError=true for %v, got: %s", args, text)
			}
		}
	})

	t.Run("batch ids protects live unread creation copy and unarchives others", func(t *testing.T) {
		res, text := callToolJSON(t, env.cs, "unarchive_notifications", map[string]any{
			"ids": []string{"keep.notify", "arch_warn.notify", "missing.notify"},
		})
		if res.IsError {
			t.Fatalf("unexpected error: %s", text)
		}
		var batch dto.NotificationBatchResponse
		if err := json.Unmarshal([]byte(text), &batch); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if batch.Succeeded != 1 || batch.Skipped != 1 || batch.Failed != 1 {
			t.Errorf("got succeeded=%d skipped=%d failed=%d, want 1/1/1", batch.Succeeded, batch.Skipped, batch.Failed)
		}
		// Verify live unread keep.notify preserved its link.
		raw, err := os.ReadFile(filepath.Join(env.unreadDir, "keep.notify"))
		if err != nil || !strings.Contains(string(raw), "/Dashboard") {
			t.Errorf("live unread keep.notify was overwritten: %q (err=%v)", string(raw), err)
		}
	})

	t.Run("all=true requires confirm=true and skips unread creation copies", func(t *testing.T) {
		_, promptText := callToolJSON(t, env.cs, "unarchive_notifications", map[string]any{
			"all": true,
		})
		if !strings.Contains(promptText, "confirm=true") {
			t.Fatalf("expected confirm=true prompt, got: %s", promptText)
		}

		res, text := callToolJSON(t, env.cs, "unarchive_notifications", map[string]any{
			"all":     true,
			"confirm": true,
		})
		if res.IsError {
			t.Fatalf("unexpected error: %s", text)
		}
		var bulk dto.NotificationBulkResponse
		if err := json.Unmarshal([]byte(text), &bulk); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if bulk.AffectedCount != 1 || bulk.SkippedCount != 1 {
			t.Errorf("got affected=%d skipped=%d, want 1/1 (arch_info unarchived, keep skipped)", bulk.AffectedCount, bulk.SkippedCount)
		}
		if env.apiServer.GetNotificationsCache().Overview.Unread.Total != 3 {
			t.Errorf("cache not refreshed after bulk unarchive: unread=%d", env.apiServer.GetNotificationsCache().Overview.Unread.Total)
		}
	})
}

func TestMCPDeleteArchivedNotifications(t *testing.T) {
	env := setupMCPNotificationsEnv(t, false, false, nil)

	writeTestNotifyFile(t, env.unreadDir, "unread.notify", 1700000100, "Unread", "Stay", "Desc", "alert", "")
	writeTestNotifyFile(t, env.archiveDir, "old1.notify", 1700000200, "Old 1", "Purge", "Desc", "info", "")
	writeTestNotifyFile(t, env.archiveDir, "old2.notify", 1700000300, "Old 2", "Purge", "Desc", "warning", "")
	keepNotePath := filepath.Join(env.archiveDir, "README.txt")
	if err := os.WriteFile(keepNotePath, []byte("keep me"), 0o644); err != nil {
		t.Fatalf("write keep file: %v", err)
	}
	subDirPath := filepath.Join(env.archiveDir, "subdir")
	if err := os.MkdirAll(subDirPath, 0o755); err != nil {
		t.Fatalf("mkdir subdir: %v", err)
	}
	env.apiServer.RefreshNotificationsCache()

	// Without confirm=true, must refuse and preserve files.
	_, promptText := callToolJSON(t, env.cs, "delete_archived_notifications", map[string]any{})
	if !strings.Contains(promptText, "confirm=true") {
		t.Fatalf("expected confirm=true prompt, got: %s", promptText)
	}
	if _, err := os.Stat(filepath.Join(env.archiveDir, "old1.notify")); err != nil {
		t.Fatalf("old1.notify removed without confirm: %v", err)
	}

	// With confirm=true, purges archived .notify files only.
	res, text := callToolJSON(t, env.cs, "delete_archived_notifications", map[string]any{"confirm": true})
	if res.IsError {
		t.Fatalf("unexpected error: %s", text)
	}
	var bulk dto.NotificationBulkResponse
	if err := json.Unmarshal([]byte(text), &bulk); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if bulk.AffectedCount != 2 || bulk.Overview.Archive.Total != 0 || bulk.Overview.Unread.Total != 1 {
		t.Errorf("unexpected purge response: %+v", bulk)
	}
	if _, err := os.Stat(keepNotePath); err != nil {
		t.Errorf("non-.notify file should be preserved: %v", err)
	}
	if _, err := os.Stat(subDirPath); err != nil {
		t.Errorf("subdirectory should be preserved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(env.unreadDir, "unread.notify")); err != nil {
		t.Errorf("unread notification should be preserved: %v", err)
	}
	if env.apiServer.GetNotificationsCache().Overview.Archive.Total != 0 {
		t.Errorf("cache not refreshed after archive purge")
	}
}

func TestMCPNotificationSecurityAndPolicies(t *testing.T) {
	writeTools := []struct {
		name string
		args map[string]any
	}{
		{"create_notification", map[string]any{"title": "Test", "importance": "info", "confirm": true}},
		{"archive_notifications", map[string]any{"all": true, "confirm": true}},
		{"unarchive_notifications", map[string]any{"all": true, "confirm": true}},
		{"delete_archived_notifications", map[string]any{"confirm": true}},
	}

	t.Run("MCP global read-only blocks all write tools and allows get_warnings_and_alerts", func(t *testing.T) {
		env := setupMCPNotificationsEnv(t, true, false, nil)
		for _, tc := range writeTools {
			_, text := callToolJSON(t, env.cs, tc.name, tc.args)
			if !strings.Contains(text, "read-only mode") {
				t.Errorf("%s expected read-only block, got: %s", tc.name, text)
			}
		}
		res, text := callToolJSON(t, env.cs, "get_warnings_and_alerts", nil)
		if res.IsError || strings.Contains(text, "read-only mode") {
			t.Errorf("get_warnings_and_alerts should succeed in read-only mode, got: %s", text)
		}
	})

	t.Run("ADR 0005 network write lock blocks all write tools", func(t *testing.T) {
		env := setupMCPNotificationsEnv(t, false, true, nil)
		for _, tc := range writeTools {
			_, text := callToolJSON(t, env.cs, tc.name, tc.args)
			if text != writesLockedBlockedMessage {
				t.Errorf("%s expected network write lock message, got: %s", tc.name, text)
			}
		}
		res, text := callToolJSON(t, env.cs, "get_warnings_and_alerts", nil)
		if res.IsError {
			t.Errorf("get_warnings_and_alerts should succeed under network write lock, got: %s", text)
		}
	})

	t.Run("per-tool hidden hides tool from ListTools and blocks CallTool", func(t *testing.T) {
		env := setupMCPNotificationsEnv(t, false, false, map[string]domain.ToolPolicyValue{
			"delete_archived_notifications": domain.PolicyHidden,
		})
		toolsRes, err := env.cs.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatalf("ListTools: %v", err)
		}
		for _, tool := range toolsRes.Tools {
			if tool.Name == "delete_archived_notifications" {
				t.Fatalf("delete_archived_notifications should be hidden from ListTools")
			}
		}
		if _, err := env.cs.CallTool(context.Background(), &mcp.CallToolParams{
			Name:      "delete_archived_notifications",
			Arguments: map[string]any{"confirm": true},
		}); err == nil {
			t.Errorf("expected CallTool on hidden tool to fail")
		}
	})

	t.Run("per-tool read_only blocks write tool", func(t *testing.T) {
		env := setupMCPNotificationsEnv(t, false, false, map[string]domain.ToolPolicyValue{
			"create_notification": domain.PolicyReadOnly,
		})
		_, text := callToolJSON(t, env.cs, "create_notification", map[string]any{
			"title":      "Blocked",
			"importance": "info",
		})
		if !strings.Contains(text, "set to read-only") {
			t.Errorf("expected read-only policy message, got: %s", text)
		}
	})

	t.Run("per-tool ask enforces confirm=true on non-destructive notification writes", func(t *testing.T) {
		env := setupMCPNotificationsEnv(t, false, false, map[string]domain.ToolPolicyValue{
			"create_notification":   domain.PolicyAsk,
			"archive_notifications": domain.PolicyAsk,
		})
		writeTestNotifyFile(t, env.unreadDir, "item.notify", 1700000100, "Item", "Sub", "Desc", "info", "")

		_, text := callToolJSON(t, env.cs, "create_notification", map[string]any{
			"title":      "Ask Test",
			"importance": "info",
		})
		if !strings.Contains(text, "confirm=true") {
			t.Errorf("create_notification under PolicyAsk expected confirm=true prompt, got: %s", text)
		}

		_, text = callToolJSON(t, env.cs, "archive_notifications", map[string]any{
			"ids": []string{"item.notify"},
		})
		if !strings.Contains(text, "confirm=true") {
			t.Errorf("archive_notifications(ids) under PolicyAsk expected confirm=true prompt, got: %s", text)
		}

		// With confirm=true, succeeds.
		res, text := callToolJSON(t, env.cs, "archive_notifications", map[string]any{
			"ids":     []string{"item.notify"},
			"confirm": true,
		})
		if res.IsError || !strings.Contains(text, `"succeeded": 1`) {
			t.Errorf("archive_notifications(ids, confirm=true) under PolicyAsk failed: %s", text)
		}
	})

	t.Run("per-tool allow bypasses confirm=true on bulk-all and destructive purge", func(t *testing.T) {
		env := setupMCPNotificationsEnv(t, false, false, map[string]domain.ToolPolicyValue{
			"archive_notifications":         domain.PolicyAllow,
			"unarchive_notifications":       domain.PolicyAllow,
			"delete_archived_notifications": domain.PolicyAllow,
		})
		writeTestNotifyFile(t, env.unreadDir, "one.notify", 1700000100, "One", "Sub", "Desc", "info", "")
		env.apiServer.RefreshNotificationsCache()

		res, text := callToolJSON(t, env.cs, "archive_notifications", map[string]any{"all": true})
		if res.IsError || !strings.Contains(text, `"affected_count": 1`) {
			t.Fatalf("archive_notifications(all=true) under PolicyAllow failed: %s", text)
		}

		res, text = callToolJSON(t, env.cs, "unarchive_notifications", map[string]any{"all": true})
		if res.IsError || !strings.Contains(text, `"affected_count": 1`) {
			t.Fatalf("unarchive_notifications(all=true) under PolicyAllow failed: %s", text)
		}

		// Move back to archive then purge without confirm=true under PolicyAllow.
		res, text = callToolJSON(t, env.cs, "archive_notifications", map[string]any{"all": true})
		if res.IsError {
			t.Fatalf("re-archive failed: %s", text)
		}
		res, text = callToolJSON(t, env.cs, "delete_archived_notifications", map[string]any{})
		if res.IsError || !strings.Contains(text, `"affected_count": 1`) {
			t.Fatalf("delete_archived_notifications under PolicyAllow failed: %s", text)
		}
	})
}

func TestMCPNotifications_EdgeAndErrorPaths(t *testing.T) {
	t.Run("get_warnings_and_alerts fills zero cached timestamp", func(t *testing.T) {
		env := setupMCPNotificationsEnv(t, false, false, nil)
		env.apiServer.StoreNotificationsCache(&dto.NotificationList{
			Notifications: []dto.Notification{
				{ID: "w1.notify", Type: "unread", Importance: "warning", Title: "Warn"},
			},
		})
		res, text := callToolJSON(t, env.cs, "get_warnings_and_alerts", nil)
		if res.IsError {
			t.Fatalf("unexpected tool error: %s", text)
		}
		var out dto.WarningsAndAlertsResponse
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if out.Count != 1 || out.Timestamp.IsZero() {
			t.Fatalf("unexpected response: %+v", out)
		}
	})

	t.Run("bulk all and purge surface controller errors as tool errors", func(t *testing.T) {
		env := setupMCPNotificationsEnv(t, false, false, nil)
		res, text := callToolJSON(t, env.cs, "archive_notifications", map[string]any{
			"all":        true,
			"importance": "bogus",
			"confirm":    true,
		})
		if !res.IsError || !strings.Contains(text, "Failed to archive all notifications") {
			t.Errorf("expected tool error for invalid bulk importance, got isError=%v text=%s", res.IsError, text)
		}

		// Replace archive dir with a regular file so PurgeArchivedNotifications returns an error.
		archiveAsFile := filepath.Join(t.TempDir(), "archive-file")
		if err := os.WriteFile(archiveAsFile, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		restore := controllers.SetNotificationDirsForTest(env.unreadDir, archiveAsFile)
		defer restore()

		res, text = callToolJSON(t, env.cs, "delete_archived_notifications", map[string]any{
			"confirm": true,
		})
		if !res.IsError || !strings.Contains(text, "Failed to delete archived notifications") {
			t.Errorf("expected tool error for purge failure, got isError=%v text=%s", res.IsError, text)
		}
	})
}
