package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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
)

func newMCPBatchUpdateDockerEngine(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var mu sync.Mutex
	pulled := map[string]bool{}
	var listCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(r.URL.Path, "/v1.56")
		switch {
		case path == "/_ping":
			w.Header().Set("API-Version", "1.56")
		case path == "/containers/json":
			listCalls.Add(1)
			_, _ = fmt.Fprint(w, `[]`)
		case path == "/containers/app1/json" || path == "/containers/aaaaaaaaaaaa0001/json":
			_, _ = fmt.Fprint(w, `{"Id":"aaaaaaaaaaaa0001","Name":"/app1","Image":"sha256:old1","Config":{"Image":"nginx:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`)
		case path == "/containers/currentapp/json" || path == "/containers/aaaaaaaaaaaa0002/json":
			_, _ = fmt.Fprint(w, `{"Id":"aaaaaaaaaaaa0002","Name":"/currentapp","Image":"sha256:same2","Config":{"Image":"redis:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`)
		case strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/json"):
			name := strings.TrimSuffix(strings.TrimPrefix(path, "/containers/"), "/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprintf(w, `{"message":"No such container: %s"}`, name)
		case path == "/images/sha256:old1/json":
			_, _ = fmt.Fprint(w, `{"Id":"sha256:old1"}`)
		case path == "/images/sha256:same2/json" || path == "/images/redis:latest/json":
			_, _ = fmt.Fprint(w, `{"Id":"sha256:same2"}`)
		case path == "/images/create":
			fromImage := r.URL.Query().Get("fromImage")
			mu.Lock()
			if strings.Contains(fromImage, "nginx") {
				pulled["nginx"] = true
			}
			mu.Unlock()
			_, _ = fmt.Fprintln(w, `{"status":"pulled"}`)
		case path == "/images/nginx:latest/json":
			mu.Lock()
			isPulled := pulled["nginx"]
			mu.Unlock()
			if isPulled {
				_, _ = fmt.Fprint(w, `{"Id":"sha256:new1"}`)
			} else {
				_, _ = fmt.Fprint(w, `{"Id":"sha256:old1"}`)
			}
		case strings.HasSuffix(path, "/rename") || strings.HasSuffix(path, "/update"):
			_, _ = fmt.Fprint(w, `{"Warnings":[]}`)
		case path == "/containers/create":
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"Id":"bbbbbbbbbbbb9999"}`)
		case r.Method == http.MethodDelete && strings.HasPrefix(path, "/containers/"):
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &listCalls
}

func setupMCPBatchUpdateEnv(t *testing.T, ctx *domain.Context) (*Server, *mcp.ClientSession, *atomic.Int32) {
	t.Helper()
	dockerSrv, listCalls := newMCPBatchUpdateDockerEngine(t)
	t.Setenv("DOCKER_HOST", dockerSrv.URL)

	if ctx.Hub == nil {
		ctx.Hub = domain.NewEventBus(16)
	}
	apiSrv := api.NewServer(ctx)
	t.Cleanup(apiSrv.Stop)

	server := NewServer(ctx, apiSrv)
	if err := server.Initialize(); err != nil {
		t.Fatalf("failed to initialize MCP server: %v", err)
	}
	cs, cleanup := connectClientToServer(t, server)
	t.Cleanup(cleanup)
	return server, cs, listCalls
}

func TestMCPUpdateContainers_ValidationConfirmAndExecution(t *testing.T) {
	_, cs, listCalls := setupMCPBatchUpdateEnv(t, &domain.Context{Version: "test"})

	// Empty list rejected
	_, text := callToolJSON(t, cs, "update_containers", map[string]any{
		"containers": []string{},
		"confirm":    true,
	})
	if !strings.Contains(text, "1 and 100") {
		t.Fatalf("expected empty list validation error, got: %q", text)
	}

	// >100 list rejected
	tooMany := make([]string, 101)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("app-%03d", i)
	}
	_, text = callToolJSON(t, cs, "update_containers", map[string]any{
		"containers": tooMany,
		"confirm":    true,
	})
	if !strings.Contains(text, "exceeds maximum of 100") {
		t.Fatalf("expected >100 validation error, got: %q", text)
	}

	// Invalid ref rejected
	_, text = callToolJSON(t, cs, "update_containers", map[string]any{
		"containers": []string{"app1", "../escape"},
		"confirm":    true,
	})
	if !strings.Contains(text, "invalid container reference") {
		t.Fatalf("expected invalid ref error, got: %q", text)
	}

	// Valid list without confirm=true rejected
	_, text = callToolJSON(t, cs, "update_containers", map[string]any{
		"containers": []string{"app1"},
		"confirm":    false,
	})
	if !strings.Contains(text, "confirm=true") {
		t.Fatalf("expected confirm gate message, got: %q", text)
	}

	// Confirmed selective update with dedup + continue-on-error
	_, text = callToolJSON(t, cs, "update_containers", map[string]any{
		"containers": []string{"app1", "missing", "app1", "currentapp"},
		"force":      false,
		"confirm":    true,
	})
	var res dto.ContainerBulkUpdateResult
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		t.Fatalf("failed to decode result JSON: %v (raw=%s)", err, text)
	}
	if res.Succeeded != 1 || res.Failed != 1 || res.Skipped != 1 {
		t.Fatalf("counts = (succeeded=%d, failed=%d, skipped=%d), want (1, 1, 1); results=%+v",
			res.Succeeded, res.Failed, res.Skipped, res.Results)
	}
	gotNames := []string{res.Results[0].ContainerName, res.Results[1].ContainerName, res.Results[2].ContainerName}
	if !slices.Equal(gotNames, []string{"app1", "missing", "currentapp"}) {
		t.Fatalf("result order = %v, want [app1 missing currentapp]", gotNames)
	}

	// Verify coalesced background Docker updates refresh was triggered once for the batch.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && listCalls.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if got := listCalls.Load(); got != 1 {
		t.Fatalf("background update refresh list calls = %d, want 1", got)
	}

	// Force=true recreates up-to-date container
	_, text = callToolJSON(t, cs, "update_containers", map[string]any{
		"containers": []string{"currentapp"},
		"force":      true,
		"confirm":    true,
	})
	var forceRes dto.ContainerBulkUpdateResult
	if err := json.Unmarshal([]byte(text), &forceRes); err != nil {
		t.Fatalf("failed to decode force result JSON: %v (raw=%s)", err, text)
	}
	if forceRes.Succeeded != 1 || forceRes.Skipped != 0 || len(forceRes.Results) != 1 || !forceRes.Results[0].Recreated {
		t.Fatalf("unexpected force result: %+v", forceRes)
	}
}

func TestMCPUpdateContainers_ReadOnlyWriteLockAndToolPolicy(t *testing.T) {
	t.Run("MCP read-only mode blocks update_containers even with confirm=true", func(t *testing.T) {
		_, cs, _ := setupMCPBatchUpdateEnv(t, &domain.Context{Version: "test", ReadOnly: true})
		_, text := callToolJSON(t, cs, "update_containers", map[string]any{
			"containers": []string{"currentapp"},
			"confirm":    true,
		})
		if !strings.Contains(text, "read-only mode") {
			t.Fatalf("expected read-only mode block, got: %q", text)
		}
	})

	t.Run("network write lock blocks update_containers even with confirm=true", func(t *testing.T) {
		server, cs, _ := setupMCPBatchUpdateEnv(t, &domain.Context{Version: "test"})
		server.SetNetworkWriteLock(true)
		_, text := callToolJSON(t, cs, "update_containers", map[string]any{
			"containers": []string{"currentapp"},
			"confirm":    true,
		})
		if !strings.Contains(text, "API_TOKEN") {
			t.Fatalf("expected network write lock message, got: %q", text)
		}
	})

	t.Run("ToolPolicyStore catalog metadata and policies", func(t *testing.T) {
		server, cs, _ := setupMCPBatchUpdateEnv(t, &domain.Context{Version: "test"})

		catalog := server.GetToolPolicyStore().GetCatalog(false)
		var found *dto.MCPToolCatalogItem
		for i := range catalog {
			if catalog[i].Name == "update_containers" {
				found = &catalog[i]
				break
			}
		}
		if found == nil {
			t.Fatal("update_containers missing from ToolPolicyStore catalog")
		}
		if found.Category != "docker" || found.ReadOnly || !found.Destructive {
			t.Fatalf("catalog item = %+v, want category=docker readOnly=false destructive=true", *found)
		}

		// read_only blocks execution
		server.GetToolPolicyStore().Replace(map[string]domain.ToolPolicyValue{
			"update_containers": domain.PolicyReadOnly,
		})
		_, text := callToolJSON(t, cs, "update_containers", map[string]any{
			"containers": []string{"currentapp"},
			"confirm":    true,
		})
		if !strings.Contains(text, "read-only") {
			t.Fatalf("expected per-tool read_only block, got: %q", text)
		}

		// ask blocks without confirm=true
		server.GetToolPolicyStore().Replace(map[string]domain.ToolPolicyValue{
			"update_containers": domain.PolicyAsk,
		})
		_, text = callToolJSON(t, cs, "update_containers", map[string]any{
			"containers": []string{"currentapp"},
		})
		if !strings.Contains(text, "Confirmation required") {
			t.Fatalf("expected ask confirmation gate, got: %q", text)
		}

		// allow bypasses confirm gate
		server.GetToolPolicyStore().Replace(map[string]domain.ToolPolicyValue{
			"update_containers": domain.PolicyAllow,
		})
		_, text = callToolJSON(t, cs, "update_containers", map[string]any{
			"containers": []string{"currentapp"},
		})
		var allowRes dto.ContainerBulkUpdateResult
		if err := json.Unmarshal([]byte(text), &allowRes); err != nil {
			t.Fatalf("expected JSON result under PolicyAllow, got %q (err=%v)", text, err)
		}
		if allowRes.Skipped != 1 {
			t.Fatalf("expected Skipped=1 under PolicyAllow, got %+v", allowRes)
		}

		// hidden hides tool from tools/list and blocks tools/call
		server.GetToolPolicyStore().Replace(map[string]domain.ToolPolicyValue{
			"update_containers": domain.PolicyHidden,
		})
		listRes, err := cs.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatalf("ListTools failed: %v", err)
		}
		for _, tool := range listRes.Tools {
			if tool.Name == "update_containers" {
				t.Fatal("update_containers should be omitted from tools/list when hidden")
			}
		}
		_, err = cs.CallTool(context.Background(), &mcp.CallToolParams{
			Name:      "update_containers",
			Arguments: map[string]any{"containers": []string{"currentapp"}, "confirm": true},
		})
		if err == nil || !strings.Contains(err.Error(), "unknown tool") {
			t.Fatalf("expected unknown tool error for hidden policy, got: %v", err)
		}
	})
}

func TestDocker7xParityMCPToolsRegistered(t *testing.T) {
	server, cs, _ := setupMCPBatchUpdateEnv(t, &domain.Context{Version: "test"})

	listRes, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	listed := make(map[string]*mcp.Tool, len(listRes.Tools))
	var readOnlyCount, destructiveCount, nonDestructiveWriteCount int
	for _, tool := range listRes.Tools {
		listed[tool.Name] = tool
		ro := tool.Annotations != nil && tool.Annotations.ReadOnlyHint
		dest := tool.Annotations != nil && tool.Annotations.DestructiveHint != nil && *tool.Annotations.DestructiveHint
		switch {
		case ro:
			readOnlyCount++
		case dest:
			destructiveCount++
		default:
			nonDestructiveWriteCount++
		}
	}
	t.Logf("MCP tools: total=%d readOnly=%d destructive=%d nonDestructiveWrite=%d",
		len(listRes.Tools), readOnlyCount, destructiveCount, nonDestructiveWriteCount)

	catalog := server.GetToolPolicyStore().GetCatalog(false)
	byName := make(map[string]dto.MCPToolCatalogItem, len(catalog))
	for _, item := range catalog {
		byName[item.Name] = item
	}

	for _, want := range []struct {
		name        string
		readOnly    bool
		destructive bool
	}{
		{"set_container_autostart", false, false},
		{"set_docker_autostart_order", false, true},
		{"update_containers", false, true},
		{"get_container_size", true, false},
	} {
		tool, ok := listed[want.name]
		if !ok {
			t.Errorf("expected tool %q to be listed", want.name)
			continue
		}
		gotRO := tool.Annotations != nil && tool.Annotations.ReadOnlyHint
		gotDest := tool.Annotations != nil && tool.Annotations.DestructiveHint != nil && *tool.Annotations.DestructiveHint
		if gotRO != want.readOnly || gotDest != want.destructive {
			t.Errorf("tool %q annotations readOnly=%v destructive=%v, want readOnly=%v destructive=%v",
				want.name, gotRO, gotDest, want.readOnly, want.destructive)
		}
		item, ok := byName[want.name]
		if !ok {
			t.Errorf("expected tool %q in ToolPolicyStore catalog", want.name)
			continue
		}
		if item.Category != "docker" || item.ReadOnly != want.readOnly || item.Destructive != want.destructive {
			t.Errorf("catalog %q = %+v, want category=docker readOnly=%v destructive=%v",
				want.name, item, want.readOnly, want.destructive)
		}
	}
}

func TestMCPUpdateContainers_CanceledAfterPartialWorkTriggersRefresh(t *testing.T) {
	callCtx, cancelCall := context.WithCancel(context.Background())
	defer cancelCall()

	var listCalls atomic.Int32
	dockerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(r.URL.Path, "/v1.56")
		switch {
		case path == "/_ping":
			w.Header().Set("API-Version", "1.56")
		case path == "/containers/json":
			listCalls.Add(1)
			_, _ = fmt.Fprint(w, `[]`)
		case path == "/containers/app1/json":
			_, _ = fmt.Fprint(w, `{"Id":"aaaaaaaaaaaa0001","Name":"/app1","Image":"sha256:same","Config":{"Image":"redis:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`)
		case path == "/containers/app2/json":
			// Cancel context once container 1 has updated and container 2 begins.
			cancelCall()
			<-r.Context().Done()
		case path == "/images/sha256:same/json" || path == "/images/redis:latest/json":
			_, _ = fmt.Fprint(w, `{"Id":"sha256:same"}`)
		case path == "/images/create":
			_, _ = fmt.Fprintln(w, `{"status":"pulled"}`)
		case strings.HasSuffix(path, "/rename") || strings.HasSuffix(path, "/update"):
			_, _ = fmt.Fprint(w, `{"Warnings":[]}`)
		case path == "/containers/create":
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"Id":"bbbbbbbbbbbb9999"}`)
		case r.Method == http.MethodDelete && strings.HasPrefix(path, "/containers/"):
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(dockerSrv.Close)
	t.Setenv("DOCKER_HOST", dockerSrv.URL)

	ctx := &domain.Context{Version: "test", Hub: domain.NewEventBus(16)}
	apiSrv := api.NewServer(ctx)
	t.Cleanup(apiSrv.Stop)

	server := NewServer(ctx, apiSrv)
	if err := server.Initialize(); err != nil {
		t.Fatalf("failed to initialize MCP server: %v", err)
	}
	cs, cleanup := connectClientToServer(t, server)
	t.Cleanup(cleanup)

	// Invoke update_containers with a context canceled during container 2.
	_, _ = cs.CallTool(callCtx, &mcp.CallToolParams{
		Name: "update_containers",
		Arguments: map[string]any{
			"containers": []string{"app1", "app2"},
			"force":      true,
			"confirm":    true,
		},
	})

	// Even though the call was canceled mid-batch after app1 succeeded,
	// the coalesced background Docker updates refresh must still trigger.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && listCalls.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if got := listCalls.Load(); got != 1 {
		t.Fatalf("background update refresh list calls after partial cancel = %d, want 1", got)
	}
}

func TestMCPContainerUpdates_ClearHTTPWriteDeadline(t *testing.T) {
	server, _, _ := setupMCPBatchUpdateEnv(t, &domain.Context{Version: "test"})

	tests := []struct {
		name      string
		tool      string
		args      map[string]any
		wantClear bool
	}{
		{"batch update", "update_containers", map[string]any{"containers": []string{"currentapp"}, "confirm": true}, true},
		{"batch update without confirm", "update_containers", map[string]any{"containers": []string{"currentapp"}}, false},
		{"batch update with invalid ref", "update_containers", map[string]any{"containers": []string{"../escape"}, "confirm": true}, false},
		{"update all", "update_all_containers", map[string]any{"confirm": true}, true},
		{"update all without confirm", "update_all_containers", map[string]any{"confirm": false}, false},
		{"single update", "update_container", map[string]any{"container_id": "currentapp", "confirm": true}, true},
		{"single update dry run", "update_container", map[string]any{"container_id": "currentapp", "dry_run": true}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0", "id": 1, "method": "tools/call",
				"params": map[string]any{"name": tt.tool, "arguments": tt.args},
			})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/mcp-stateless", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			rec := &mcpDeadlineTrackingRecorder{ResponseRecorder: httptest.NewRecorder()}
			server.GetStatelessHTTPHandler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
			}

			deadlines := rec.snapshotDeadlines()
			if len(deadlines) == 0 || deadlines[0].IsZero() {
				t.Fatalf("deadlines = %v, want a bounded POST deadline first", deadlines)
			}
			if cleared := deadlines[len(deadlines)-1].IsZero(); cleared != tt.wantClear {
				t.Errorf("deadline cleared = %v, want %v (body=%s)", cleared, tt.wantClear, rec.Body.String())
			}
		})
	}
}
