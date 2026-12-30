package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/agent"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/agent/llm"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/agent/memory"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/agent/tools"
)

type agentTestState struct{}

func (agentTestState) SystemJSON() (any, bool) { return map[string]string{"host": "tower"}, true }
func (agentTestState) ArrayJSON() (any, bool)  { return map[string]string{"state": "STARTED"}, true }
func (agentTestState) DockerJSON() (any, bool) { return []string{}, true }

type agentTestDocker struct{}

func (agentTestDocker) Restart(string) error { return nil }

func newAgentServer(t *testing.T) *Server {
	t.Helper()
	hub := domain.NewEventBus(10)
	s := NewServer(&domain.Context{AllowUnauthenticatedWrites: true, Hub: hub})
	cfg := dto.DefaultAgentConfig()
	cfg.Enabled = true
	p := llm.NewMockProvider(
		&llm.ChatResponse{Text: "[]"},
		&llm.ChatResponse{Text: "Healthy.", OutputTokens: 3},
	)
	reg := tools.BuildDefault(agentTestState{}, agentTestDocker{})
	svc := agent.NewService(cfg, p, reg, agent.NewStore(t.TempDir()), memory.NewStore(t.TempDir(), 0), s)
	s.SetAgent(svc)
	return s
}

func TestAgentStartSession(t *testing.T) {
	s := newAgentServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/sessions", strings.NewReader(`{"goal":"status?"}`))
	rr := httptest.NewRecorder()
	s.GetRouter().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "Healthy.") {
		t.Fatalf("expected answer in body, got %s", rr.Body.String())
	}
}

func TestAgentStartSessionMissingGoal(t *testing.T) {
	s := newAgentServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/sessions", strings.NewReader(`{}`))
	rr := httptest.NewRecorder()
	s.GetRouter().ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d body=%s", rr.Code, rr.Body.String())
	}
}

func TestAgentListSessions(t *testing.T) {
	s := newAgentServer(t)
	// Start one session so the list is non-empty.
	start := httptest.NewRequest(http.MethodPost, "/api/v1/agent/sessions", strings.NewReader(`{"goal":"status?"}`))
	s.GetRouter().ServeHTTP(httptest.NewRecorder(), start)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/agent/sessions", nil)
	rr := httptest.NewRecorder()
	s.GetRouter().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "status?") {
		t.Fatalf("expected listed session in body, got %s", rr.Body.String())
	}
}

func TestAgentGetSession(t *testing.T) {
	s := newAgentServer(t)
	start := httptest.NewRequest(http.MethodPost, "/api/v1/agent/sessions", strings.NewReader(`{"goal":"status?"}`))
	startRR := httptest.NewRecorder()
	s.GetRouter().ServeHTTP(startRR, start)

	sessions := s.agentSvc.ListSessions()
	if len(sessions) == 0 {
		t.Fatalf("expected at least one session")
	}
	id := sessions[0].ID

	req := httptest.NewRequest(http.MethodGet, "/api/v1/agent/sessions/"+id, nil)
	rr := httptest.NewRecorder()
	s.GetRouter().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), id) {
		t.Fatalf("expected session id in body, got %s", rr.Body.String())
	}
}

func TestAgentGetSessionNotFound(t *testing.T) {
	s := newAgentServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/agent/sessions/does-not-exist", nil)
	rr := httptest.NewRecorder()
	s.GetRouter().ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d body=%s", rr.Code, rr.Body.String())
	}
}

func TestAgentStartSessionRejectsBadInput(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "empty goal", body: `{"goal":""}`},
		{name: "whitespace goal", body: `{"goal":"   "}`},
		{name: "over-length goal", body: `{"goal":"` + strings.Repeat("a", 5000) + `"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newAgentServer(t)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/sessions", strings.NewReader(tc.body))
			rr := httptest.NewRecorder()
			s.GetRouter().ServeHTTP(rr, req)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d body=%s", rr.Code, rr.Body.String())
			}
		})
	}
}

func TestAgentGetSessionInjectionID(t *testing.T) {
	// A path-traversal/injection-flavored ID must be treated as an unknown
	// session: the handler looks it up by exact key and never touches the
	// filesystem, so the response is 404 with no leak.
	cases := []string{
		"..etc-passwd",        // dotted, single segment (reaches the handler)
		"sess-1%3Bcat%20/etc", // injection-flavored, single segment
	}
	for _, id := range cases {
		t.Run(id, func(t *testing.T) {
			s := newAgentServer(t)
			req := httptest.NewRequest(http.MethodGet, "/api/v1/agent/sessions/"+id, nil)
			rr := httptest.NewRecorder()
			s.GetRouter().ServeHTTP(rr, req)
			if rr.Code != http.StatusNotFound {
				t.Fatalf("expected 404 for injection-ish id %q, got %d body=%s", id, rr.Code, rr.Body.String())
			}
		})
	}
}

func TestAgentDisabledReturns503(t *testing.T) {
	hub := domain.NewEventBus(10)
	s := NewServer(&domain.Context{AllowUnauthenticatedWrites: true, Hub: hub}) // agent NOT set
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/sessions", strings.NewReader(`{"goal":"x"}`))
	rr := httptest.NewRecorder()
	s.GetRouter().ServeHTTP(rr, req)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "\"success\":false") {
		t.Fatalf("expected Success=false in body, got %s", rr.Body.String())
	}
}

func TestAgentApproveEndpoint(t *testing.T) {
	s := NewServer(&domain.Context{AllowUnauthenticatedWrites: true, Hub: domain.NewEventBus(10)})
	cfg := dto.DefaultAgentConfig()
	cfg.Enabled = true
	p := llm.NewMockProvider(
		&llm.ChatResponse{Text: "[]"},
		&llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "tu1", Name: "stop_array", Args: "{}"}}, OutputTokens: 2},
		&llm.ChatResponse{Text: "done", OutputTokens: 1},
	)
	reg := tools.NewRegistry()
	reg.Register(tools.Tool{Name: "stop_array", RiskTier: dto.RiskHigh,
		Invoke: func(_ context.Context, _ string) (string, error) { return "stopped", nil }})
	svc := agent.NewService(cfg, p, reg, agent.NewStore(t.TempDir()), memory.NewStore(t.TempDir(), 0), s)
	s.SetAgent(svc)

	start := httptest.NewRequest(http.MethodPost, "/api/v1/agent/sessions", strings.NewReader(`{"goal":"stop array"}`))
	sr := httptest.NewRecorder()
	s.GetRouter().ServeHTTP(sr, start)
	var started dto.AgentSession
	if err := json.Unmarshal(sr.Body.Bytes(), &started); err != nil {
		t.Fatalf("unmarshal start: %v body=%s", err, sr.Body.String())
	}
	if started.Status != dto.SessionAwaitingApproval {
		t.Fatalf("expected awaiting_approval, got %q (body=%s)", started.Status, sr.Body.String())
	}

	body := `{"action_id":"` + started.PendingApproval.ActionID + `","approve":true}`
	ar := httptest.NewRequest(http.MethodPost, "/api/v1/agent/sessions/"+started.ID+"/approve", strings.NewReader(body))
	rr := httptest.NewRecorder()
	s.GetRouter().ServeHTTP(rr, ar)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"completed"`) {
		t.Fatalf("approve failed: code=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestAgentMemoryEndpoint(t *testing.T) {
	s := newAgentServer(t)
	// Run a session so there is an incident recorded.
	start := httptest.NewRequest(http.MethodPost, "/api/v1/agent/sessions", strings.NewReader(`{"goal":"is it healthy?"}`))
	s.GetRouter().ServeHTTP(httptest.NewRecorder(), start)

	rr := httptest.NewRecorder()
	s.GetRouter().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/agent/memory", nil))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "incidents") {
		t.Fatalf("memory endpoint: code=%d body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "preferences") {
		t.Fatalf("expected preferences key, got %s", rr.Body.String())
	}
}

func TestAgentMemoryDisabledReturns503(t *testing.T) {
	s := NewServer(&domain.Context{AllowUnauthenticatedWrites: true, Hub: domain.NewEventBus(10)}) // agent NOT set
	rr := httptest.NewRecorder()
	s.GetRouter().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/agent/memory", nil))
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d body=%s", rr.Code, rr.Body.String())
	}
}

func TestAgentSendMessageMissingMessage(t *testing.T) {
	s := newAgentServer(t)
	start := httptest.NewRequest(http.MethodPost, "/api/v1/agent/sessions", strings.NewReader(`{"goal":"status?"}`))
	sr := httptest.NewRecorder()
	s.GetRouter().ServeHTTP(sr, start)
	var started dto.AgentSession
	_ = json.Unmarshal(sr.Body.Bytes(), &started)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/sessions/"+started.ID+"/messages", strings.NewReader(`{"message":""}`))
	rr := httptest.NewRecorder()
	s.GetRouter().ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d body=%s", rr.Code, rr.Body.String())
	}
}

func TestAgentConfirmPreferenceUnknown(t *testing.T) {
	s := newAgentServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/preferences/does-not-exist/confirm", nil)
	rr := httptest.NewRecorder()
	s.GetRouter().ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown preference, got %d body=%s", rr.Code, rr.Body.String())
	}
}

func TestAgentCancelEndpoint(t *testing.T) {
	s := NewServer(&domain.Context{AllowUnauthenticatedWrites: true, Hub: domain.NewEventBus(10)})
	cfg := dto.DefaultAgentConfig()
	cfg.Enabled = true
	p := llm.NewMockProvider(
		&llm.ChatResponse{Text: "[]"},
		&llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "tu1", Name: "stop_array", Args: "{}"}}, OutputTokens: 2},
	)
	reg := tools.NewRegistry()
	reg.Register(tools.Tool{Name: "stop_array", RiskTier: dto.RiskHigh,
		Invoke: func(_ context.Context, _ string) (string, error) { return "stopped", nil }})
	svc := agent.NewService(cfg, p, reg, agent.NewStore(t.TempDir()), memory.NewStore(t.TempDir(), 0), s)
	s.SetAgent(svc)

	start := httptest.NewRequest(http.MethodPost, "/api/v1/agent/sessions", strings.NewReader(`{"goal":"stop array"}`))
	sr := httptest.NewRecorder()
	s.GetRouter().ServeHTTP(sr, start)
	var started dto.AgentSession
	_ = json.Unmarshal(sr.Body.Bytes(), &started)

	cr := httptest.NewRequest(http.MethodPost, "/api/v1/agent/sessions/"+started.ID+"/cancel", nil)
	rr := httptest.NewRecorder()
	s.GetRouter().ServeHTTP(rr, cr)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"cancelled"`) {
		t.Fatalf("cancel failed: code=%d body=%s", rr.Code, rr.Body.String())
	}
}

type recordingAgentTestDocker struct{ restarts []string }

func (d *recordingAgentTestDocker) Restart(id string) error {
	d.restarts = append(d.restarts, id)
	return nil
}

func TestAgentRESTDomainScopeEnforcement(t *testing.T) {
	tokenStore := domain.NewTokenStore(t.TempDir())
	sysOnly, err := tokenStore.Create(domain.CreateTokenInput{Name: "sys-only", Role: domain.AuthRoleOperator, Domains: []string{"system"}})
	if err != nil {
		t.Fatalf("create sys-only: %v", err)
	}
	sysDocker, err := tokenStore.Create(domain.CreateTokenInput{Name: "sys-docker", Role: domain.AuthRoleOperator, Domains: []string{"system", "docker"}})
	if err != nil {
		t.Fatalf("create sys-docker: %v", err)
	}
	adminTok, err := tokenStore.Create(domain.CreateTokenInput{Name: "admin", Role: domain.AuthRoleAdmin})
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}

	doAgentReq := func(s *Server, method, path, bearer, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+bearer)
		rr := httptest.NewRecorder()
		s.GetRouter().ServeHTTP(rr, req)
		return rr
	}

	t.Run("system-only cannot auto-execute restart_container while system+docker can", func(t *testing.T) {
		docker := &recordingAgentTestDocker{}
		s := NewServer(&domain.Context{Config: domain.Config{Port: 8043, WebSocketDisabled: true}, Hub: domain.NewEventBus(10)})
		t.Cleanup(s.Stop)
		s.SetTokenStore(tokenStore)

		cfg := dto.DefaultAgentConfig()
		cfg.Enabled = true
		cfg.Autonomy[dto.RiskLow] = dto.ModeAuto
		p := llm.NewMockProvider(
			&llm.ChatResponse{Text: "[]"},
			&llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "r1", Name: "restart_container", Args: `{"container_id":"0123456789ab"}`}}},
			&llm.ChatResponse{Text: "Refused."},
			&llm.ChatResponse{Text: "[]"},
			&llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "r2", Name: "restart_container", Args: `{"container_id":"0123456789ab"}`}}},
			&llm.ChatResponse{Text: "Restarted."},
		)
		reg := tools.BuildDefault(agentTestState{}, docker)
		svc := agent.NewService(cfg, p, reg, agent.NewStore(t.TempDir()), memory.NewStore(t.TempDir(), 0), s)
		s.SetAgent(svc)

		rr1 := doAgentReq(s, http.MethodPost, "/api/v1/agent/sessions", sysOnly.Token, `{"goal":"restart plex"}`)
		if rr1.Code != http.StatusOK {
			t.Fatalf("sys-only start status = %d body=%s", rr1.Code, rr1.Body.String())
		}
		if len(docker.restarts) != 0 {
			t.Fatalf("sys-only must not restart container, got %v", docker.restarts)
		}

		rr2 := doAgentReq(s, http.MethodPost, "/api/v1/agent/sessions", sysDocker.Token, `{"goal":"restart plex"}`)
		if rr2.Code != http.StatusOK {
			t.Fatalf("sys+docker start status = %d body=%s", rr2.Code, rr2.Body.String())
		}
		if len(docker.restarts) != 1 || docker.restarts[0] != "0123456789ab" {
			t.Fatalf("sys+docker should restart container, got %v", docker.restarts)
		}
	})

	t.Run("system-only gets 403 on approve and confirm_preference for restart_container", func(t *testing.T) {
		docker := &recordingAgentTestDocker{}
		s := NewServer(&domain.Context{Config: domain.Config{Port: 8043, WebSocketDisabled: true}, Hub: domain.NewEventBus(10)})
		t.Cleanup(s.Stop)
		s.SetTokenStore(tokenStore)

		cfg := dto.DefaultAgentConfig()
		cfg.Enabled = true
		cfg.Autonomy[dto.RiskLow] = dto.ModeApprove
		p := llm.NewMockProvider(
			&llm.ChatResponse{Text: "[]"},
			&llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "ap1", Name: "restart_container", Args: `{"container_id":"0123456789ab"}`}}},
			&llm.ChatResponse{Text: "Done."},
		)
		mem := memory.NewStore(t.TempDir(), 0)
		mem.AddPreference(dto.AgentPreference{
			ID:      "pref-1",
			Kind:    dto.KindAutoApproveTool,
			Subject: "restart_container",
			Status:  dto.PreferencePending,
		})
		reg := tools.BuildDefault(agentTestState{}, docker)
		svc := agent.NewService(cfg, p, reg, agent.NewStore(t.TempDir()), mem, s)
		s.SetAgent(svc)

		// Admin starts session and pauses on restart_container.
		sr := doAgentReq(s, http.MethodPost, "/api/v1/agent/sessions", adminTok.Token, `{"goal":"restart plex"}`)
		var paused dto.AgentSession
		if err := json.Unmarshal(sr.Body.Bytes(), &paused); err != nil || paused.Status != dto.SessionAwaitingApproval {
			t.Fatalf("expected awaiting_approval, got code=%d body=%s", sr.Code, sr.Body.String())
		}

		// system-only CANNOT approve -> 403 with no-store.
		rrApproveDenied := doAgentReq(s, http.MethodPost, "/api/v1/agent/sessions/"+paused.ID+"/approve", sysOnly.Token, `{"action_id":"ap1","approve":true}`)
		if rrApproveDenied.Code != http.StatusForbidden {
			t.Errorf("sys-only approve status = %d, want 403 (body=%s)", rrApproveDenied.Code, rrApproveDenied.Body.String())
		}
		if got := rrApproveDenied.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}

		// system-only CANNOT confirm auto_approve_tool for restart_container -> 403 with no-store.
		rrPrefDenied := doAgentReq(s, http.MethodPost, "/api/v1/agent/preferences/pref-1/confirm", sysOnly.Token, "")
		if rrPrefDenied.Code != http.StatusForbidden {
			t.Errorf("sys-only confirm preference status = %d, want 403 (body=%s)", rrPrefDenied.Code, rrPrefDenied.Body.String())
		}
		if got := rrPrefDenied.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}

		// system+docker CAN approve and confirm preference.
		rrApproveOK := doAgentReq(s, http.MethodPost, "/api/v1/agent/sessions/"+paused.ID+"/approve", sysDocker.Token, `{"action_id":"ap1","approve":true}`)
		if rrApproveOK.Code != http.StatusOK || len(docker.restarts) != 1 {
			t.Fatalf("sys+docker approve failed: code=%d restarts=%v body=%s", rrApproveOK.Code, docker.restarts, rrApproveOK.Body.String())
		}
		rrPrefOK := doAgentReq(s, http.MethodPost, "/api/v1/agent/preferences/pref-1/confirm", sysDocker.Token, "")
		if rrPrefOK.Code != http.StatusOK {
			t.Fatalf("sys+docker confirm preference failed: code=%d body=%s", rrPrefOK.Code, rrPrefOK.Body.String())
		}

		// Follow-up message via /messages propagates caller principal too.
		rrMsg := doAgentReq(s, http.MethodPost, "/api/v1/agent/sessions/"+paused.ID+"/messages", sysOnly.Token, `{"message":"check again"}`)
		if rrMsg.Code != http.StatusOK && rrMsg.Code != http.StatusBadRequest {
			t.Fatalf("unexpected /messages status = %d body=%s", rrMsg.Code, rrMsg.Body.String())
		}
	})
}
