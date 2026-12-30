package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

func (f *apiPluginFixture) addInvalidMarker(t *testing.T, targetFilename, version, summary string) {
	t.Helper()
	content := `{"version":"` + version + `","summary":"` + summary + `"}`
	if err := os.WriteFile(filepath.Join(f.candidateDir, targetFilename+".invalid"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPluginUpdateAndRemoveRESTRequireVerifiedBearer(t *testing.T) {
	endpoints := []struct {
		name       string
		method     string
		path       string
		body       string
		wantAction string
		wantArgs   []string
	}{
		{
			name:       "POST update",
			method:     http.MethodPost,
			path:       "/api/v1/plugins/sample/update",
			wantAction: dto.PluginOperationActionUpdate,
			wantArgs:   []string{"update", "sample.plg"},
		},
		{
			name:       "DELETE remove",
			method:     http.MethodDelete,
			path:       "/api/v1/plugins/sample",
			wantAction: dto.PluginOperationActionRemove,
			wantArgs:   []string{"remove", "sample.plg"},
		},
	}

	for _, ep := range endpoints {
		t.Run(ep.name, func(t *testing.T) {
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
					name:      "read-only mode refuses mutation with 403",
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
					f.addInstalled(t, "sample.plg", "sample", "2026.01.01", "https://example.com/sample.plg")
					f.addCandidate(t, "sample.plg", "2026.02.01", "7.0.0")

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

					var capturedArgs []string
					server.SetPluginLifecycleService(controllers.NewPluginLifecycleService(controllers.PluginLifecycleOptions{
						Resolver: &f.resolver,
						Hub:      ctx.Hub,
						Slot:     make(chan struct{}, 1),
						Runner: func(_ context.Context, _ func(string, bool), _ string, args ...string) error {
							capturedArgs = append([]string(nil), args...)
							return nil
						},
					}))

					var bodyReader *strings.Reader
					if ep.body != "" {
						bodyReader = strings.NewReader(ep.body)
					} else {
						bodyReader = strings.NewReader("")
					}
					req := httptest.NewRequest(ep.method, ep.path, bodyReader)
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
						if accepted.Operation.Action != ep.wantAction {
							t.Fatalf("action = %q, want %q", accepted.Operation.Action, ep.wantAction)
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
						if !slices.Equal(capturedArgs, ep.wantArgs) {
							t.Fatalf("runner args = %v, want %v", capturedArgs, ep.wantArgs)
						}
					}
				})
			}
		})
	}
}

func TestPluginUpdateAndRemoveRESTValidationProtectedForceAndConcurrency(t *testing.T) {
	const bearer = "single-lifecycle-token"
	f := newAPIPluginFixture(t)
	f.addInstalled(t, "my-plugin.plg", "My Plugin", "2026.01.01", "https://example.com/my-plugin.plg")
	f.addCandidate(t, "my-plugin.plg", "2026.02.01", "7.0.0")

	f.addInstalled(t, "incompat.plg", "incompat", "2026.01.01", "https://example.com/incompat.plg")
	f.addCandidate(t, "incompat.plg", "2026.02.01", "8.0.0")

	f.addInstalled(t, "bad-hash.plg", "bad-hash", "2026.01.01", "https://example.com/bad-hash.plg")
	f.addCandidate(t, "bad-hash.plg", "2026.02.01", "7.0.0")
	f.addInvalidMarker(t, "bad-hash.plg", "2026.02.01", "sha256 mismatch")

	f.addInstalled(t, "blocking.plg", "blocking", "2026.01.01", "https://example.com/blocking.plg")
	f.addCandidate(t, "blocking.plg", "2026.02.01", "7.0.0")

	started := make(chan struct{})
	release := make(chan struct{})
	var lastArgs []string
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
		Resolver: &f.resolver,
		Hub:      ctx.Hub,
		Slot:     make(chan struct{}, 1),
		LookupIP: testPublicLookup,
		Runner: func(runCtx context.Context, _ func(string, bool), _ string, args ...string) error {
			lastArgs = append([]string(nil), args...)
			if len(args) >= 2 && args[1] == "blocking.plg" {
				close(started)
				select {
				case <-release:
					return nil
				case <-runCtx.Done():
					return runCtx.Err()
				}
			}
			return nil
		},
	}))

	doReq := func(method, targetPath, body string) *httptest.ResponseRecorder {
		var req *http.Request
		if body == "" {
			req = httptest.NewRequest(method, targetPath, nil)
		} else {
			req = httptest.NewRequest(method, targetPath, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		server.GetRouter().ServeHTTP(rec, req)
		return rec
	}

	// Malformed JSON, unknown fields, and trailing JSON on POST update -> 400.
	for _, badBody := range []string{`{malformed`, `{"forced":true}`, `{"force":"yes"}`, `{"force":true}{"extra":1}`} {
		rec := doReq(http.MethodPost, "/api/v1/plugins/my-plugin/update", badBody)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("POST update with body %s = %d, want 400 (body=%s)", badBody, rec.Code, rec.Body)
		}
	}

	// Path traversal / invalid plugin target names -> 400 on both update and remove.
	for _, badName := range []string{"bad..name", "..foo", "..%5cetc", "-flag", ".hidden", "foo$bar", "bad;cmd"} {
		for _, tc := range []struct {
			method string
			path   string
		}{
			{http.MethodPost, "/api/v1/plugins/" + badName + "/update"},
			{http.MethodDelete, "/api/v1/plugins/" + badName},
		} {
			rec := doReq(tc.method, tc.path, "")
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s %s = %d, want 400 (body=%s)", tc.method, tc.path, rec.Code, rec.Body)
			}
			var errResp dto.PluginOperationErrorResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil || errResp.Code != "invalid_plugin_name" {
				t.Fatalf("%s %s body = %s, want code invalid_plugin_name", tc.method, tc.path, rec.Body)
			}
		}
	}

	// Encoded slash traversal is rejected by router path cleaning and never reaches execution.
	if rec := doReq(http.MethodPost, "/api/v1/plugins/..%2fetc/update", ""); rec.Code == http.StatusAccepted || rec.Code == http.StatusOK {
		t.Fatalf("encoded slash traversal should never succeed, got %d", rec.Code)
	}

	// Protected plugins -> 409 Conflict with Plugin Manager guidance on both update and remove.
	for _, protected := range []string{
		"unraid-management-agent",
		"unraid-management-agent.plg",
		"UNRAID-MANAGEMENT-AGENT",
		"unRAIDServer",
		"unRAIDServer-",
		"dynamix",
		"dynamix.plg",
	} {
		for _, tc := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodPost, "/api/v1/plugins/" + protected + "/update", `{"force":true}`},
			{http.MethodDelete, "/api/v1/plugins/" + protected, ""},
		} {
			rec := doReq(tc.method, tc.path, tc.body)
			if rec.Code != http.StatusConflict {
				t.Fatalf("%s %s = %d, want 409 (body=%s)", tc.method, tc.path, rec.Code, rec.Body)
			}
			var errResp dto.PluginOperationErrorResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil || errResp.Code != "protected_plugin" {
				t.Fatalf("%s %s body = %s, want code protected_plugin", tc.method, tc.path, rec.Body)
			}
			if !strings.Contains(errResp.Message, "Plugin Manager") {
				t.Fatalf("expected Plugin Manager guidance in message, got %q", errResp.Message)
			}
		}
	}

	// Unknown / uninstalled plugin -> 404 Not Found.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/plugins/nonexistent/update"},
		{http.MethodDelete, "/api/v1/plugins/nonexistent"},
	} {
		rec := doReq(tc.method, tc.path, "")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s %s = %d, want 404 (body=%s)", tc.method, tc.path, rec.Code, rec.Body)
		}
		var errResp dto.PluginOperationErrorResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil || errResp.Code != "plugin_not_found" {
			t.Fatalf("%s %s body = %s, want code plugin_not_found", tc.method, tc.path, rec.Body)
		}
	}

	// update_incompatible -> always 409; validation_failed -> 409 unless {"force": true}.
	for _, blocked := range []string{"incompat", "bad-hash"} {
		recDefault := doReq(http.MethodPost, "/api/v1/plugins/"+blocked+"/update", "")
		if recDefault.Code != http.StatusConflict {
			t.Fatalf("POST update %s (empty body) = %d, want 409", blocked, recDefault.Code)
		}
		var errResp dto.PluginOperationErrorResponse
		if err := json.Unmarshal(recDefault.Body.Bytes(), &errResp); err != nil || errResp.Code != "plugin_update_blocked" {
			t.Fatalf("POST update %s body = %s, want code plugin_update_blocked", blocked, recDefault.Body)
		}

		recFalse := doReq(http.MethodPost, "/api/v1/plugins/"+blocked+"/update", `{"force":false}`)
		if recFalse.Code != http.StatusConflict {
			t.Fatalf("POST update %s (force=false) = %d, want 409", blocked, recFalse.Code)
		}

		recForce := doReq(http.MethodPost, "/api/v1/plugins/"+blocked+"/update", `{"force":true}`)
		if blocked == "incompat" {
			if err := json.Unmarshal(recForce.Body.Bytes(), &errResp); err != nil || recForce.Code != http.StatusConflict || errResp.Code != "plugin_update_blocked" {
				t.Fatalf("POST update incompat (force=true) = %d %s, want 409 plugin_update_blocked", recForce.Code, recForce.Body)
			}
			continue
		}
		if recForce.Code != http.StatusAccepted {
			t.Fatalf("POST update %s (force=true) = %d, want 202 (body=%s)", blocked, recForce.Code, recForce.Body)
		}
		var accepted dto.PluginOperationAccepted
		if err := json.Unmarshal(recForce.Body.Bytes(), &accepted); err != nil {
			t.Fatal(err)
		}
		waitRESTPluginOpDone(t, server, bearer, accepted.OperationID)
		if !slices.Equal(lastArgs, []string{"update", blocked + ".plg"}) {
			t.Fatalf("runner args = %v, want [update %s.plg]", lastArgs, blocked)
		}
	}

	// Manifest name with spaces resolves to validated .plg symlink filename.
	recByName := doReq(http.MethodPost, "/api/v1/plugins/"+url.PathEscape("My Plugin")+"/update", `{}`)
	if recByName.Code != http.StatusAccepted {
		t.Fatalf("POST update by manifest name = %d, want 202 (body=%s)", recByName.Code, recByName.Body)
	}
	var byNameResp dto.PluginOperationAccepted
	if err := json.Unmarshal(recByName.Body.Bytes(), &byNameResp); err != nil {
		t.Fatal(err)
	}
	waitRESTPluginOpDone(t, server, bearer, byNameResp.OperationID)
	if !slices.Equal(lastArgs, []string{"update", "my-plugin.plg"}) {
		t.Fatalf("manifest name update invoked %v, want [update my-plugin.plg]", lastArgs)
	}

	// Static routes still route cleanly and are not shadowed by /plugins/{name}.
	recOps := doReq(http.MethodGet, "/api/v1/plugins/operations", "")
	if recOps.Code != http.StatusOK {
		t.Fatalf("GET /plugins/operations = %d, want 200", recOps.Code)
	}

	// Concurrent mutation rejected with 409 + active operation_id.
	recFirst := doReq(http.MethodDelete, "/api/v1/plugins/blocking", "")
	if recFirst.Code != http.StatusAccepted {
		t.Fatalf("blocking remove = %d, want 202", recFirst.Code)
	}
	var firstResp dto.PluginOperationAccepted
	if err := json.Unmarshal(recFirst.Body.Bytes(), &firstResp); err != nil {
		t.Fatal(err)
	}
	<-started

	recConcurrent := doReq(http.MethodDelete, "/api/v1/plugins/my-plugin", "")
	if recConcurrent.Code != http.StatusConflict {
		t.Fatalf("concurrent DELETE = %d, want 409 (body=%s)", recConcurrent.Code, recConcurrent.Body)
	}
	var conflict dto.PluginOperationErrorResponse
	if err := json.Unmarshal(recConcurrent.Body.Bytes(), &conflict); err != nil ||
		conflict.Code != "operation_in_progress" ||
		conflict.OperationID != firstResp.OperationID {
		t.Fatalf("conflict body = %s, want code=operation_in_progress operation_id=%q", recConcurrent.Body, firstResp.OperationID)
	}

	// A running remove cannot be cancelled.
	recCancel := doReq(http.MethodPost, "/api/v1/plugins/operations/"+firstResp.OperationID+"/cancel", "")
	if err := json.Unmarshal(recCancel.Body.Bytes(), &conflict); err != nil || recCancel.Code != http.StatusConflict || conflict.Code != "operation_not_cancellable" {
		t.Fatalf("cancel running remove = %d %s, want 409 operation_not_cancellable", recCancel.Code, recCancel.Body)
	}

	close(release)
	if done := waitRESTPluginOpDone(t, server, bearer, firstResp.OperationID); done.Status != dto.PluginOperationStatusSucceeded {
		t.Fatalf("remove status = %q, want succeeded", done.Status)
	}
}

func TestPluginUpdateAndRemoveWebSocketBroadcastsAndCacheRefresh(t *testing.T) {
	const bearer = "ws-single-token"
	f := newAPIPluginFixture(t)
	f.addInstalled(t, "alpha.plg", "alpha", "2026.01.01", "https://example.com/alpha.plg")
	f.addCandidate(t, "alpha.plg", "2026.02.01", "7.0.0")
	f.addInstalled(t, "beta.plg", "beta", "2026.01.01", "https://example.com/beta.plg")
	f.addCandidate(t, "beta.plg", "2026.02.01", "7.0.0")

	ctx := &domain.Context{
		Hub: domain.NewEventBus(64),
		Config: domain.Config{
			APIToken: bearer,
		},
	}
	server := NewServer(ctx)
	server.SetPluginLifecycleService(controllers.NewPluginLifecycleService(controllers.PluginLifecycleOptions{
		Resolver: &f.resolver,
		Hub:      ctx.Hub,
		Slot:     make(chan struct{}, 1),
		Runner: func(_ context.Context, onLine func(string, bool), _ string, args ...string) error {
			if len(args) == 2 && args[0] == "update" && args[1] == "alpha.plg" {
				onLine("upgrading alpha.plg", false)
				f.addInstalled(t, "alpha.plg", "alpha", "2026.02.01", "https://example.com/alpha.plg")
			}
			if len(args) == 2 && args[0] == "remove" && args[1] == "beta.plg" {
				onLine("removing beta.plg", false)
				_ = os.Remove(filepath.Join(f.runtimeDir, "beta.plg"))
			}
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

	deadline := time.Now().Add(2 * time.Second)
	for server.wsHub.ClientCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	awaitStep := func(method, endpoint string, wantRemainingUpdates int) {
		req, err := http.NewRequestWithContext(t.Context(), method, ts.URL+endpoint, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v", method, endpoint, err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("%s %s status = %d, want 202", method, endpoint, resp.StatusCode)
		}
		var accepted dto.PluginOperationAccepted
		if err := json.NewDecoder(resp.Body).Decode(&accepted); err != nil {
			t.Fatal(err)
		}

		var sawProgress, sawSucceeded, sawRefresh bool
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		for !(sawProgress && sawSucceeded && sawRefresh) {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				t.Fatalf("WS read failed (%s %s: progress=%v succeeded=%v refresh=%v): %v", method, endpoint, sawProgress, sawSucceeded, sawRefresh, err)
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
					sawProgress = true
				}
				if op.Status == dto.PluginOperationStatusSucceeded {
					sawSucceeded = true
				}
			case "plugin_updates_update":
				var list dto.PluginList
				if err := json.Unmarshal(ev.Data, &list); err != nil {
					t.Fatalf("decode updates event: %v", err)
				}
				if list.UpdatesAvailable == wantRemainingUpdates {
					sawRefresh = true
				}
			}
		}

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
		if cached.UpdatesAvailable != wantRemainingUpdates {
			t.Fatalf("cached check-updates = %d, want %d", cached.UpdatesAvailable, wantRemainingUpdates)
		}
	}

	// Updating alpha leaves only beta with an update (1 remaining).
	awaitStep(http.MethodPost, "/api/v1/plugins/alpha/update", 1)
	// Removing beta leaves 0 pending updates.
	awaitStep(http.MethodDelete, "/api/v1/plugins/beta", 0)
}
