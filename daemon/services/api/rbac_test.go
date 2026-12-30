package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/modelcontextprotocol/go-sdk/auth"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
)

// TestRBACRoutePolicyCoversAllRoutes ensures every registered REST route has an
// explicit RBAC policy, no stale policies remain, and every referenced domain is
// one of the 15 canonical operator domains.
func TestRBACRoutePolicyCoversAllRoutes(t *testing.T) {
	server := NewServer(&domain.Context{Config: domain.Config{Port: 8043}})
	t.Cleanup(server.Stop)

	seen := make(map[routePolicyKey]bool)

	err := server.GetRouter().Walk(func(r *mux.Route, _ *mux.Router, _ []*mux.Route) error {
		tmpl, err := r.GetPathTemplate()
		if err != nil {
			return nil
		}
		if strings.HasPrefix(tmpl, swaggerPathPrefix) || tmpl == "/mcp" || tmpl == "/mcp/" || tmpl == mcpStatelessPath {
			return nil
		}
		// Skip subrouter prefix-only entries that have no handler of their own.
		if r.GetHandler() == nil {
			return nil
		}

		methods, err := r.GetMethods()
		if err != nil || len(methods) == 0 {
			// Method-less routes (currently /api/v1/ws) must have an explicit GET policy.
			key := routePolicyKey{method: http.MethodGet, template: tmpl}
			seen[key] = true
			if _, ok := routeRBACPolicies[key]; !ok {
				t.Errorf("unmapped RBAC route (methodless): GET %s", tmpl)
			}
			return nil
		}

		for _, m := range methods {
			key := routePolicyKey{method: m, template: tmpl}
			seen[key] = true
			if _, ok := routeRBACPolicies[key]; !ok {
				t.Errorf("unmapped RBAC route: %s %s", m, tmpl)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("router.Walk failed: %v", err)
	}

	for key, policy := range routeRBACPolicies {
		if !seen[key] {
			t.Errorf("stale RBAC policy for unregistered route: %s %s", key.method, key.template)
		}
		for _, d := range policy.domains {
			if !domain.IsCanonicalAuthDomain(d) {
				t.Errorf("route %s %s references non-canonical domain %q", key.method, key.template, d)
			}
		}
	}
}

func TestManagedTokenAuthAndRBACMatrix(t *testing.T) {
	dir := t.TempDir()
	store := domain.NewTokenStore(dir)
	if err := store.Load(); err != nil {
		t.Fatalf("store.Load(): %v", err)
	}

	roTok, err := store.Create(domain.CreateTokenInput{
		Name: "grafana",
		Role: domain.AuthRoleReadOnly,
	})
	if err != nil {
		t.Fatalf("Create(read_only): %v", err)
	}
	unscopedOpTok, err := store.Create(domain.CreateTokenInput{
		Name: "ops",
		Role: domain.AuthRoleOperator,
	})
	if err != nil {
		t.Fatalf("Create(operator): %v", err)
	}
	scopedNotifUPSTok, err := store.Create(domain.CreateTokenInput{
		Name:    "ha-notif-ups",
		Role:    domain.AuthRoleOperator,
		Domains: []string{"notifications", "ups"},
	})
	if err != nil {
		t.Fatalf("Create(scoped operator): %v", err)
	}
	scopedSettingsTok, err := store.Create(domain.CreateTokenInput{
		Name:    "settings-op",
		Role:    domain.AuthRoleOperator,
		Domains: []string{"settings"},
	})
	if err != nil {
		t.Fatalf("Create(settings operator): %v", err)
	}
	adminTok, err := store.Create(domain.CreateTokenInput{
		Name: "admin",
		Role: domain.AuthRoleAdmin,
	})
	if err != nil {
		t.Fatalf("Create(admin): %v", err)
	}
	revokedTok, err := store.Create(domain.CreateTokenInput{
		Name: "revoked-client",
		Role: domain.AuthRoleAdmin,
	})
	if err != nil {
		t.Fatalf("Create(revoked): %v", err)
	}
	if _, err := store.Revoke(revokedTok.Metadata.ID, false); err != nil {
		t.Fatalf("Revoke(revoked): %v", err)
	}

	const legacyToken = "legacy-admin-secret-token-123456"
	const mcpSecret = "mcp_connect_secret_0123456789abcdef0123456789" // pragma: allowlist secret

	server := NewServer(&domain.Context{
		Config: domain.Config{
			Port:              8043,
			APIToken:          legacyToken,
			MCPConnectSecret:  mcpSecret,
			WebSocketDisabled: true,
		},
	})
	t.Cleanup(server.Stop)
	server.SetTokenStore(store)

	doReq := func(method, path, bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(""))
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rr := httptest.NewRecorder()
		server.GetRouter().ServeHTTP(rr, req)
		return rr
	}

	t.Run("missing invalid and revoked tokens return 401", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			bearer string
		}{
			{name: "missing bearer", bearer: ""},
			{name: "unknown bearer", bearer: "uma_invalid_token"},
			{name: "revoked managed token", bearer: revokedTok.Token},
			{name: "mcp connect secret rejected as REST bearer", bearer: mcpSecret},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rr := doReq(http.MethodGet, "/api/v1/system", tc.bearer)
				if rr.Code != http.StatusUnauthorized {
					t.Errorf("status = %d, want 401", rr.Code)
				}
				if rr.Header().Get("WWW-Authenticate") == "" {
					t.Error("missing WWW-Authenticate header on 401")
				}
			})
		}
	})

	t.Run("auth exempt health stays open", func(t *testing.T) {
		rr := doReq(http.MethodGet, "/api/v1/health", "")
		if rr.Code != http.StatusOK {
			t.Errorf("GET /api/v1/health status = %d, want 200", rr.Code)
		}
	})

	t.Run("read_only token allows monitoring GETs and denies writes and admin reads", func(t *testing.T) {
		for _, path := range []string{"/api/v1/health", "/api/v1/system", "/metrics", "/api/v1/mcp/tool-policy"} {
			rr := doReq(http.MethodGet, path, roTok.Token)
			if rr.Code == http.StatusUnauthorized || rr.Code == http.StatusForbidden {
				t.Errorf("read_only GET %s returned %d, want allowed", path, rr.Code)
			}
		}

		denied := []struct{ method, path string }{
			{http.MethodGet, "/api/v1/system/flash/backup"},
			{http.MethodPost, "/api/v1/system/flash/backup"},
			{http.MethodPost, "/api/v1/notifications"},
			{http.MethodPost, "/api/v1/docker/abc123/start"},
			{http.MethodPost, "/api/v1/plugins/install"},
			{http.MethodPut, "/api/v1/array/slots/disk1"},
			{http.MethodPut, "/api/v1/mcp/tool-policy"},
		}
		for _, d := range denied {
			rr := doReq(d.method, d.path, roTok.Token)
			if rr.Code != http.StatusForbidden {
				t.Errorf("read_only %s %s status = %d, want 403", d.method, d.path, rr.Code)
			}
		}
	})

	t.Run("unscoped operator allows operational writes and denies admin-only routes", func(t *testing.T) {
		// Empty body reaches handlers -> 400 (NOT 401/403).
		for _, allowed := range []struct{ method, path string }{
			{http.MethodPost, "/api/v1/notifications"},
			{http.MethodPut, "/api/v1/settings/ups"},
			{http.MethodPut, "/api/v1/settings/time"},
			{http.MethodPost, "/api/v1/alerts/rules"},
		} {
			rr := doReq(allowed.method, allowed.path, unscopedOpTok.Token)
			if rr.Code == http.StatusUnauthorized || rr.Code == http.StatusForbidden {
				t.Errorf("unscoped operator %s %s status = %d, want allowed past RBAC", allowed.method, allowed.path, rr.Code)
			}
		}

		adminOnly := []struct{ method, path string }{
			{http.MethodGet, "/api/v1/system/flash/backup"},
			{http.MethodPost, "/api/v1/system/flash/backup"},
			{http.MethodPost, "/api/v1/plugins/install"},
			{http.MethodPost, "/api/v1/plugins/demo/update"},
			{http.MethodPost, "/api/v1/plugins/update-all"},
			{http.MethodDelete, "/api/v1/plugins/demo"},
			{http.MethodPost, "/api/v1/plugins/operations/op1/cancel"},
			{http.MethodPut, "/api/v1/array/slots/disk1"},
			{http.MethodDelete, "/api/v1/array/slots/disk1"},
			{http.MethodPut, "/api/v1/mcp/tool-policy"},
		}
		for _, a := range adminOnly {
			rr := doReq(a.method, a.path, unscopedOpTok.Token)
			if rr.Code != http.StatusForbidden {
				t.Errorf("unscoped operator %s %s status = %d, want 403", a.method, a.path, rr.Code)
			}
		}
	})

	t.Run("domain-scoped operator allows matching domains and denies others", func(t *testing.T) {
		for _, allowed := range []struct{ method, path string }{
			{http.MethodGet, "/api/v1/system"},
			{http.MethodPost, "/api/v1/notifications"},
			{http.MethodPut, "/api/v1/settings/ups"},
		} {
			rr := doReq(allowed.method, allowed.path, scopedNotifUPSTok.Token)
			if rr.Code == http.StatusUnauthorized || rr.Code == http.StatusForbidden {
				t.Errorf("scoped operator [notifications,ups] %s %s status = %d, want allowed", allowed.method, allowed.path, rr.Code)
			}
		}

		for _, denied := range []struct{ method, path string }{
			{http.MethodPost, "/api/v1/docker/abc123/start"},
			{http.MethodPost, "/api/v1/vm/ubuntu/start"},
			{http.MethodPost, "/api/v1/array/start"},
			{http.MethodPut, "/api/v1/settings/time"},
			{http.MethodPost, "/api/v1/system/reboot"},
			{http.MethodPost, "/api/v1/plugins/install"},
			{http.MethodPut, "/api/v1/mcp/tool-policy"},
		} {
			rr := doReq(denied.method, denied.path, scopedNotifUPSTok.Token)
			if rr.Code != http.StatusForbidden {
				t.Errorf("scoped operator [notifications,ups] %s %s status = %d, want 403", denied.method, denied.path, rr.Code)
			}
		}

		// settings domain also allows /settings/ups and /settings/time, but not notifications or mcp/tool-policy.
		if rr := doReq(http.MethodPut, "/api/v1/settings/ups", scopedSettingsTok.Token); rr.Code == http.StatusForbidden || rr.Code == http.StatusUnauthorized {
			t.Errorf("settings operator PUT /api/v1/settings/ups status = %d, want allowed", rr.Code)
		}
		if rr := doReq(http.MethodPost, "/api/v1/notifications", scopedSettingsTok.Token); rr.Code != http.StatusForbidden {
			t.Errorf("settings operator POST /api/v1/notifications status = %d, want 403", rr.Code)
		}
		if rr := doReq(http.MethodPut, "/api/v1/mcp/tool-policy", scopedSettingsTok.Token); rr.Code != http.StatusForbidden {
			t.Errorf("settings operator PUT /api/v1/mcp/tool-policy status = %d, want 403", rr.Code)
		}
	})

	t.Run("managed admin and legacy API_TOKEN pass admin RBAC", func(t *testing.T) {
		for _, bearer := range []string{adminTok.Token, legacyToken} {
			for _, route := range []struct{ method, path string }{
				{http.MethodPost, "/api/v1/plugins/install"},
				{http.MethodPut, "/api/v1/array/slots/disk1"},
				{http.MethodPut, "/api/v1/mcp/tool-policy"},
			} {
				rr := doReq(route.method, route.path, bearer)
				if rr.Code == http.StatusUnauthorized || rr.Code == http.StatusForbidden {
					t.Errorf("admin bearer %s %s status = %d, want allowed past RBAC", route.method, route.path, rr.Code)
				}
			}
		}
	})
}

func TestDynamicAuthActivationWithoutLegacyAPIToken(t *testing.T) {
	dir := t.TempDir()
	store := domain.NewTokenStore(dir)
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}

	server := NewServer(&domain.Context{
		Config: domain.Config{
			Port:              8043,
			WebSocketDisabled: true,
		},
	})
	t.Cleanup(server.Stop)
	server.SetTokenStore(store)

	// 1. No legacy API_TOKEN and no active managed tokens -> ADR 0005 applies.
	if server.AuthActive() {
		t.Fatal("AuthActive() = true with no tokens configured")
	}
	if !server.WritesLocked() {
		t.Fatal("WritesLocked() = false with no tokens configured")
	}
	recGet := httptest.NewRecorder()
	server.GetRouter().ServeHTTP(recGet, httptest.NewRequest(http.MethodGet, "/api/v1/system", nil))
	if recGet.Code == http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET returned 401 when no tokens exist")
	}
	recPost := httptest.NewRecorder()
	server.GetRouter().ServeHTTP(recPost, httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader("")))
	if recPost.Code != http.StatusForbidden {
		t.Fatalf("unauthenticated POST returned %d, want 403 write lock", recPost.Code)
	}

	// 2. Mint an active operator token -> auth activates dynamically and write-lock lifts!
	exp := time.Now().UTC().Add(time.Hour)
	opTok, err := store.Create(domain.CreateTokenInput{
		Name:      "dynamic-op",
		Role:      domain.AuthRoleOperator,
		Domains:   []string{"notifications"},
		ExpiresAt: &exp,
	})
	if err != nil {
		t.Fatalf("Create(): %v", err)
	}
	if !server.AuthActive() {
		t.Fatal("AuthActive() = false after creating active managed token")
	}
	if server.WritesLocked() {
		t.Fatal("WritesLocked() = true after creating active managed token")
	}

	// Unauthenticated GET is now 401.
	recGet2 := httptest.NewRecorder()
	server.GetRouter().ServeHTTP(recGet2, httptest.NewRequest(http.MethodGet, "/api/v1/system", nil))
	if recGet2.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET after token creation = %d, want 401", recGet2.Code)
	}

	// Authorized operator POST passes auth + write-lock + RBAC (hits handler -> 400 on empty body).
	reqPost := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(""))
	reqPost.Header.Set("Authorization", "Bearer "+opTok.Token)
	recPost2 := httptest.NewRecorder()
	server.GetRouter().ServeHTTP(recPost2, reqPost)
	if recPost2.Code != http.StatusBadRequest {
		t.Fatalf("authorized operator POST = %d, want 400 (reached handler)", recPost2.Code)
	}

	// 3. Revoke the only managed token -> falls back to ADR 0005 tokenless write-locked mode.
	if _, err := store.Revoke(opTok.Metadata.ID, false); err != nil {
		t.Fatalf("Revoke(): %v", err)
	}
	if server.AuthActive() {
		t.Fatal("AuthActive() = true after revoking all tokens")
	}
	if !server.WritesLocked() {
		t.Fatal("WritesLocked() = false after revoking all tokens")
	}
}

func TestMCPRequestPrincipalPropagation(t *testing.T) {
	dir := t.TempDir()
	store := domain.NewTokenStore(dir)
	opTok, err := store.Create(domain.CreateTokenInput{
		Name:    "ha-mcp",
		Role:    domain.AuthRoleOperator,
		Domains: []string{"docker", "vm"},
	})
	if err != nil {
		t.Fatalf("Create(): %v", err)
	}

	const legacyToken = "legacy-mcp-token-123456"
	const mcpSecret = "mcp_connect_secret_9876543210abcdef9876543210" // pragma: allowlist secret

	server := NewServer(&domain.Context{
		Config: domain.Config{
			Port:              8043,
			APIToken:          legacyToken,
			MCPConnectSecret:  mcpSecret,
			WebSocketDisabled: true,
		},
	})
	t.Cleanup(server.Stop)
	server.SetTokenStore(store)

	var gotPrincipal *domain.AuthPrincipal
	mcpHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenInfo := auth.TokenInfoFromContext(r.Context())
		if !HasMCPRequestCredential(tokenInfo) {
			t.Error("HasMCPRequestCredential() = false for authenticated MCP request")
		}
		gotPrincipal = MCPRequestPrincipal(tokenInfo)
		w.WriteHeader(http.StatusNoContent)
	})
	server.RegisterMCPRoutes(mcpHandler)
	server.RegisterMCPStatelessRoute(mcpHandler)

	t.Run("managed operator token propagates full principal", func(t *testing.T) {
		gotPrincipal = nil
		req := httptest.NewRequest(http.MethodPost, "/mcp-stateless", nil)
		req.Header.Set("Authorization", "Bearer "+opTok.Token)
		rr := httptest.NewRecorder()
		server.GetRouter().ServeHTTP(rr, req)

		if rr.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", rr.Code)
		}
		if gotPrincipal == nil || gotPrincipal.ID != opTok.Metadata.ID || gotPrincipal.Name != "ha-mcp" ||
			gotPrincipal.Role != domain.AuthRoleOperator || gotPrincipal.Legacy ||
			gotPrincipal.Source != domain.AuthSourceManagedToken || len(gotPrincipal.Domains) != 2 {
			t.Fatalf("unexpected MCP principal: %+v", gotPrincipal)
		}
	})

	t.Run("legacy API_TOKEN propagates legacy admin principal", func(t *testing.T) {
		gotPrincipal = nil
		req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		req.Header.Set("Authorization", "Bearer "+legacyToken)
		rr := httptest.NewRecorder()
		server.GetRouter().ServeHTTP(rr, req)

		if rr.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", rr.Code)
		}
		if gotPrincipal == nil || gotPrincipal.Role != domain.AuthRoleAdmin || !gotPrincipal.Legacy ||
			gotPrincipal.Source != domain.AuthSourceLegacyAPIToken {
			t.Fatalf("unexpected legacy MCP principal: %+v", gotPrincipal)
		}
	})

	t.Run("MCP_CONNECT_SECRET propagates connect-secret principal on /mcp/<secret>", func(t *testing.T) {
		gotPrincipal = nil
		req := httptest.NewRequest(http.MethodPost, "/mcp/"+mcpSecret, nil)
		rr := httptest.NewRecorder()
		server.GetRouter().ServeHTTP(rr, req)

		if rr.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", rr.Code)
		}
		if gotPrincipal == nil || gotPrincipal.Role != domain.AuthRoleAdmin || !gotPrincipal.Legacy ||
			gotPrincipal.Source != domain.AuthSourceMCPConnectSecret {
			t.Fatalf("unexpected connect-secret MCP principal: %+v", gotPrincipal)
		}
	})

	t.Run("forged TokenInfo cannot spoof MCPRequestPrincipal", func(t *testing.T) {
		forged := &auth.TokenInfo{Extra: map[string]any{
			"principal": &domain.AuthPrincipal{Role: domain.AuthRoleAdmin, Source: domain.AuthSourceLegacyAPIToken},
		}}
		if got := MCPRequestPrincipal(forged); got != nil {
			t.Errorf("MCPRequestPrincipal(forged) = %+v, want nil", got)
		}
	})
}

func TestRBACMiddlewareFailClosedAndDefenseInDepth(t *testing.T) {
	t.Run("unmapped route fails closed for non-admin and allows admin", func(t *testing.T) {
		h := rbacMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		opReq := withAuthPrincipal(
			httptest.NewRequest(http.MethodPost, "/api/v1/unmapped-future-route", nil),
			&domain.AuthPrincipal{ID: "tok_op", Role: domain.AuthRoleOperator, Source: domain.AuthSourceManagedToken},
		)
		opRec := httptest.NewRecorder()
		h.ServeHTTP(opRec, opReq)
		if opRec.Code != http.StatusForbidden {
			t.Errorf("unmapped route for operator = %d, want 403", opRec.Code)
		}

		adminReq := withAuthPrincipal(
			httptest.NewRequest(http.MethodPost, "/api/v1/unmapped-future-route", nil),
			&domain.AuthPrincipal{ID: "tok_admin", Role: domain.AuthRoleAdmin, Source: domain.AuthSourceManagedToken},
		)
		adminRec := httptest.NewRecorder()
		h.ServeHTTP(adminRec, adminReq)
		if adminRec.Code != http.StatusOK {
			t.Errorf("unmapped route for admin = %d, want 200", adminRec.Code)
		}
	})

	t.Run("MCP connect secret principal is rejected on REST routes", func(t *testing.T) {
		h := rbacMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		req := withAuthPrincipal(
			httptest.NewRequest(http.MethodGet, "/api/v1/system", nil),
			&domain.AuthPrincipal{Role: domain.AuthRoleAdmin, Legacy: true, Source: domain.AuthSourceMCPConnectSecret},
		)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("MCP connect secret on REST = %d, want 403", rec.Code)
		}
	})

	t.Run("REST request context propagates cloned AuthPrincipal", func(t *testing.T) {
		dir := t.TempDir()
		store := domain.NewTokenStore(dir)
		created, err := store.Create(domain.CreateTokenInput{
			Name:    "context-check",
			Role:    domain.AuthRoleOperator,
			Domains: []string{"docker"},
		})
		if err != nil {
			t.Fatalf("Create(): %v", err)
		}

		var captured *domain.AuthPrincipal
		h := authMiddlewareWithStore("", "", func() *domain.TokenStore { return store })(
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				captured = AuthPrincipalFromContext(r.Context())
				w.WriteHeader(http.StatusOK)
			}),
		)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/system", nil)
		req.Header.Set("Authorization", "Bearer "+created.Token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if captured == nil || captured.ID != created.Metadata.ID || captured.Role != domain.AuthRoleOperator || len(captured.Domains) != 1 || captured.Domains[0] != "docker" {
			t.Fatalf("unexpected REST principal: %+v", captured)
		}
	})
}
