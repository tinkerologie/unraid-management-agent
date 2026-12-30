package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/api"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

type mcpAutostartDockerEngine struct {
	containers map[string]struct {
		id   string
		name string
	}
}

func newMCPAutostartDockerEngine() *mcpAutostartDockerEngine {
	e := &mcpAutostartDockerEngine{
		containers: make(map[string]struct {
			id   string
			name string
		}),
	}
	add := func(id, name string) {
		entry := struct {
			id   string
			name string
		}{id: id, name: name}
		e.containers[name] = entry
		e.containers[id] = entry
		if len(id) >= 12 {
			e.containers[id[:12]] = entry
		}
	}
	add("1111111111111111111111111111111111111111111111111111111111111111", "plex")
	add("2222222222222222222222222222222222222222222222222222222222222222", "sonarr")
	add("3333333333333333333333333333333333333333333333333333333333333333", "radarr")
	return e
}

func (e *mcpAutostartDockerEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if strings.HasSuffix(r.URL.Path, "/_ping") {
		w.Header().Set("API-Version", "1.48")
		_, _ = w.Write([]byte(`"OK"`))
		return
	}
	if strings.HasSuffix(r.URL.Path, "/json") && strings.Contains(r.URL.Path, "/containers/") {
		idx := strings.Index(r.URL.Path, "/containers/")
		ref := strings.TrimSuffix(r.URL.Path[idx+len("/containers/"):], "/json")
		if c, ok := e.containers[ref]; ok {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":   c.id,
				"Name": "/" + c.name,
				"State": map[string]any{
					"Status":    "running",
					"Running":   true,
					"StartedAt": "2026-05-01T00:00:00Z",
				},
				"Config": map[string]any{
					"Image": "example/" + c.name + ":latest",
				},
				"HostConfig": map[string]any{},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "No such container: " + ref})
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

func setupMCPAutostartEnv(t *testing.T, ctx *domain.Context) (string, *Server, *mcp.ClientSession) {
	t.Helper()
	dockerSrv := httptest.NewServer(newMCPAutostartDockerEngine())
	t.Cleanup(dockerSrv.Close)
	t.Setenv("DOCKER_HOST", dockerSrv.URL)

	autostartPath := filepath.Join(t.TempDir(), "unraid-autostart")
	t.Cleanup(controllers.SetDockerAutostartFile(autostartPath))
	t.Cleanup(collectors.SetDockerAutostartFile(autostartPath))

	if ctx == nil {
		ctx = &domain.Context{Version: "test"}
	}
	apiSrv := api.NewServer(ctx)
	t.Cleanup(apiSrv.Stop)
	server := NewServer(ctx, apiSrv)
	if err := server.Initialize(); err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}
	cs, cleanup := connectClientToServer(t, server)
	t.Cleanup(cleanup)
	return autostartPath, server, cs
}

func TestMCPSetContainerAutostart_WithWaitSeconds(t *testing.T) {
	path, _, cs := setupMCPAutostartEnv(t, nil)

	// Enable with wait_seconds=30
	_, text := callToolJSON(t, cs, "set_container_autostart", map[string]any{
		"container_id": "plex",
		"enabled":      true,
		"wait_seconds": 30,
	})
	if !strings.Contains(text, "Autostart enabled") {
		t.Fatalf("unexpected response: %q", text)
	}
	got, _ := os.ReadFile(path)
	if string(got) != "plex 30\n" {
		t.Fatalf("file = %q, want %q", string(got), "plex 30\n")
	}

	// Omitting wait_seconds preserves wait=30
	_, text = callToolJSON(t, cs, "set_container_autostart", map[string]any{
		"container_id": "111111111111",
		"enabled":      true,
	})
	if !strings.Contains(text, "Autostart enabled") {
		t.Fatalf("unexpected preserve response: %q", text)
	}
	got, _ = os.ReadFile(path)
	if string(got) != "plex 30\n" {
		t.Fatalf("wait delay not preserved: %q", string(got))
	}

	// Explicit wait_seconds=0 clears wait delay
	_, text = callToolJSON(t, cs, "set_container_autostart", map[string]any{
		"container_id": "plex",
		"enabled":      true,
		"wait_seconds": 0,
	})
	if !strings.Contains(text, "Autostart enabled") {
		t.Fatalf("unexpected clear wait response: %q", text)
	}
	got, _ = os.ReadFile(path)
	if string(got) != "plex\n" {
		t.Fatalf("wait delay not cleared: %q", string(got))
	}

	// Out-of-range wait_seconds is rejected cleanly
	_, text = callToolJSON(t, cs, "set_container_autostart", map[string]any{
		"container_id": "plex",
		"enabled":      true,
		"wait_seconds": 3601,
	})
	if !strings.Contains(text, "wait_seconds") {
		t.Fatalf("expected wait_seconds error, got %q", text)
	}
	got, _ = os.ReadFile(path)
	if string(got) != "plex\n" {
		t.Fatalf("file mutated on out-of-range wait: %q", string(got))
	}

	// Disable removes waited entry cleanly
	if err := os.WriteFile(path, []byte("sonarr\nplex 25\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, text = callToolJSON(t, cs, "set_container_autostart", map[string]any{
		"container_id": "plex",
		"enabled":      false,
	})
	if !strings.Contains(text, "Autostart disabled") {
		t.Fatalf("unexpected disable response: %q", text)
	}
	got, _ = os.ReadFile(path)
	if string(got) != "sonarr\n" {
		t.Fatalf("file after disable = %q, want %q", string(got), "sonarr\n")
	}
}

func TestMCPSetDockerAutostartOrder(t *testing.T) {
	path, _, cs := setupMCPAutostartEnv(t, nil)

	_, text := callToolJSON(t, cs, "set_docker_autostart_order", map[string]any{
		"containers": []map[string]any{
			{"id": "333333333333", "auto_start": true, "wait_seconds": 20},
			{"id": "sonarr", "auto_start": false},
			{"id": "plex", "auto_start": true},
		},
	})
	var res dto.DockerAutostartOrderResult
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		t.Fatalf("unmarshal order result: %v (%s)", err, text)
	}
	if res.EnabledCount != 2 || res.FileRemoved || len(res.Containers) != 3 {
		t.Fatalf("unexpected result: %+v", res)
	}
	got, _ := os.ReadFile(path)
	if string(got) != "radarr 20\nplex\n" {
		t.Fatalf("file = %q, want %q", string(got), "radarr 20\nplex\n")
	}

	// Validation error (duplicate resolved ref) leaves file untouched
	_, errText := callToolJSON(t, cs, "set_docker_autostart_order", map[string]any{
		"containers": []map[string]any{
			{"id": "111111111111", "auto_start": true},
			{"id": "plex", "auto_start": true},
		},
	})
	if !strings.Contains(strings.ToLower(errText), "duplicate") {
		t.Fatalf("expected duplicate error, got %q", errText)
	}
	got, _ = os.ReadFile(path)
	if string(got) != "radarr 20\nplex\n" {
		t.Fatalf("file mutated after duplicate error: %q", string(got))
	}

	// Zero enabled entries removes file
	_, clearText := callToolJSON(t, cs, "set_docker_autostart_order", map[string]any{
		"containers": []map[string]any{
			{"id": "plex", "auto_start": false},
		},
	})
	var clearRes dto.DockerAutostartOrderResult
	if err := json.Unmarshal([]byte(clearText), &clearRes); err != nil {
		t.Fatalf("unmarshal clear result: %v (%s)", err, clearText)
	}
	if clearRes.EnabledCount != 0 || !clearRes.FileRemoved {
		t.Fatalf("unexpected clear result: %+v", clearRes)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected autostart file removed, stat err = %v", err)
	}
}

func TestMCPReadToolsExposeAutostartFields(t *testing.T) {
	mockCache := newMockCacheProvider()
	mockCache.containers = []dto.ContainerInfo{
		{ID: "111111111111", Name: "plex", State: "running", AutoStart: true, AutoStartOrder: 1, AutoStartWait: 30},
		{ID: "222222222222", Name: "sonarr", State: "exited", AutoStart: false},
	}
	server := NewServer(&domain.Context{Version: "test"}, mockCache)
	if err := server.Initialize(); err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, listText := callToolJSON(t, cs, "list_containers", nil)
	var wire []map[string]any
	if err := json.Unmarshal([]byte(listText), &wire); err != nil {
		t.Fatalf("unmarshal list_containers: %v (%s)", err, listText)
	}
	if len(wire) != 2 || wire[0]["auto_start"] != true || wire[0]["auto_start_order"] != float64(1) || wire[0]["auto_start_wait"] != float64(30) {
		t.Fatalf("unexpected list_containers wire payload: %v", wire)
	}
	if wire[1]["auto_start"] != false {
		t.Fatalf("expected auto_start=false for sonarr, got %v", wire[1])
	}

	_, infoText := callToolJSON(t, cs, "get_container_info", map[string]any{"container_id": "plex"})
	var detail map[string]any
	if err := json.Unmarshal([]byte(infoText), &detail); err != nil {
		t.Fatalf("unmarshal get_container_info: %v (%s)", err, infoText)
	}
	if detail["auto_start"] != true || detail["auto_start_order"] != float64(1) || detail["auto_start_wait"] != float64(30) {
		t.Fatalf("unexpected get_container_info wire payload: %v", detail)
	}
}

func TestMCPAutostartTools_ReadOnlyWriteLockAndToolPolicy(t *testing.T) {
	t.Run("MCP read-only mode blocks both autostart write tools", func(t *testing.T) {
		_, _, cs := setupMCPAutostartEnv(t, &domain.Context{Version: "test", ReadOnly: true})

		for _, tc := range []struct {
			tool string
			args map[string]any
		}{
			{"set_container_autostart", map[string]any{"container_id": "plex", "enabled": true}},
			{"set_docker_autostart_order", map[string]any{"containers": []map[string]any{{"id": "plex", "auto_start": true}}}},
		} {
			_, text := callToolJSON(t, cs, tc.tool, tc.args)
			if !strings.Contains(text, "read-only mode") {
				t.Errorf("%s not blocked in read-only mode: %q", tc.tool, text)
			}
		}
	})

	t.Run("network write lock blocks set_docker_autostart_order", func(t *testing.T) {
		_, server, cs := setupMCPAutostartEnv(t, &domain.Context{Version: "test"})
		server.SetNetworkWriteLock(true)

		_, text := callToolJSON(t, cs, "set_docker_autostart_order", map[string]any{
			"containers": []map[string]any{{"id": "plex", "auto_start": true}},
		})
		if !strings.Contains(text, "API_TOKEN") {
			t.Errorf("expected network write lock message, got: %q", text)
		}
	})

	t.Run("ToolPolicyStore catalog metadata and per-tool policies", func(t *testing.T) {
		_, server, cs := setupMCPAutostartEnv(t, &domain.Context{Version: "test"})

		catalog := server.GetToolPolicyStore().GetCatalog(false)
		byName := make(map[string]dto.MCPToolCatalogItem, len(catalog))
		for _, item := range catalog {
			byName[item.Name] = item
		}
		for name, wantDestructive := range map[string]bool{"set_container_autostart": false, "set_docker_autostart_order": true} {
			item, ok := byName[name]
			if !ok {
				t.Fatalf("tool %q missing from ToolPolicyStore catalog", name)
			}
			if item.Category != "docker" || item.ReadOnly || item.Destructive != wantDestructive {
				t.Errorf("catalog %q = %+v, want category=docker readOnly=false destructive=%v", name, item, wantDestructive)
			}
		}

		// Per-tool policy: read_only blocks execution
		server.GetToolPolicyStore().Replace(map[string]domain.ToolPolicyValue{
			"set_docker_autostart_order": domain.PolicyReadOnly,
		})
		_, blockedText := callToolJSON(t, cs, "set_docker_autostart_order", map[string]any{
			"containers": []map[string]any{{"id": "plex", "auto_start": true}},
		})
		if !strings.Contains(blockedText, "read-only") {
			t.Errorf("expected per-tool read_only block, got: %q", blockedText)
		}

		// Per-tool policy: ask requires confirm=true
		server.GetToolPolicyStore().Replace(map[string]domain.ToolPolicyValue{
			"set_docker_autostart_order": domain.PolicyAsk,
		})
		_, askText := callToolJSON(t, cs, "set_docker_autostart_order", map[string]any{
			"containers": []map[string]any{{"id": "plex", "auto_start": true}},
		})
		if !strings.Contains(askText, "Confirmation required") {
			t.Errorf("expected ask policy confirmation gate, got: %q", askText)
		}

		// Per-tool policy: hidden hides tool from tools/call
		server.GetToolPolicyStore().Replace(map[string]domain.ToolPolicyValue{
			"set_docker_autostart_order": domain.PolicyHidden,
		})
		_, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
			Name:      "set_docker_autostart_order",
			Arguments: map[string]any{"containers": []map[string]any{}},
		})
		if err == nil || !strings.Contains(err.Error(), "unknown tool") {
			t.Errorf("expected unknown tool error for hidden policy, got: %v", err)
		}
	})
}
