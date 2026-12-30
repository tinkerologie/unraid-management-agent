package agent

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/agent/llm"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/agent/memory"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/agent/tools"
)

func TestAgentScopeBlocksOutOfDomainAutoExecute(t *testing.T) {
	docker := &recordingDocker{}
	reg := tools.BuildDefault(fakeState{}, docker)
	p := llm.NewMockProvider(
		&llm.ChatResponse{Text: "[]"},
		&llm.ChatResponse{ToolCalls: []llm.ToolCall{
			{ID: "c1", Name: "get_system_info", Args: "{}"},
			{ID: "c2", Name: "restart_container", Args: `{"container_id":"0123456789ab"}`},
		}},
		&llm.ChatResponse{Text: "Restart blocked by token scope."},
	)
	cfg := dto.DefaultAgentConfig()
	cfg.Enabled = true
	cfg.Autonomy[dto.RiskLow] = dto.ModeAuto

	svc := NewService(cfg, p, reg, NewStore(t.TempDir()), memory.NewStore(t.TempDir(), 0), nil)

	sysOnlyCtx := WithCallerPrincipal(context.Background(), &domain.AuthPrincipal{
		ID:      "tok_sys",
		Name:    "sys-only",
		Role:    domain.AuthRoleOperator,
		Domains: []string{"system"},
		Source:  domain.AuthSourceManagedToken,
	})

	sess, err := svc.StartSession(sysOnlyCtx, "restart plex")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if len(docker.restarts) != 0 {
		t.Fatalf("system-only operator must not execute restart_container, got restarts=%v", docker.restarts)
	}
	if sess.Status != dto.SessionCompleted {
		t.Fatalf("status=%q, want completed", sess.Status)
	}
	if sess.AuthRole != string(domain.AuthRoleOperator) || !slices.Equal(sess.AuthDomains, []string{"system"}) {
		t.Fatalf("session scope not persisted: role=%q domains=%v", sess.AuthRole, sess.AuthDomains)
	}
	if len(sess.Steps) == 0 || len(sess.Steps[0].ToolCalls) != 2 {
		t.Fatalf("expected 2 tool call records, got %+v", sess.Steps)
	}
	if sess.Steps[0].ToolCalls[0].Error != "" {
		t.Errorf("read-only get_system_info should succeed, got error=%q", sess.Steps[0].ToolCalls[0].Error)
	}
	if sess.Steps[0].ToolCalls[1].Error != "forbidden" || !strings.Contains(sess.Steps[0].ToolCalls[1].Result, "not permitted by the API token scope") {
		t.Errorf("restart_container should be refused by token scope, got %+v", sess.Steps[0].ToolCalls[1])
	}
}

func TestAgentScopeAllowsInDomainAutoExecute(t *testing.T) {
	docker := &recordingDocker{}
	reg := tools.BuildDefault(fakeState{}, docker)
	p := llm.NewMockProvider(
		&llm.ChatResponse{Text: "[]"},
		&llm.ChatResponse{ToolCalls: []llm.ToolCall{
			{ID: "c1", Name: "restart_container", Args: `{"container_id":"0123456789ab"}`},
		}},
		&llm.ChatResponse{Text: "Container restarted."},
	)
	cfg := dto.DefaultAgentConfig()
	cfg.Enabled = true
	cfg.Autonomy[dto.RiskLow] = dto.ModeAuto

	svc := NewService(cfg, p, reg, NewStore(t.TempDir()), memory.NewStore(t.TempDir(), 0), nil)
	sysDockerCtx := WithCallerPrincipal(context.Background(), &domain.AuthPrincipal{
		ID:      "tok_sys_docker",
		Name:    "sys-docker",
		Role:    domain.AuthRoleOperator,
		Domains: []string{"system", "docker"},
		Source:  domain.AuthSourceManagedToken,
	})

	sess, err := svc.StartSession(sysDockerCtx, "restart plex")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if !slices.Equal(docker.restarts, []string{"0123456789ab"}) {
		t.Fatalf("system+docker operator should execute restart_container, got restarts=%v", docker.restarts)
	}
	if sess.Status != dto.SessionCompleted {
		t.Fatalf("status=%q, want completed", sess.Status)
	}
}

func TestAgentMutatingToolWithEmptyDomainFailsClosedToAdmin(t *testing.T) {
	called := false
	reg := tools.NewRegistry()
	reg.Register(tools.Tool{
		Name:     "custom_mutating_tool",
		RiskTier: dto.RiskLow,
		// Domain intentionally empty -> must fail closed for non-admin.
		Invoke: func(_ context.Context, _ string) (string, error) {
			called = true
			return "mutated", nil
		},
	})
	cfg := dto.DefaultAgentConfig()
	cfg.Enabled = true
	cfg.Autonomy[dto.RiskLow] = dto.ModeAuto

	// Unscoped operator must still be refused when Domain is empty on a mutating tool.
	p1 := llm.NewMockProvider(
		&llm.ChatResponse{Text: "[]"},
		&llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "m1", Name: "custom_mutating_tool", Args: "{}"}}},
		&llm.ChatResponse{Text: "Refused."},
	)
	svc1 := NewService(cfg, p1, reg, NewStore(t.TempDir()), nil, nil)
	opCtx := WithCallerPrincipal(context.Background(), &domain.AuthPrincipal{
		ID:     "tok_op",
		Role:   domain.AuthRoleOperator,
		Source: domain.AuthSourceManagedToken,
	})
	sess, err := svc1.StartSession(opCtx, "run custom tool")
	if err != nil {
		t.Fatalf("StartSession(op): %v", err)
	}
	if called {
		t.Fatal("empty-domain mutating tool must fail closed for non-admin operator")
	}
	if len(sess.Steps) == 0 || len(sess.Steps[0].ToolCalls) != 1 || sess.Steps[0].ToolCalls[0].Error != "forbidden" {
		t.Fatalf("expected forbidden refusal, got %+v", sess.Steps)
	}

	// Admin CAN execute it.
	p2 := llm.NewMockProvider(
		&llm.ChatResponse{Text: "[]"},
		&llm.ChatResponse{ToolCalls: []llm.ToolCall{{ID: "m2", Name: "custom_mutating_tool", Args: "{}"}}},
		&llm.ChatResponse{Text: "Done."},
	)
	svc2 := NewService(cfg, p2, reg, NewStore(t.TempDir()), nil, nil)
	adminCtx := WithCallerPrincipal(context.Background(), &domain.AuthPrincipal{
		ID:     "tok_admin",
		Role:   domain.AuthRoleAdmin,
		Source: domain.AuthSourceManagedToken,
	})
	if _, err := svc2.StartSession(adminCtx, "run custom tool"); err != nil {
		t.Fatalf("StartSession(admin): %v", err)
	}
	if !called {
		t.Fatal("admin should be allowed to execute empty-domain mutating tool")
	}
}

func TestAgentApproveActionEnforcesCallerAndSessionScope(t *testing.T) {
	docker := &recordingDocker{}
	reg := tools.BuildDefault(fakeState{}, docker)
	p := llm.NewMockProvider(
		&llm.ChatResponse{Text: "[]"},
		&llm.ChatResponse{ToolCalls: []llm.ToolCall{
			{ID: "a1", Name: "restart_container", Args: `{"container_id":"0123456789ab"}`},
		}},
		&llm.ChatResponse{Text: "Restarted."},
	)
	cfg := dto.DefaultAgentConfig()
	cfg.Enabled = true
	cfg.Autonomy[dto.RiskLow] = dto.ModeApprove

	svc := NewService(cfg, p, reg, NewStore(t.TempDir()), nil, nil)

	// Admin starts session -> pauses awaiting approval for restart_container.
	adminCtx := WithCallerPrincipal(context.Background(), &domain.AuthPrincipal{
		ID: "tok_admin", Role: domain.AuthRoleAdmin, Source: domain.AuthSourceManagedToken,
	})
	paused, err := svc.StartSession(adminCtx, "restart plex")
	if err != nil || paused.Status != dto.SessionAwaitingApproval || paused.PendingApproval == nil {
		t.Fatalf("precondition failed: status=%q pending=%+v err=%v", paused.Status, paused.PendingApproval, err)
	}

	// system-only operator CANNOT approve restart_container -> ErrForbidden, session remains awaiting_approval.
	sysOnlyCtx := WithCallerPrincipal(context.Background(), &domain.AuthPrincipal{
		ID: "tok_sys", Role: domain.AuthRoleOperator, Domains: []string{"system"}, Source: domain.AuthSourceManagedToken,
	})
	if _, err := svc.ApproveAction(sysOnlyCtx, paused.ID, paused.PendingApproval.ActionID, true); !errors.Is(err, ErrForbidden) {
		t.Fatalf("system-only ApproveAction err = %v, want ErrForbidden", err)
	}
	if len(docker.restarts) != 0 {
		t.Fatalf("forbidden approval must not call Docker, got %v", docker.restarts)
	}
	stillPaused, ok := svc.GetSession(paused.ID)
	if !ok || stillPaused.Status != dto.SessionAwaitingApproval {
		t.Fatalf("session should remain awaiting_approval after forbidden approve, got %+v", stillPaused)
	}

	// system+docker operator CAN approve restart_container.
	sysDockerCtx := WithCallerPrincipal(context.Background(), &domain.AuthPrincipal{
		ID: "tok_sys_docker", Role: domain.AuthRoleOperator, Domains: []string{"system", "docker"}, Source: domain.AuthSourceManagedToken,
	})
	resumed, err := svc.ApproveAction(sysDockerCtx, paused.ID, paused.PendingApproval.ActionID, true)
	if err != nil {
		t.Fatalf("system+docker ApproveAction err = %v", err)
	}
	if resumed.Status != dto.SessionCompleted || !slices.Equal(docker.restarts, []string{"0123456789ab"}) {
		t.Fatalf("want completed with restart, got status=%q restarts=%v", resumed.Status, docker.restarts)
	}
}

func TestAgentSessionRetainsOriginalScopeOnSendMessage(t *testing.T) {
	docker := &recordingDocker{}
	reg := tools.BuildDefault(fakeState{}, docker)
	p := llm.NewMockProvider(
		&llm.ChatResponse{Text: "[]"},
		&llm.ChatResponse{Text: "Initial answer."},
		&llm.ChatResponse{ToolCalls: []llm.ToolCall{
			{ID: "f1", Name: "restart_container", Args: `{"container_id":"0123456789ab"}`},
		}},
		&llm.ChatResponse{Text: "Refused on follow-up."},
	)
	cfg := dto.DefaultAgentConfig()
	cfg.Enabled = true
	cfg.Autonomy[dto.RiskLow] = dto.ModeAuto

	svc := NewService(cfg, p, reg, NewStore(t.TempDir()), nil, nil)
	sysOnlyCtx := WithCallerPrincipal(context.Background(), &domain.AuthPrincipal{
		ID: "tok_sys", Role: domain.AuthRoleOperator, Domains: []string{"system"}, Source: domain.AuthSourceManagedToken,
	})
	sess, err := svc.StartSession(sysOnlyCtx, "check status")
	if err != nil || sess.Status != dto.SessionCompleted {
		t.Fatalf("start: status=%q err=%v", sess.Status, err)
	}

	// Even if SendMessage is later called without a caller principal or with a broader principal,
	// the session's stored scope still refuses restart_container.
	adminCtx := WithCallerPrincipal(context.Background(), &domain.AuthPrincipal{
		ID: "tok_admin", Role: domain.AuthRoleAdmin, Source: domain.AuthSourceManagedToken,
	})
	out, err := svc.SendMessage(adminCtx, sess.ID, "now restart plex")
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if len(docker.restarts) != 0 {
		t.Fatalf("session created by system-only token must retain its scope, got restarts=%v", docker.restarts)
	}
	if out.Status != dto.SessionCompleted {
		t.Fatalf("status=%q, want completed", out.Status)
	}
}

func TestAgentConfirmPreferenceEnforcesToolDomainScope(t *testing.T) {
	reg := tools.BuildDefault(fakeState{}, fakeDocker{})
	mem := memory.NewStore(t.TempDir(), 0)
	mem.AddPreference(dto.AgentPreference{
		ID:      "pref-docker",
		Kind:    dto.KindAutoApproveTool,
		Subject: "restart_container",
		Status:  dto.PreferencePending,
	})
	mem.AddPreference(dto.AgentPreference{
		ID:      "pref-unknown",
		Kind:    dto.KindAutoApproveTool,
		Subject: "nonexistent_tool",
		Status:  dto.PreferencePending,
	})
	cfg := dto.DefaultAgentConfig()
	cfg.Enabled = true
	svc := NewService(cfg, llm.NewMockProvider(), reg, NewStore(t.TempDir()), mem, nil)

	sysOnlyCtx := WithCallerPrincipal(context.Background(), &domain.AuthPrincipal{
		ID: "tok_sys", Role: domain.AuthRoleOperator, Domains: []string{"system"}, Source: domain.AuthSourceManagedToken,
	})
	if err := svc.ConfirmPreference(sysOnlyCtx, "pref-docker"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("system-only ConfirmPreference(restart_container) err = %v, want ErrForbidden", err)
	}
	if err := svc.ConfirmPreference(sysOnlyCtx, "pref-unknown"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("system-only ConfirmPreference(unknown) err = %v, want ErrForbidden", err)
	}

	sysDockerCtx := WithCallerPrincipal(context.Background(), &domain.AuthPrincipal{
		ID: "tok_sys_docker", Role: domain.AuthRoleOperator, Domains: []string{"system", "docker"}, Source: domain.AuthSourceManagedToken,
	})
	if err := svc.ConfirmPreference(sysDockerCtx, "pref-docker"); err != nil {
		t.Fatalf("system+docker ConfirmPreference(restart_container) err = %v", err)
	}
	if err := svc.ConfirmPreference(sysDockerCtx, "pref-unknown"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("system+docker ConfirmPreference(unknown) err = %v, want ErrForbidden", err)
	}

	adminCtx := WithCallerPrincipal(context.Background(), &domain.AuthPrincipal{
		ID: "tok_admin", Role: domain.AuthRoleAdmin, Source: domain.AuthSourceManagedToken,
	})
	if err := svc.ConfirmPreference(adminCtx, "pref-unknown"); err != nil {
		t.Fatalf("admin ConfirmPreference(unknown) err = %v", err)
	}
}

func TestAgentRBACHelpersEdgeCases(t *testing.T) {
	// Nil context and nil principal are handled safely without panic.
	if got := CallerPrincipalFromContext(nil); got != nil { //nolint:staticcheck // testing explicit nil context guard
		t.Fatalf("CallerPrincipalFromContext(nil) = %+v, want nil", got)
	}
	base := context.Background()
	if got := WithCallerPrincipal(base, nil); got != base {
		t.Fatal("WithCallerPrincipal(ctx, nil) should return original context")
	}

	// Read-only tool with an explicit Domain enforces domain scope for non-admin principals.
	scopedRead := tools.Tool{Name: "read_docker_secret", RiskTier: dto.RiskReadOnly, Domain: "docker"}
	sysOnly := &domain.AuthPrincipal{ID: "tok_sys", Role: domain.AuthRoleOperator, Domains: []string{"system"}, Source: domain.AuthSourceManagedToken}
	if principalPermitsTool(sysOnly, scopedRead) {
		t.Fatal("system-only principal must not access read-only tool scoped to docker")
	}
	if !principalPermitsTool(nil, scopedRead) {
		t.Fatal("nil principal should be permitted")
	}

	// scopePermitsUnknownTool denies non-admin session or caller principals, allows admin/unauthenticated.
	opSess := &dto.AgentSession{AuthRole: string(domain.AuthRoleOperator), AuthDomains: []string{"system"}}
	if scopePermitsUnknownTool(base, opSess) {
		t.Fatal("non-admin session must not permit unknown tool")
	}
	if scopePermitsUnknownTool(WithCallerPrincipal(base, sysOnly), nil) {
		t.Fatal("non-admin caller must not permit unknown tool")
	}
	if !scopePermitsUnknownTool(base, nil) {
		t.Fatal("unauthenticated session+caller should allow unknown tool fallback")
	}
}
