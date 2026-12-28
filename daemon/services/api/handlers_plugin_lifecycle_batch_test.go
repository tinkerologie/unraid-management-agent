package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

func TestPluginUpdateAllRESTAuthReadOnlyAndZeroEligible(t *testing.T) {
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
			name:      "read-only mode refuses update-all with 403",
			apiToken:  "real-secret-token",
			presented: "real-secret-token",
			readOnly:  true,
			wantCode:  http.StatusForbidden,
			wantErr:   "read_only",
		},
		{
			name:      "verified bearer with zero eligible returns 200 OK summary",
			apiToken:  "real-secret-token",
			presented: "real-secret-token",
			wantCode:  http.StatusOK,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAPIPluginFixture(t)
			// Only protected/incompatible/validation-failed/up-to-date plugins -> zero eligible.
			f.addInstalled(t, "current.plg", "current", "2026.02.01", "https://example.com/current.plg")
			f.addCandidate(t, "current.plg", "2026.02.01", "7.0.0")
			f.addInstalled(t, "unraid-management-agent.plg", "unraid-management-agent", "2026.01.01", "https://example.com/unraid-management-agent.plg")
			f.addCandidate(t, "unraid-management-agent.plg", "2026.02.01", "7.0.0")
			f.addInstalled(t, "incompat.plg", "incompat", "2026.01.01", "https://example.com/incompat.plg")
			f.addCandidate(t, "incompat.plg", "2026.03.01", "8.5.0")
			f.addInstalled(t, "invalid.plg", "invalid", "2026.01.01", "https://example.com/invalid.plg")
			f.addInvalidMarker(t, "invalid.plg", "2026.03.01", "bad sha256")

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
				Resolver: &f.resolver,
				Hub:      ctx.Hub,
				Slot:     make(chan struct{}, 1),
				Runner: func(_ context.Context, _ func(string, bool), _ string, _ ...string) error {
					t.Error("runner must not be called when zero plugins are eligible")
					return nil
				},
			}))

			req := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/update-all", nil)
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
			if tc.wantCode == http.StatusOK {
				if rec.Header().Get("Cache-Control") != "no-store" {
					t.Fatalf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
				}
				if rec.Header().Get("Location") != "" {
					t.Fatalf("unexpected Location header %q on 200 no-op response", rec.Header().Get("Location"))
				}
				var resp dto.PluginUpdateAllResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
					t.Fatalf("decode 200 summary: %v", err)
				}
				if !resp.Success || resp.Updated != 0 || resp.Skipped != 3 || len(resp.Results) != 3 {
					t.Fatalf("unexpected summary: %+v", resp)
				}
				if ops := server.PluginLifecycle().ListOperations(); ops.TotalCount != 0 {
					t.Fatalf("expected 0 background operations created, got %d", ops.TotalCount)
				}
			}
		})
	}
}

func TestPluginUpdateAllRESTEmptyInventoryReturnsEmptyArray(t *testing.T) {
	const bearer = "empty-inventory-token"
	f := newAPIPluginFixture(t)
	ctx := &domain.Context{
		Hub: domain.NewEventBus(8),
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
	}))

	req := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/update-all", nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	rec := httptest.NewRecorder()
	server.GetRouter().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `"results":[]`) {
		t.Fatalf("expected non-null empty results JSON array, got: %s", rec.Body)
	}
}

func TestPluginUpdateAllRESTWebSocketPartialFailureAndConcurrency(t *testing.T) {
	const bearer = "ws-batch-token"
	f := newAPIPluginFixture(t)
	// Sorted order: a-ok, b-fail, c-ok + protected unraid-management-agent.
	f.addInstalled(t, "a-ok.plg", "a-ok", "2026.01.01", "https://example.com/a-ok.plg")
	f.addCandidate(t, "a-ok.plg", "2026.02.01", "7.0.0")
	f.addInstalled(t, "b-fail.plg", "b-fail", "2026.01.01", "https://example.com/b-fail.plg")
	f.addCandidate(t, "b-fail.plg", "2026.02.01", "7.0.0")
	f.addInstalled(t, "c-ok.plg", "c-ok", "2026.01.01", "https://example.com/c-ok.plg")
	f.addCandidate(t, "c-ok.plg", "2026.02.01", "7.0.0")
	f.addInstalled(t, "unraid-management-agent.plg", "unraid-management-agent", "2026.01.01", "https://example.com/unraid-management-agent.plg")
	f.addCandidate(t, "unraid-management-agent.plg", "2026.02.01", "7.0.0")

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})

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
		Runner: func(runCtx context.Context, onLine func(string, bool), _ string, args ...string) error {
			onLine("updating "+args[1], false)
			switch args[1] {
			case "a-ok.plg":
				close(firstStarted)
				select {
				case <-releaseFirst:
				case <-runCtx.Done():
					return runCtx.Err()
				}
				f.addInstalled(t, "a-ok.plg", "a-ok", "2026.02.01", "https://example.com/a-ok.plg")
				return nil
			case "b-fail.plg":
				return errors.New("exit status 1: download failed")
			case "c-ok.plg":
				f.addInstalled(t, "c-ok.plg", "c-ok", "2026.02.01", "https://example.com/c-ok.plg")
				return nil
			default:
				return nil
			}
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

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/api/v1/plugins/update-all", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST update-all failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST update-all = %d, want 202", resp.StatusCode)
	}
	var accepted dto.PluginOperationAccepted
	if err := json.NewDecoder(resp.Body).Decode(&accepted); err != nil {
		t.Fatal(err)
	}
	wantLoc := "/api/v1/plugins/operations/" + accepted.OperationID
	if resp.Header.Get("Location") != wantLoc {
		t.Fatalf("Location = %q, want %q", resp.Header.Get("Location"), wantLoc)
	}

	<-firstStarted

	// Concurrent update-all must return 409 with active operation_id.
	req2, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/api/v1/plugins/update-all", nil)
	if err != nil {
		t.Fatal(err)
	}
	req2.Header.Set("Authorization", "Bearer "+bearer)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp2.Body.Close() }()
	if resp2.StatusCode != http.StatusConflict {
		t.Fatalf("concurrent update-all = %d, want 409", resp2.StatusCode)
	}
	var conflict dto.PluginOperationErrorResponse
	if err := json.NewDecoder(resp2.Body).Decode(&conflict); err != nil || conflict.OperationID != accepted.OperationID {
		t.Fatalf("conflict = %+v, want operation_id %q", conflict, accepted.OperationID)
	}

	close(releaseFirst)

	var sawProgress, sawTerminalFailed, sawUpdatesRefresh bool
	var terminalOp dto.PluginOperation
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for !(sawProgress && sawTerminalFailed && sawUpdatesRefresh) {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("WS read failed (progress=%v failed=%v refresh=%v): %v", sawProgress, sawTerminalFailed, sawUpdatesRefresh, err)
		}
		var ev struct {
			Event string          `json:"event"`
			Data  json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatal(err)
		}
		switch ev.Event {
		case "plugin_operation_update":
			var op dto.PluginOperation
			if err := json.Unmarshal(ev.Data, &op); err != nil {
				t.Fatal(err)
			}
			if op.ID != accepted.OperationID {
				continue
			}
			if op.Status == dto.PluginOperationStatusRunning && len(op.Results) >= 2 {
				sawProgress = true
			}
			if op.Status == dto.PluginOperationStatusFailed {
				sawTerminalFailed = true
				terminalOp = op
			}
		case "plugin_updates_update":
			var list dto.PluginList
			if err := json.Unmarshal(ev.Data, &list); err != nil {
				t.Fatal(err)
			}
			// b-fail and unraid-management-agent still have updates available; a-ok & c-ok are updated.
			if list.UpdatesAvailable == 2 {
				sawUpdatesRefresh = true
			}
		}
	}

	if len(terminalOp.Results) != 4 {
		t.Fatalf("terminal results len = %d, want 4 (%+v)", len(terminalOp.Results), terminalOp.Results)
	}
	byName := make(map[string]dto.PluginOperationItem, 4)
	for _, r := range terminalOp.Results {
		byName[r.Name] = r
	}
	if byName["a-ok"].Status != dto.PluginBatchItemStatusSucceeded ||
		byName["b-fail"].Status != dto.PluginBatchItemStatusFailed ||
		byName["c-ok"].Status != dto.PluginBatchItemStatusSucceeded ||
		byName["unraid-management-agent"].Status != dto.PluginBatchItemStatusSkipped {
		t.Fatalf("unexpected batch item statuses: %+v", byName)
	}
}

func TestPluginUpdateAllRESTCancelMidBatch(t *testing.T) {
	const bearer = "cancel-batch-token"
	f := newAPIPluginFixture(t)
	f.addInstalled(t, "p1.plg", "p1", "2026.01.01", "https://example.com/p1.plg")
	f.addCandidate(t, "p1.plg", "2026.02.01", "7.0.0")
	f.addInstalled(t, "p2.plg", "p2", "2026.01.01", "https://example.com/p2.plg")
	f.addCandidate(t, "p2.plg", "2026.02.01", "7.0.0")
	f.addInstalled(t, "p3.plg", "p3", "2026.01.01", "https://example.com/p3.plg")
	f.addCandidate(t, "p3.plg", "2026.02.01", "7.0.0")

	p2Started := make(chan struct{})
	var mu sync.Mutex
	var invoked []string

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
		Runner: func(runCtx context.Context, _ func(string, bool), _ string, args ...string) error {
			mu.Lock()
			invoked = append(invoked, args[1])
			mu.Unlock()
			if args[1] == "p2.plg" {
				close(p2Started)
				<-runCtx.Done()
				return runCtx.Err()
			}
			return nil
		},
	}))

	req := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/update-all", nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	rec := httptest.NewRecorder()
	server.GetRouter().ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST update-all = %d, want 202 (body=%s)", rec.Code, rec.Body)
	}
	var accepted dto.PluginOperationAccepted
	if err := json.Unmarshal(rec.Body.Bytes(), &accepted); err != nil {
		t.Fatal(err)
	}

	<-p2Started

	cancelReq := httptest.NewRequest(http.MethodPost, "/api/v1/plugins/operations/"+accepted.OperationID+"/cancel", nil)
	cancelReq.Header.Set("Authorization", "Bearer "+bearer)
	cancelRec := httptest.NewRecorder()
	server.GetRouter().ServeHTTP(cancelRec, cancelReq)
	if cancelRec.Code != http.StatusOK {
		t.Fatalf("POST cancel = %d, want 200 (body=%s)", cancelRec.Code, cancelRec.Body)
	}

	done := waitRESTPluginOpDone(t, server, bearer, accepted.OperationID)
	if done.Status != dto.PluginOperationStatusCancelled {
		t.Fatalf("status = %q, want cancelled", done.Status)
	}

	mu.Lock()
	gotInvoked := slices.Clone(invoked)
	mu.Unlock()
	if !slices.Equal(gotInvoked, []string{"p1.plg", "p2.plg"}) {
		t.Fatalf("invoked = %v, want [p1.plg p2.plg] (p3 skipped on cancel)", gotInvoked)
	}

	byName := make(map[string]dto.PluginOperationItem, len(done.Results))
	for _, r := range done.Results {
		byName[r.Name] = r
	}
	if byName["p1"].Status != dto.PluginBatchItemStatusSucceeded {
		t.Fatalf("p1 result = %+v, want succeeded", byName["p1"])
	}
	p2Res, ok := byName["p2"]
	if !ok || p2Res.Status != dto.PluginBatchItemStatusCancelled || !strings.Contains(strings.ToLower(p2Res.Reason), "cancelled") {
		t.Fatalf("p2 result = %+v (present=%v), want cancelled with reason", p2Res, ok)
	}
	if _, ok := byName["p3"]; ok {
		t.Fatalf("p3 should not be in results after mid-batch cancellation: %+v", byName["p3"])
	}
}
