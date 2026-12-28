package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/plugininventory"
)

type apiPluginFixture struct {
	runtimeDir   string
	bootDir      string
	candidateDir string
	resolver     plugininventory.Resolver
}

func newAPIPluginFixture(t *testing.T) *apiPluginFixture {
	t.Helper()
	root := t.TempDir()
	f := &apiPluginFixture{
		runtimeDir:   filepath.Join(root, "runtime"),
		bootDir:      filepath.Join(root, "boot"),
		candidateDir: filepath.Join(root, "candidates"),
	}
	for _, dir := range []string{f.runtimeDir, f.bootDir, f.candidateDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	verPath := filepath.Join(root, "unraid-version")
	if err := os.WriteFile(verPath, []byte("version=\"7.4.0\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.resolver = plugininventory.NewResolver()
	f.resolver.RuntimeDir = f.runtimeDir
	f.resolver.CandidateDir = f.candidateDir
	f.resolver.OSVersionPath = verPath
	return f
}

func (f *apiPluginFixture) addInstalled(t *testing.T, filename, name, version, pluginURL string) {
	t.Helper()
	manifest := filepath.Join(f.bootDir, filename)
	content := fmt.Sprintf(`<PLUGIN name=%q version=%q pluginURL=%q/>`, name, version, pluginURL)
	if err := os.WriteFile(manifest, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(f.runtimeDir, filename)
	_ = os.Remove(linkPath)
	if err := os.Symlink(manifest, linkPath); err != nil {
		t.Fatal(err)
	}
}

func (f *apiPluginFixture) addCandidate(t *testing.T, filename, version, minOS string) {
	t.Helper()
	content := fmt.Sprintf(`<PLUGIN version=%q min=%q/>`, version, minOS)
	if err := os.WriteFile(filepath.Join(f.candidateDir, filename), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func testPublicLookup(_ context.Context, _ string) ([]net.IP, error) {
	return []net.IP{net.ParseIP("93.184.216.34")}, nil
}

func newAPITestManifestDownloader(t *testing.T) controllers.PluginManifestDownloader {
	t.Helper()
	return func(_ context.Context, rawURL, filename string) (string, func(), error) {
		dir := t.TempDir()
		localPath := filepath.Join(dir, filename)
		name := strings.TrimSuffix(filename, filepath.Ext(filename))
		manifest := fmt.Sprintf(`<PLUGIN name=%q version="2026.01.01" pluginURL=%q/>`, name, rawURL)
		if err := os.WriteFile(localPath, []byte(manifest), 0o600); err != nil {
			return "", nil, err
		}
		return localPath, func() { _ = os.RemoveAll(dir) }, nil
	}
}

func waitRESTPluginOpDone(t *testing.T, server *Server, token, id string) dto.PluginOperation {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/plugins/operations/"+id, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		server.GetRouter().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /plugins/operations/%s = %d: %s", id, rec.Code, rec.Body)
		}
		var op dto.PluginOperation
		if err := json.Unmarshal(rec.Body.Bytes(), &op); err != nil {
			t.Fatalf("decode op: %v", err)
		}
		if op.Status != dto.PluginOperationStatusRunning {
			return op
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("operation %q did not complete in time", id)
	return dto.PluginOperation{}
}

func TestPluginInstallRESTRequiresVerifiedBearer(t *testing.T) {
	const installBody = `{"url":"https://example.com/sample.plg"}`
	for _, tc := range []struct {
		name      string
		apiToken  string
		presented string
		allowAnon bool
		readOnly  bool
		wantCode  int
		wantErr   string
		wantAuthH bool
	}{
		{
			name:     "no token and write lock enabled returns 403",
			wantCode: http.StatusForbidden,
		},
		{
			name:      "no token with ALLOW_UNAUTHENTICATED_WRITES still returns 401",
			presented: "forged",
			allowAnon: true,
			wantCode:  http.StatusUnauthorized,
			wantErr:   "credential_required",
			wantAuthH: true,
		},
		{
			name:      "configured token with wrong bearer returns 401",
			apiToken:  "real-secret-token",
			presented: "wrong-token",
			allowAnon: true,
			wantCode:  http.StatusUnauthorized,
			wantAuthH: true,
		},
		{
			name:      "read-only mode refuses install with 403",
			apiToken:  "real-secret-token",
			presented: "real-secret-token",
			readOnly:  true,
			wantCode:  http.StatusForbidden,
			wantErr:   "read_only",
		},
		{
			name:      "verified bearer accepted with 202",
			apiToken:  "real-secret-token",
			presented: "real-secret-token",
			wantCode:  http.StatusAccepted,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAPIPluginFixture(t)
			ctx := &domain.Context{
				Hub: domain.NewEventBus(16),
				Config: domain.Config{
					APIToken:                   tc.apiToken,
					AllowUnauthenticatedWrites: tc.allowAnon,
					ReadOnly:                   tc.readOnly,
					WebSocketDisabled:          true,
				},
			}
			server := NewServer(ctx)
			t.Cleanup(server.Stop)
			server.SetPluginLifecycleService(controllers.NewPluginLifecycleService(controllers.PluginLifecycleOptions{
				Resolver:         &f.resolver,
				Hub:              ctx.Hub,
				Slot:             make(chan struct{}, 1),
				LookupIP:         testPublicLookup,
				DownloadManifest: newAPITestManifestDownloader(t),
				Runner: func(_ context.Context, _ func(string, bool), _ string, _ ...string) error {
					return nil
				},
			}))

			req := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/install", strings.NewReader(installBody))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Verified-Credential", "true")
			if tc.presented != "" {
				req.Header.Set("Authorization", "Bearer "+tc.presented)
			}
			rec := httptest.NewRecorder()
			server.GetRouter().ServeHTTP(rec, req)

			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d (body=%s)", rec.Code, tc.wantCode, rec.Body)
			}
			if tc.wantAuthH && rec.Header().Get("WWW-Authenticate") == "" {
				t.Fatal("expected WWW-Authenticate header on 401 response")
			}
			if tc.wantErr != "" {
				var errResp dto.PluginOperationErrorResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil || errResp.Code != tc.wantErr {
					t.Fatalf("error response = %s, want code %q", rec.Body, tc.wantErr)
				}
			}
			if tc.wantCode == http.StatusAccepted {
				var accepted dto.PluginOperationAccepted
				if err := json.Unmarshal(rec.Body.Bytes(), &accepted); err != nil || accepted.OperationID == "" {
					t.Fatalf("unexpected 202 payload: %s", rec.Body)
				}
				wantLoc := "/api/v1/plugins/operations/" + accepted.OperationID
				if rec.Header().Get("Location") != wantLoc {
					t.Fatalf("Location = %q, want %q", rec.Header().Get("Location"), wantLoc)
				}
				if rec.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
				}
				done := waitRESTPluginOpDone(t, server, tc.apiToken, accepted.OperationID)
				if done.Status != dto.PluginOperationStatusSucceeded {
					t.Fatalf("op status = %q, want succeeded", done.Status)
				}
			}
		})
	}
}

func TestPluginInstallRESTValidationConflictsAndConcurrency(t *testing.T) {
	const bearer = "test-plugin-token"
	f := newAPIPluginFixture(t)
	f.addInstalled(t, "existing.plg", "existing", "2026.01.01", "https://example.com/existing.plg")

	started := make(chan struct{})
	release := make(chan struct{})
	ctx := &domain.Context{
		Hub: domain.NewEventBus(16),
		Config: domain.Config{
			APIToken:          bearer,
			WebSocketDisabled: true,
		},
	}
	server := NewServer(ctx)
	t.Cleanup(server.Stop)
	server.SetPluginLifecycleService(controllers.NewPluginLifecycleService(controllers.PluginLifecycleOptions{
		Resolver:         &f.resolver,
		Hub:              ctx.Hub,
		Slot:             make(chan struct{}, 1),
		DownloadManifest: newAPITestManifestDownloader(t),
		LookupIP: func(_ context.Context, host string) ([]net.IP, error) {
			if host == "rebind.example.com" {
				return []net.IP{net.ParseIP("127.0.0.1")}, nil
			}
			return []net.IP{net.ParseIP("93.184.216.34")}, nil
		},
		Runner: func(ctx context.Context, _ func(string, bool), _ string, args ...string) error {
			if len(args) >= 2 && strings.HasSuffix(args[1], "blocking.plg") {
				close(started)
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		},
	}))

	postInstall := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/install", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		server.GetRouter().ServeHTTP(rec, req)
		return rec
	}

	// Bad JSON and invalid/SSRF URLs -> 400.
	for _, bad := range []string{
		`{not-json`,
		`{"url":"http://example.com/foo.plg"}`,
		`{"url":"https://user:pass@example.com/foo.plg"}`, // pragma: allowlist secret
		`{"url":"https://127.0.0.1/foo.plg"}`,
		`{"url":"https://0.1.2.3/foo.plg"}`,
		`{"url":"https://169.254.169.254/foo.plg"}`,
		`{"url":"https://rebind.example.com/foo.plg"}`,
		`{"url":"https://example.com/../foo.plg"}`,
		`{"url":"https://example.com/foo.plg?x=/unraid-management-agent.plg"}`,
		`{"url":"https://example.com/foo.plg#/existing.plg"}`,
	} {
		if rec := postInstall(bad); rec.Code != http.StatusBadRequest {
			t.Fatalf("POST install(%s) = %d, want 400 (body=%s)", bad, rec.Code, rec.Body)
		}
	}

	// Protected plugin -> 409.
	if rec := postInstall(`{"url":"https://example.com/unraid-management-agent.plg","forced":true}`); rec.Code != http.StatusConflict {
		t.Fatalf("protected plugin install = %d, want 409 (body=%s)", rec.Code, rec.Body)
	}

	// Already installed without forced -> 409.
	if rec := postInstall(`{"url":"https://example.com/existing.plg"}`); rec.Code != http.StatusConflict {
		t.Fatalf("duplicate install = %d, want 409 (body=%s)", rec.Code, rec.Body)
	}

	// Already installed with forced:true -> 202.
	recForced := postInstall(`{"url":"https://example.com/existing.plg","forced":true}`)
	if recForced.Code != http.StatusAccepted {
		t.Fatalf("forced install = %d, want 202 (body=%s)", recForced.Code, recForced.Body)
	}
	var forcedResp dto.PluginOperationAccepted
	if err := json.Unmarshal(recForced.Body.Bytes(), &forcedResp); err != nil {
		t.Fatal(err)
	}
	waitRESTPluginOpDone(t, server, bearer, forcedResp.OperationID)

	// Start blocking install, then verify concurrent request gets 409 with active operation_id.
	recFirst := postInstall(`{"url":"https://example.com/blocking.plg"}`)
	if recFirst.Code != http.StatusAccepted {
		t.Fatalf("blocking install = %d, want 202", recFirst.Code)
	}
	var firstResp dto.PluginOperationAccepted
	if err := json.Unmarshal(recFirst.Body.Bytes(), &firstResp); err != nil {
		t.Fatal(err)
	}
	<-started

	recSecond := postInstall(`{"url":"https://example.com/another.plg"}`)
	if recSecond.Code != http.StatusConflict {
		t.Fatalf("concurrent install = %d, want 409 (body=%s)", recSecond.Code, recSecond.Body)
	}
	var conflict dto.PluginOperationErrorResponse
	if err := json.Unmarshal(recSecond.Body.Bytes(), &conflict); err != nil || conflict.OperationID != firstResp.OperationID {
		t.Fatalf("conflict payload = %s, want operation_id %q", recSecond.Body, firstResp.OperationID)
	}

	close(release)
	waitRESTPluginOpDone(t, server, bearer, firstResp.OperationID)
}

func TestPluginOperationsListGetAndCancelREST(t *testing.T) {
	const bearer = "ops-secret-token"
	f := newAPIPluginFixture(t)
	started := make(chan struct{})
	ctx := &domain.Context{
		Hub: domain.NewEventBus(16),
		Config: domain.Config{
			APIToken:          bearer,
			WebSocketDisabled: true,
		},
	}
	server := NewServer(ctx)
	t.Cleanup(server.Stop)
	server.SetPluginLifecycleService(controllers.NewPluginLifecycleService(controllers.PluginLifecycleOptions{
		Resolver:         &f.resolver,
		Hub:              ctx.Hub,
		Slot:             make(chan struct{}, 1),
		LookupIP:         testPublicLookup,
		DownloadManifest: newAPITestManifestDownloader(t),
		Runner: func(runCtx context.Context, onLine func(string, bool), _ string, _ ...string) error {
			onLine("starting install", false)
			close(started)
			<-runCtx.Done()
			return runCtx.Err()
		},
	}))

	// Cancel endpoint rejects unauthenticated caller even with ALLOW_UNAUTHENTICATED_WRITES=true.
	anonServer := NewServer(&domain.Context{
		Hub: domain.NewEventBus(4),
		Config: domain.Config{
			AllowUnauthenticatedWrites: true,
			WebSocketDisabled:          true,
		},
	})
	t.Cleanup(anonServer.Stop)
	reqAnonCancel := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/operations/plgop_missing/cancel", nil)
	recAnonCancel := httptest.NewRecorder()
	anonServer.GetRouter().ServeHTTP(recAnonCancel, reqAnonCancel)
	if recAnonCancel.Code != http.StatusUnauthorized || recAnonCancel.Header().Get("WWW-Authenticate") == "" {
		t.Fatalf("unauthenticated cancel = %d (WWW-Auth=%q), want 401 with WWW-Authenticate", recAnonCancel.Code, recAnonCancel.Header().Get("WWW-Authenticate"))
	}

	// Read-only mode allows GET /operations and GET /operations/{id} but blocks cancel.
	roServer := NewServer(&domain.Context{
		Hub: domain.NewEventBus(4),
		Config: domain.Config{
			APIToken:          bearer,
			ReadOnly:          true,
			WebSocketDisabled: true,
		},
	})
	t.Cleanup(roServer.Stop)
	reqROList := httptest.NewRequest(http.MethodGet, "/api/v1/plugins/operations", nil)
	reqROList.Header.Set("Authorization", "Bearer "+bearer)
	recROList := httptest.NewRecorder()
	roServer.GetRouter().ServeHTTP(recROList, reqROList)
	if recROList.Code != http.StatusOK {
		t.Fatalf("GET /plugins/operations in read-only = %d, want 200", recROList.Code)
	}
	reqROCancel := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/operations/plgop_missing/cancel", nil)
	reqROCancel.Header.Set("Authorization", "Bearer "+bearer)
	recROCancel := httptest.NewRecorder()
	roServer.GetRouter().ServeHTTP(recROCancel, reqROCancel)
	if recROCancel.Code != http.StatusForbidden {
		t.Fatalf("POST cancel in read-only = %d, want 403", recROCancel.Code)
	}

	// Unknown operation returns 404 on GET and cancel.
	req404 := httptest.NewRequest(http.MethodGet, "/api/v1/plugins/operations/plgop_does_not_exist", nil)
	req404.Header.Set("Authorization", "Bearer "+bearer)
	rec404 := httptest.NewRecorder()
	server.GetRouter().ServeHTTP(rec404, req404)
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("GET unknown op = %d, want 404", rec404.Code)
	}

	// Start operation, list it, cancel it, then verify second cancel returns 409.
	reqStart := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/install", strings.NewReader(`{"url":"https://example.com/cancelme.plg"}`))
	reqStart.Header.Set("Authorization", "Bearer "+bearer)
	recStart := httptest.NewRecorder()
	server.GetRouter().ServeHTTP(recStart, reqStart)
	if recStart.Code != http.StatusAccepted {
		t.Fatalf("start install = %d, want 202", recStart.Code)
	}
	var accepted dto.PluginOperationAccepted
	if err := json.Unmarshal(recStart.Body.Bytes(), &accepted); err != nil {
		t.Fatal(err)
	}
	<-started

	reqList := httptest.NewRequest(http.MethodGet, "/api/v1/plugins/operations", nil)
	reqList.Header.Set("Authorization", "Bearer "+bearer)
	recList := httptest.NewRecorder()
	server.GetRouter().ServeHTTP(recList, reqList)
	var list dto.PluginOperationList
	if err := json.Unmarshal(recList.Body.Bytes(), &list); err != nil || list.TotalCount != 1 || list.Operations[0].ID != accepted.OperationID {
		t.Fatalf("list ops = %s", recList.Body)
	}

	reqCancel := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/operations/"+accepted.OperationID+"/cancel", nil)
	reqCancel.Header.Set("Authorization", "Bearer "+bearer)
	recCancel := httptest.NewRecorder()
	server.GetRouter().ServeHTTP(recCancel, reqCancel)
	if recCancel.Code != http.StatusOK {
		t.Fatalf("cancel running op = %d, want 200 (body=%s)", recCancel.Code, recCancel.Body)
	}

	done := waitRESTPluginOpDone(t, server, bearer, accepted.OperationID)
	if done.Status != dto.PluginOperationStatusCancelled {
		t.Fatalf("cancelled op status = %q, want cancelled", done.Status)
	}

	// Cancelling already-finished op -> 409 Conflict.
	reqCancelAgain := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/operations/"+accepted.OperationID+"/cancel", nil)
	reqCancelAgain.Header.Set("Authorization", "Bearer "+bearer)
	recCancelAgain := httptest.NewRecorder()
	server.GetRouter().ServeHTTP(recCancelAgain, reqCancelAgain)
	if recCancelAgain.Code != http.StatusConflict {
		t.Fatalf("cancel completed op = %d, want 409", recCancelAgain.Code)
	}
}

func TestPluginLifecycleWebSocketBroadcastsAndCacheRefresh(t *testing.T) {
	const bearer = "ws-plugin-token"
	f := newAPIPluginFixture(t)
	ctx := &domain.Context{
		Hub: domain.NewEventBus(64),
		Config: domain.Config{
			APIToken: bearer,
		},
	}
	server := NewServer(ctx)
	server.SetPluginLifecycleService(controllers.NewPluginLifecycleService(controllers.PluginLifecycleOptions{
		Resolver:         &f.resolver,
		Hub:              ctx.Hub,
		Slot:             make(chan struct{}, 1),
		LookupIP:         testPublicLookup,
		DownloadManifest: newAPITestManifestDownloader(t),
		Runner: func(_ context.Context, onLine func(string, bool), _ string, _ ...string) error {
			onLine("downloading plugin archive", false)
			f.addInstalled(t, "streamed.plg", "streamed", "2026.01.01", "https://example.com/streamed.plg")
			f.addCandidate(t, "streamed.plg", "2026.02.01", "7.0.0")
			return nil
		},
	}))
	server.StartSubscriptions()
	<-server.Ready()
	t.Cleanup(server.Stop)

	ts := httptest.NewServer(server.GetRouter())
	t.Cleanup(ts.Close)

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/ws?topics=plugin_operation_update,plugin_updates_update"
	headers := http.Header{"Authorization": []string{"Bearer " + bearer}}
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, headers)
	if err != nil {
		t.Fatalf("WS dial failed: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	// Wait until the hub has registered the WebSocket client.
	deadline := time.Now().Add(2 * time.Second)
	for server.wsHub.ClientCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/api/v1/plugins/install", strings.NewReader(`{"url":"https://example.com/streamed.plg"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST install failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST install status = %d, want 202", resp.StatusCode)
	}
	var accepted dto.PluginOperationAccepted
	if err := json.NewDecoder(resp.Body).Decode(&accepted); err != nil {
		t.Fatal(err)
	}

	var sawOpProgress, sawOpSucceeded, sawUpdatesRefresh bool
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for !(sawOpProgress && sawOpSucceeded && sawUpdatesRefresh) {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("WS read failed (progress=%v succeeded=%v refresh=%v): %v", sawOpProgress, sawOpSucceeded, sawUpdatesRefresh, err)
		}
		var ev struct {
			Event string          `json:"event"`
			Data  json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatalf("decode WS envelope: %v", err)
		}
		switch ev.Event {
		case "plugin_operation_update":
			var op dto.PluginOperation
			if err := json.Unmarshal(ev.Data, &op); err != nil {
				t.Fatalf("decode op event: %v", err)
			}
			if op.ID != accepted.OperationID {
				continue
			}
			if op.Status == dto.PluginOperationStatusRunning && len(op.Output) > 0 {
				sawOpProgress = true
			}
			if op.Status == dto.PluginOperationStatusSucceeded {
				sawOpSucceeded = true
			}
		case "plugin_updates_update":
			var list dto.PluginList
			if err := json.Unmarshal(ev.Data, &list); err != nil {
				t.Fatalf("decode plugin_updates_update: %v", err)
			}
			if list.UpdatesAvailable == 1 && len(list.Plugins) == 1 && list.Plugins[0].Name == "streamed" {
				sawUpdatesRefresh = true
			}
		}
	}

	// Verify GET /api/v1/plugins/check-updates cache was refreshed too.
	checkReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/api/v1/plugins/check-updates", nil)
	if err != nil {
		t.Fatal(err)
	}
	checkReq.Header.Set("Authorization", "Bearer "+bearer)
	checkResp, err := http.DefaultClient.Do(checkReq)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = checkResp.Body.Close() }()
	var cached dto.PluginList
	if err := json.NewDecoder(checkResp.Body).Decode(&cached); err != nil {
		t.Fatal(err)
	}
	if cached.UpdatesAvailable != 1 || len(cached.Plugins) != 1 || cached.Plugins[0].Name != "streamed" {
		t.Fatalf("cached check-updates = %+v, want 1 update for streamed", cached)
	}
}
