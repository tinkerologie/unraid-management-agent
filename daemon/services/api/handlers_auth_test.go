package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

func newAuthTestServer(t *testing.T, cfg domain.Config, attachStore bool) (*Server, *domain.TokenStore, string) {
	t.Helper()
	if cfg.Port == 0 {
		cfg.Port = 8043
	}
	cfg.WebSocketDisabled = true

	dir := t.TempDir()
	store := domain.NewTokenStore(dir)
	if err := store.Load(); err != nil {
		t.Fatalf("store.Load(): %v", err)
	}

	server := NewServer(&domain.Context{Config: cfg})
	t.Cleanup(server.Stop)
	if attachStore {
		server.SetTokenStore(store)
	}
	return server, store, dir
}

func doAuthRequest(server *Server, method, path, bearer, body string) *httptest.ResponseRecorder {
	var req *http.Request
	if body != "" {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rr := httptest.NewRecorder()
	server.GetRouter().ServeHTTP(rr, req)
	return rr
}

func assertNoStoreHeaders(t *testing.T, rr *httptest.ResponseRecorder) {
	t.Helper()
	if got := rr.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want %q", got, "no-store")
	}
	if got := rr.Header().Get("Pragma"); got != "no-cache" {
		t.Errorf("Pragma = %q, want %q", got, "no-cache")
	}
}

func TestHandleAuthMe(t *testing.T) {
	const legacyToken = "legacy-admin-secret-token-123456"

	t.Run("unauthenticated when no auth configured returns 401 with WWW-Authenticate", func(t *testing.T) {
		server, _, _ := newAuthTestServer(t, domain.Config{}, true)
		rr := doAuthRequest(server, http.MethodGet, "/api/v1/auth/me", "", "")
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401 (body=%s)", rr.Code, rr.Body.String())
		}
		if rr.Header().Get("WWW-Authenticate") == "" {
			t.Error("expected WWW-Authenticate header on 401")
		}
		assertNoStoreHeaders(t, rr)
	})

	t.Run("legacy and managed tokens return expected principals", func(t *testing.T) {
		server, store, _ := newAuthTestServer(t, domain.Config{APIToken: legacyToken}, true)

		roTok, err := store.Create(domain.CreateTokenInput{Name: "grafana", Role: domain.AuthRoleReadOnly})
		if err != nil {
			t.Fatalf("Create(read_only): %v", err)
		}
		opTok, err := store.Create(domain.CreateTokenInput{
			Name:    "home-assistant",
			Role:    domain.AuthRoleOperator,
			Domains: []string{"vm", "docker"},
		})
		if err != nil {
			t.Fatalf("Create(operator): %v", err)
		}
		adminTok, err := store.Create(domain.CreateTokenInput{Name: "ops-admin", Role: domain.AuthRoleAdmin})
		if err != nil {
			t.Fatalf("Create(admin): %v", err)
		}

		// Legacy API_TOKEN
		rrLegacy := doAuthRequest(server, http.MethodGet, "/api/v1/auth/me", legacyToken, "")
		if rrLegacy.Code != http.StatusOK {
			t.Fatalf("legacy status = %d, want 200 (body=%s)", rrLegacy.Code, rrLegacy.Body.String())
		}
		assertNoStoreHeaders(t, rrLegacy)
		var legacyResp dto.AuthMeResponse
		if err := json.Unmarshal(rrLegacy.Body.Bytes(), &legacyResp); err != nil {
			t.Fatalf("unmarshal legacy response: %v", err)
		}
		if legacyResp.ID != "" || legacyResp.Name != "" || legacyResp.Role != "admin" || len(legacyResp.Domains) != 0 || !legacyResp.Legacy {
			t.Errorf("unexpected legacy /auth/me response: %+v", legacyResp)
		}

		// Managed read_only
		rrRO := doAuthRequest(server, http.MethodGet, "/api/v1/auth/me", roTok.Token, "")
		if rrRO.Code != http.StatusOK {
			t.Fatalf("read_only status = %d, want 200", rrRO.Code)
		}
		assertNoStoreHeaders(t, rrRO)
		var roResp dto.AuthMeResponse
		if err := json.Unmarshal(rrRO.Body.Bytes(), &roResp); err != nil {
			t.Fatalf("unmarshal read_only response: %v", err)
		}
		if roResp.ID != roTok.Metadata.ID || roResp.Name != "grafana" || roResp.Role != "read_only" || roResp.Legacy || len(roResp.Domains) != 0 {
			t.Errorf("unexpected read_only /auth/me response: %+v", roResp)
		}

		// Managed scoped operator
		rrOp := doAuthRequest(server, http.MethodGet, "/api/v1/auth/me", opTok.Token, "")
		if rrOp.Code != http.StatusOK {
			t.Fatalf("operator status = %d, want 200", rrOp.Code)
		}
		assertNoStoreHeaders(t, rrOp)
		var opResp dto.AuthMeResponse
		if err := json.Unmarshal(rrOp.Body.Bytes(), &opResp); err != nil {
			t.Fatalf("unmarshal operator response: %v", err)
		}
		if opResp.ID != opTok.Metadata.ID || opResp.Name != "home-assistant" || opResp.Role != "operator" || opResp.Legacy || !slices.Equal(opResp.Domains, []string{"docker", "vm"}) {
			t.Errorf("unexpected operator /auth/me response: %+v", opResp)
		}

		// Managed admin
		rrAdmin := doAuthRequest(server, http.MethodGet, "/api/v1/auth/me", adminTok.Token, "")
		if rrAdmin.Code != http.StatusOK {
			t.Fatalf("admin status = %d, want 200", rrAdmin.Code)
		}
		assertNoStoreHeaders(t, rrAdmin)
		var adminResp dto.AuthMeResponse
		if err := json.Unmarshal(rrAdmin.Body.Bytes(), &adminResp); err != nil {
			t.Fatalf("unmarshal admin response: %v", err)
		}
		if adminResp.ID != adminTok.Metadata.ID || adminResp.Name != "ops-admin" || adminResp.Role != "admin" || adminResp.Legacy {
			t.Errorf("unexpected admin /auth/me response: %+v", adminResp)
		}

		// Missing / invalid bearer when auth active -> 401
		rrMissing := doAuthRequest(server, http.MethodGet, "/api/v1/auth/me", "", "")
		if rrMissing.Code != http.StatusUnauthorized {
			t.Errorf("missing bearer status = %d, want 401", rrMissing.Code)
		}
		if rrMissing.Header().Get("WWW-Authenticate") == "" {
			t.Error("expected WWW-Authenticate header on missing bearer 401")
		}
	})
}

func TestHandleAuthTokensList(t *testing.T) {
	const legacyToken = "legacy-admin-list-token-123456"

	t.Run("unauthenticated when tokenless returns 403", func(t *testing.T) {
		server, _, _ := newAuthTestServer(t, domain.Config{}, true)
		rr := doAuthRequest(server, http.MethodGet, "/api/v1/auth/tokens", "", "")
		if rr.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (body=%s)", rr.Code, rr.Body.String())
		}
		assertNoStoreHeaders(t, rr)
	})

	t.Run("returns 503 when token store is nil", func(t *testing.T) {
		server, _, _ := newAuthTestServer(t, domain.Config{APIToken: legacyToken}, false)
		rr := doAuthRequest(server, http.MethodGet, "/api/v1/auth/tokens", legacyToken, "")
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503 (body=%s)", rr.Code, rr.Body.String())
		}
		assertNoStoreHeaders(t, rr)
	})

	t.Run("admin lists metadata without hashes or plaintext and non-admin is rejected", func(t *testing.T) {
		server, store, dir := newAuthTestServer(t, domain.Config{APIToken: legacyToken}, true)

		// Empty list encodes [] (not null) and legacy_api_token_configured=true.
		rrEmpty := doAuthRequest(server, http.MethodGet, "/api/v1/auth/tokens", legacyToken, "")
		if rrEmpty.Code != http.StatusOK {
			t.Fatalf("empty list status = %d, want 200 (body=%s)", rrEmpty.Code, rrEmpty.Body.String())
		}
		assertNoStoreHeaders(t, rrEmpty)
		if !strings.Contains(rrEmpty.Body.String(), `"tokens":[]`) {
			t.Errorf("expected empty JSON array for tokens, got: %s", rrEmpty.Body.String())
		}
		var emptyResp dto.TokenListResponse
		if err := json.Unmarshal(rrEmpty.Body.Bytes(), &emptyResp); err != nil {
			t.Fatalf("unmarshal empty list: %v", err)
		}
		if !emptyResp.LegacyAPITokenConfigured {
			t.Error("expected legacy_api_token_configured = true")
		}

		roTok, err := store.Create(domain.CreateTokenInput{Name: "grafana", Role: domain.AuthRoleReadOnly})
		if err != nil {
			t.Fatalf("Create(read_only): %v", err)
		}
		opTok, err := store.Create(domain.CreateTokenInput{
			Name:    "ha",
			Role:    domain.AuthRoleOperator,
			Domains: []string{"docker"},
		})
		if err != nil {
			t.Fatalf("Create(operator): %v", err)
		}
		adminTok, err := store.Create(domain.CreateTokenInput{Name: "ops-admin", Role: domain.AuthRoleAdmin})
		if err != nil {
			t.Fatalf("Create(admin): %v", err)
		}

		// Non-admin tokens -> 403
		for _, tc := range []struct {
			name  string
			token string
		}{
			{"read_only", roTok.Token},
			{"operator", opTok.Token},
		} {
			rr := doAuthRequest(server, http.MethodGet, "/api/v1/auth/tokens", tc.token, "")
			if rr.Code != http.StatusForbidden {
				t.Errorf("%s GET /auth/tokens status = %d, want 403", tc.name, rr.Code)
			}
			assertNoStoreHeaders(t, rr)
		}

		// Missing/bad bearer when auth active -> 401
		rrUnauth := doAuthRequest(server, http.MethodGet, "/api/v1/auth/tokens", "", "")
		if rrUnauth.Code != http.StatusUnauthorized {
			t.Errorf("unauthenticated GET /auth/tokens status = %d, want 401", rrUnauth.Code)
		}

		// Admin managed token -> 200 and zero secrets/hashes in body
		rrList := doAuthRequest(server, http.MethodGet, "/api/v1/auth/tokens", adminTok.Token, "")
		if rrList.Code != http.StatusOK {
			t.Fatalf("admin list status = %d, want 200", rrList.Code)
		}
		assertNoStoreHeaders(t, rrList)

		rawBody := rrList.Body.String()
		for _, created := range []*domain.CreatedToken{roTok, opTok, adminTok} {
			sum := sha256.Sum256([]byte(created.Token))
			hashHex := hex.EncodeToString(sum[:])
			if strings.Contains(rawBody, created.Token) {
				t.Errorf("GET /auth/tokens leaked plaintext token for %s", created.Metadata.Name)
			}
			if strings.Contains(rawBody, hashHex) {
				t.Errorf("GET /auth/tokens leaked SHA-256 hash for %s", created.Metadata.Name)
			}
		}
		if strings.Contains(rawBody, "hash_sha256") {
			t.Error("GET /auth/tokens response contains hash_sha256 field")
		}

		// Confirm tokens.json on disk actually has hashes (non-vacuous check)
		diskBytes, err := os.ReadFile(filepath.Join(dir, domain.AuthTokensConfigFile))
		if err != nil {
			t.Fatalf("read tokens.json: %v", err)
		}
		if !strings.Contains(string(diskBytes), "hash_sha256") {
			t.Fatal("expected tokens.json to contain hash_sha256")
		}

		var listResp dto.TokenListResponse
		if err := json.Unmarshal(rrList.Body.Bytes(), &listResp); err != nil {
			t.Fatalf("unmarshal list: %v", err)
		}
		if len(listResp.Tokens) != 3 {
			t.Fatalf("len(tokens) = %d, want 3", len(listResp.Tokens))
		}
	})

	t.Run("legacy_api_token_configured is false when only managed tokens exist", func(t *testing.T) {
		server, store, _ := newAuthTestServer(t, domain.Config{}, true)
		adminTok, err := store.Create(domain.CreateTokenInput{Name: "primary-admin", Role: domain.AuthRoleAdmin})
		if err != nil {
			t.Fatalf("Create(admin): %v", err)
		}
		rr := doAuthRequest(server, http.MethodGet, "/api/v1/auth/tokens", adminTok.Token, "")
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rr.Code)
		}
		var listResp dto.TokenListResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &listResp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if listResp.LegacyAPITokenConfigured {
			t.Error("legacy_api_token_configured = true, want false")
		}
	})
}

func TestHandleAuthTokenCreate(t *testing.T) {
	const legacyToken = "legacy-admin-create-token-123456"

	t.Run("unauthenticated when tokenless returns 403 even with AllowUnauthenticatedWrites", func(t *testing.T) {
		for _, allowWrites := range []bool{false, true} {
			server, _, _ := newAuthTestServer(t, domain.Config{AllowUnauthenticatedWrites: allowWrites}, true)
			rr := doAuthRequest(server, http.MethodPost, "/api/v1/auth/tokens", "", `{"name":"test","role":"read_only"}`)
			if rr.Code != http.StatusForbidden {
				t.Errorf("AllowUnauthenticatedWrites=%v status = %d, want 403 (body=%s)", allowWrites, rr.Code, rr.Body.String())
			}
		}
	})

	t.Run("returns 503 when token store is nil", func(t *testing.T) {
		server, _, _ := newAuthTestServer(t, domain.Config{APIToken: legacyToken}, false)
		rr := doAuthRequest(server, http.MethodPost, "/api/v1/auth/tokens", legacyToken, `{"name":"test","role":"read_only"}`)
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rr.Code)
		}
		assertNoStoreHeaders(t, rr)
	})

	t.Run("admin creates token and receives plaintext once with 201", func(t *testing.T) {
		server, _, _ := newAuthTestServer(t, domain.Config{APIToken: legacyToken}, true)
		future := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
		payload, err := json.Marshal(dto.CreateTokenRequest{
			Name:      "home-assistant",
			Role:      "operator",
			Domains:   []string{"vm", "docker", "docker"},
			ExpiresAt: &future,
		})
		if err != nil {
			t.Fatal(err)
		}

		rr := doAuthRequest(server, http.MethodPost, "/api/v1/auth/tokens", legacyToken, string(payload))
		if rr.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201 (body=%s)", rr.Code, rr.Body.String())
		}
		assertNoStoreHeaders(t, rr)

		var created dto.CreateTokenResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
			t.Fatalf("unmarshal 201 response: %v", err)
		}
		if !strings.HasPrefix(created.Token, domain.TokenPrefix) || len(created.Token) < 40 {
			t.Errorf("unexpected plaintext token format: %q", created.Token)
		}
		if !strings.HasPrefix(created.ID, "tok_") {
			t.Errorf("unexpected token ID: %q", created.ID)
		}
		if created.Name != "home-assistant" || created.Role != "operator" || created.Revoked {
			t.Errorf("unexpected created metadata: %+v", created.TokenInfo)
		}
		if created.Prefix != created.Token[:12] {
			t.Errorf("prefix = %q, want %q", created.Prefix, created.Token[:12])
		}
		if !slices.Equal(created.Domains, []string{"docker", "vm"}) {
			t.Errorf("domains = %v, want [docker vm]", created.Domains)
		}
		if created.ExpiresAt == nil || !created.ExpiresAt.Equal(future) {
			t.Errorf("expires_at = %v, want %v", created.ExpiresAt, future)
		}

		// Non-admin created token cannot mint tokens -> 403
		rrOp := doAuthRequest(server, http.MethodPost, "/api/v1/auth/tokens", created.Token, `{"name":"escalate","role":"admin"}`)
		if rrOp.Code != http.StatusForbidden {
			t.Errorf("operator POST /auth/tokens status = %d, want 403", rrOp.Code)
		}
	})

	t.Run("validation errors return 400", func(t *testing.T) {
		server, store, _ := newAuthTestServer(t, domain.Config{APIToken: legacyToken}, true)
		if _, err := store.Create(domain.CreateTokenInput{Name: "Existing-Name", Role: domain.AuthRoleReadOnly}); err != nil {
			t.Fatal(err)
		}

		past := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
		longName := strings.Repeat("a", 129)

		cases := []struct {
			name string
			body string
		}{
			{"invalid json", `{not-json`},
			{"unknown field", `{"name":"ok","role":"read_only","extra":"nope"}`},
			{"trailing json object", `{"name":"ok","role":"read_only"}{"name":"two"}`},
			{"empty body", ``},
			{"empty name", `{"name":"   ","role":"read_only"}`},
			{"control char in name", "{\"name\":\"bad\\nname\",\"role\":\"read_only\"}"},
			{"name too long", `{"name":"` + longName + `","role":"read_only"}`},
			{"duplicate active name case-insensitive", `{"name":"existing-name","role":"read_only"}`},
			{"invalid role", `{"name":"r1","role":"superuser"}`},
			{"domains on read_only", `{"name":"r2","role":"read_only","domains":["docker"]}`},
			{"domains on admin", `{"name":"r3","role":"admin","domains":["docker"]}`},
			{"unknown operator domain", `{"name":"r4","role":"operator","domains":["docker","unknown_domain"]}`},
			{"past expires_at", `{"name":"r5","role":"read_only","expires_at":"` + past + `"}`},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rr := doAuthRequest(server, http.MethodPost, "/api/v1/auth/tokens", legacyToken, tc.body)
				if rr.Code != http.StatusBadRequest {
					t.Errorf("%s: status = %d, want 400 (body=%s)", tc.name, rr.Code, rr.Body.String())
				}
				assertNoStoreHeaders(t, rr)
			})
		}
	})

	t.Run("expired token name can be reused while active token name is rejected", func(t *testing.T) {
		server, _, _ := newAuthTestServer(t, domain.Config{APIToken: legacyToken}, true)

		exp := time.Now().UTC().Add(120 * time.Millisecond)
		payload, err := json.Marshal(dto.CreateTokenRequest{
			Name:      "expiring-reusable",
			Role:      "read_only",
			ExpiresAt: &exp,
		})
		if err != nil {
			t.Fatal(err)
		}

		rrFirst := doAuthRequest(server, http.MethodPost, "/api/v1/auth/tokens", legacyToken, string(payload))
		if rrFirst.Code != http.StatusCreated {
			t.Fatalf("first create status = %d, want 201 (body=%s)", rrFirst.Code, rrFirst.Body.String())
		}

		// Active duplicate is rejected with 400.
		rrDupActive := doAuthRequest(server, http.MethodPost, "/api/v1/auth/tokens", legacyToken, `{"name":"Expiring-Reusable","role":"read_only"}`)
		if rrDupActive.Code != http.StatusBadRequest {
			t.Fatalf("duplicate while active status = %d, want 400 (body=%s)", rrDupActive.Code, rrDupActive.Body.String())
		}

		time.Sleep(180 * time.Millisecond)

		// After expiry, name reuse succeeds with 201.
		rrReuse := doAuthRequest(server, http.MethodPost, "/api/v1/auth/tokens", legacyToken, `{"name":"Expiring-Reusable","role":"read_only"}`)
		if rrReuse.Code != http.StatusCreated {
			t.Fatalf("reuse after expiry status = %d, want 201 (body=%s)", rrReuse.Code, rrReuse.Body.String())
		}
		assertNoStoreHeaders(t, rrReuse)

		// Active replacement blocks subsequent duplicate with 400.
		rrDupAgain := doAuthRequest(server, http.MethodPost, "/api/v1/auth/tokens", legacyToken, `{"name":"expiring-reusable","role":"read_only"}`)
		if rrDupAgain.Code != http.StatusBadRequest {
			t.Fatalf("duplicate while replacement active status = %d, want 400 (body=%s)", rrDupAgain.Code, rrDupAgain.Body.String())
		}
	})
}

func TestHandleAuthTokenRevoke(t *testing.T) {
	const legacyToken = "legacy-admin-revoke-token-123456"

	t.Run("unauthenticated when tokenless returns 403 even with AllowUnauthenticatedWrites", func(t *testing.T) {
		for _, allowWrites := range []bool{false, true} {
			server, _, _ := newAuthTestServer(t, domain.Config{AllowUnauthenticatedWrites: allowWrites}, true)
			rr := doAuthRequest(server, http.MethodDelete, "/api/v1/auth/tokens/tok_0123456789abcdef", "", "")
			if rr.Code != http.StatusForbidden {
				t.Errorf("AllowUnauthenticatedWrites=%v status = %d, want 403 (body=%s)", allowWrites, rr.Code, rr.Body.String())
			}
		}
	})

	t.Run("returns 503 when token store is nil", func(t *testing.T) {
		server, _, _ := newAuthTestServer(t, domain.Config{APIToken: legacyToken}, false)
		rr := doAuthRequest(server, http.MethodDelete, "/api/v1/auth/tokens/tok_0123456789abcdef", legacyToken, "")
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", rr.Code)
		}
		assertNoStoreHeaders(t, rr)
	})

	t.Run("invalid id returns 400 and unknown id returns 404", func(t *testing.T) {
		server, _, _ := newAuthTestServer(t, domain.Config{APIToken: legacyToken}, true)

		for _, badID := range []string{
			"bad%20id",
			"tok..bad",
			strings.Repeat("a", 65),
		} {
			rr := doAuthRequest(server, http.MethodDelete, "/api/v1/auth/tokens/"+badID, legacyToken, "")
			if rr.Code != http.StatusBadRequest {
				t.Errorf("id=%q status = %d, want 400 (body=%s)", badID, rr.Code, rr.Body.String())
			}
			assertNoStoreHeaders(t, rr)
		}

		for _, unknownID := range []string{"tok_0000000000000000", "does-not-exist"} {
			rr := doAuthRequest(server, http.MethodDelete, "/api/v1/auth/tokens/"+unknownID, legacyToken, "")
			if rr.Code != http.StatusNotFound {
				t.Errorf("id=%q status = %d, want 404 (body=%s)", unknownID, rr.Code, rr.Body.String())
			}
			assertNoStoreHeaders(t, rr)
		}
	})

	t.Run("non-admin tokens receive 403 and unauthenticated when active receives 401", func(t *testing.T) {
		server, store, _ := newAuthTestServer(t, domain.Config{APIToken: legacyToken}, true)
		roTok, err := store.Create(domain.CreateTokenInput{Name: "ro", Role: domain.AuthRoleReadOnly})
		if err != nil {
			t.Fatal(err)
		}
		opTok, err := store.Create(domain.CreateTokenInput{Name: "op", Role: domain.AuthRoleOperator})
		if err != nil {
			t.Fatal(err)
		}

		for _, tok := range []string{roTok.Token, opTok.Token} {
			rr := doAuthRequest(server, http.MethodDelete, "/api/v1/auth/tokens/"+roTok.Metadata.ID, tok, "")
			if rr.Code != http.StatusForbidden {
				t.Errorf("non-admin DELETE status = %d, want 403", rr.Code)
			}
			assertNoStoreHeaders(t, rr)
		}

		rrUnauth := doAuthRequest(server, http.MethodDelete, "/api/v1/auth/tokens/"+roTok.Metadata.ID, "", "")
		if rrUnauth.Code != http.StatusUnauthorized {
			t.Errorf("unauthenticated DELETE status = %d, want 401", rrUnauth.Code)
		}
	})

	t.Run("lockout guard returns 409 for last active non-expired admin without legacy API_TOKEN", func(t *testing.T) {
		server, store, _ := newAuthTestServer(t, domain.Config{}, true)

		adminOnly, err := store.Create(domain.CreateTokenInput{Name: "sole-admin", Role: domain.AuthRoleAdmin})
		if err != nil {
			t.Fatal(err)
		}
		// Add a second admin token that quickly expires so we prove expired admins do not count.
		shortExp := time.Now().UTC().Add(80 * time.Millisecond)
		if _, err := store.Create(domain.CreateTokenInput{
			Name:      "expiring-admin",
			Role:      domain.AuthRoleAdmin,
			ExpiresAt: &shortExp,
		}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(120 * time.Millisecond)

		rr := doAuthRequest(server, http.MethodDelete, "/api/v1/auth/tokens/"+adminOnly.Metadata.ID, adminOnly.Token, "")
		if rr.Code != http.StatusConflict {
			t.Fatalf("last admin revoke status = %d, want 409 (body=%s)", rr.Code, rr.Body.String())
		}
		assertNoStoreHeaders(t, rr)

		// Add a second active admin -> now revoking the first succeeds with 200.
		admin2, err := store.Create(domain.CreateTokenInput{Name: "backup-admin", Role: domain.AuthRoleAdmin})
		if err != nil {
			t.Fatal(err)
		}
		rrOK := doAuthRequest(server, http.MethodDelete, "/api/v1/auth/tokens/"+adminOnly.Metadata.ID, admin2.Token, "")
		if rrOK.Code != http.StatusOK {
			t.Fatalf("revoke with backup admin status = %d, want 200 (body=%s)", rrOK.Code, rrOK.Body.String())
		}
		assertNoStoreHeaders(t, rrOK)

		var revokeResp dto.RevokeTokenResponse
		if err := json.Unmarshal(rrOK.Body.Bytes(), &revokeResp); err != nil {
			t.Fatalf("unmarshal revoke response: %v", err)
		}
		if !revokeResp.Success || !revokeResp.Token.Revoked || revokeResp.Token.ID != adminOnly.Metadata.ID {
			t.Errorf("unexpected revoke response: %+v", revokeResp)
		}

		// Idempotent re-revoke of already-revoked token returns 200.
		rrAgain := doAuthRequest(server, http.MethodDelete, "/api/v1/auth/tokens/"+adminOnly.Metadata.ID, admin2.Token, "")
		if rrAgain.Code != http.StatusOK {
			t.Errorf("idempotent re-revoke status = %d, want 200", rrAgain.Code)
		}

		// Revoking the remaining backup admin is now blocked with 409.
		rrLast := doAuthRequest(server, http.MethodDelete, "/api/v1/auth/tokens/"+admin2.Metadata.ID, admin2.Token, "")
		if rrLast.Code != http.StatusConflict {
			t.Errorf("remaining admin revoke status = %d, want 409", rrLast.Code)
		}
	})

	t.Run("revoking sole managed admin succeeds when legacy API_TOKEN is configured", func(t *testing.T) {
		server, store, _ := newAuthTestServer(t, domain.Config{APIToken: legacyToken}, true)
		adminTok, err := store.Create(domain.CreateTokenInput{Name: "managed-admin", Role: domain.AuthRoleAdmin})
		if err != nil {
			t.Fatal(err)
		}

		rr := doAuthRequest(server, http.MethodDelete, "/api/v1/auth/tokens/"+adminTok.Metadata.ID, legacyToken, "")
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
		}
		assertNoStoreHeaders(t, rr)
	})
}

func TestHandleAuthTokenRevokeConcurrentLastAdmin(t *testing.T) {
	server, store, _ := newAuthTestServer(t, domain.Config{}, true)

	adminA, err := store.Create(domain.CreateTokenInput{Name: "admin-a", Role: domain.AuthRoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	adminB, err := store.Create(domain.CreateTokenInput{Name: "admin-b", Role: domain.AuthRoleAdmin})
	if err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	codes := make([]int, 2)
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		<-start
		rr := doAuthRequest(server, http.MethodDelete, "/api/v1/auth/tokens/"+adminA.Metadata.ID, adminB.Token, "")
		codes[0] = rr.Code
	}()
	go func() {
		defer wg.Done()
		<-start
		rr := doAuthRequest(server, http.MethodDelete, "/api/v1/auth/tokens/"+adminB.Metadata.ID, adminA.Token, "")
		codes[1] = rr.Code
	}()

	close(start)
	wg.Wait()

	slices.Sort(codes)
	if !slices.Equal(codes, []int{http.StatusOK, http.StatusConflict}) {
		t.Fatalf("concurrent last-admin revoke status codes = %v, want [200 409]", codes)
	}
	if got := store.ActiveAdminCount(); got != 1 {
		t.Fatalf("ActiveAdminCount() = %d, want 1", got)
	}
}

func TestAuthTokenFullLifecycleAndExpiry(t *testing.T) {
	const legacyToken = "legacy-admin-lifecycle-token-123456"

	t.Run("create -> authenticate -> auth/me -> list -> revoke -> 401 -> reload", func(t *testing.T) {
		server, _, dir := newAuthTestServer(t, domain.Config{APIToken: legacyToken}, true)

		// 1. Create scoped operator token
		rrCreate := doAuthRequest(
			server,
			http.MethodPost,
			"/api/v1/auth/tokens",
			legacyToken,
			`{"name":"ha-lifecycle","role":"operator","domains":["notifications"]}`,
		)
		if rrCreate.Code != http.StatusCreated {
			t.Fatalf("create status = %d, want 201 (body=%s)", rrCreate.Code, rrCreate.Body.String())
		}
		var created dto.CreateTokenResponse
		if err := json.Unmarshal(rrCreate.Body.Bytes(), &created); err != nil {
			t.Fatalf("unmarshal created: %v", err)
		}

		// 2. Authenticate on /auth/me
		rrMe := doAuthRequest(server, http.MethodGet, "/api/v1/auth/me", created.Token, "")
		if rrMe.Code != http.StatusOK {
			t.Fatalf("/auth/me status = %d, want 200 (body=%s)", rrMe.Code, rrMe.Body.String())
		}
		var me dto.AuthMeResponse
		if err := json.Unmarshal(rrMe.Body.Bytes(), &me); err != nil {
			t.Fatalf("unmarshal me: %v", err)
		}
		if me.ID != created.ID || me.Name != "ha-lifecycle" || me.Role != "operator" || !slices.Equal(me.Domains, []string{"notifications"}) || me.Legacy {
			t.Fatalf("unexpected /auth/me: %+v", me)
		}

		// 3. Verify RBAC scope enforcement for newly minted token
		rrAllowed := doAuthRequest(server, http.MethodPost, "/api/v1/notifications", created.Token, "")
		if rrAllowed.Code == http.StatusUnauthorized || rrAllowed.Code == http.StatusForbidden {
			t.Errorf("scoped operator POST /notifications = %d, want allowed past RBAC", rrAllowed.Code)
		}
		rrDenied := doAuthRequest(server, http.MethodPost, "/api/v1/docker/abc123/start", created.Token, "")
		if rrDenied.Code != http.StatusForbidden {
			t.Errorf("scoped operator POST /docker/abc123/start = %d, want 403", rrDenied.Code)
		}

		// 4. List shows last_used_at populated and never leaks plaintext/hash
		rrList := doAuthRequest(server, http.MethodGet, "/api/v1/auth/tokens", legacyToken, "")
		if rrList.Code != http.StatusOK {
			t.Fatalf("list status = %d, want 200", rrList.Code)
		}
		var list dto.TokenListResponse
		if err := json.Unmarshal(rrList.Body.Bytes(), &list); err != nil {
			t.Fatalf("unmarshal list: %v", err)
		}
		if len(list.Tokens) != 1 || list.Tokens[0].LastUsedAt == nil || list.Tokens[0].Revoked {
			t.Fatalf("unexpected listed token: %+v", list.Tokens)
		}

		// 5. Revoke token
		rrRevoke := doAuthRequest(server, http.MethodDelete, "/api/v1/auth/tokens/"+created.ID, legacyToken, "")
		if rrRevoke.Code != http.StatusOK {
			t.Fatalf("revoke status = %d, want 200 (body=%s)", rrRevoke.Code, rrRevoke.Body.String())
		}

		// 6. Revoked token now returns 401
		rrAfter := doAuthRequest(server, http.MethodGet, "/api/v1/auth/me", created.Token, "")
		if rrAfter.Code != http.StatusUnauthorized {
			t.Fatalf("revoked token /auth/me status = %d, want 401", rrAfter.Code)
		}

		// 7. Reload fresh TokenStore from temp dir -> revocation persists
		reloaded := domain.NewTokenStore(dir)
		if err := reloaded.Load(); err != nil {
			t.Fatalf("reloaded.Load(): %v", err)
		}
		if _, ok := reloaded.Authenticate(created.Token); ok {
			t.Fatal("revoked token authenticated after store reload")
		}
	})

	t.Run("expired token transitions from 200 to 401", func(t *testing.T) {
		server, _, _ := newAuthTestServer(t, domain.Config{APIToken: legacyToken}, true)
		exp := time.Now().UTC().Add(180 * time.Millisecond)
		payload, err := json.Marshal(dto.CreateTokenRequest{
			Name:      "short-lived",
			Role:      "read_only",
			ExpiresAt: &exp,
		})
		if err != nil {
			t.Fatal(err)
		}

		rrCreate := doAuthRequest(server, http.MethodPost, "/api/v1/auth/tokens", legacyToken, string(payload))
		if rrCreate.Code != http.StatusCreated {
			t.Fatalf("create status = %d, want 201 (body=%s)", rrCreate.Code, rrCreate.Body.String())
		}
		var created dto.CreateTokenResponse
		if err := json.Unmarshal(rrCreate.Body.Bytes(), &created); err != nil {
			t.Fatal(err)
		}

		rrBefore := doAuthRequest(server, http.MethodGet, "/api/v1/auth/me", created.Token, "")
		if rrBefore.Code != http.StatusOK {
			t.Fatalf("before expiry status = %d, want 200", rrBefore.Code)
		}

		time.Sleep(250 * time.Millisecond)

		rrAfter := doAuthRequest(server, http.MethodGet, "/api/v1/auth/me", created.Token, "")
		if rrAfter.Code != http.StatusUnauthorized {
			t.Fatalf("after expiry status = %d, want 401", rrAfter.Code)
		}
	})
}

func TestAuthHTTPLogsRedactTokensAndHashes(t *testing.T) {
	const legacyToken = "legacy-secret-log-check-token-123456"

	var logBuf bytes.Buffer
	origWriter := log.Writer()
	origLevel := logger.GetLevel()
	log.SetOutput(&logBuf)
	logger.SetLevel(logger.LevelDebug)
	t.Cleanup(func() {
		logger.SetLevel(origLevel)
		log.SetOutput(origWriter)
	})

	server, _, dir := newAuthTestServer(t, domain.Config{APIToken: legacyToken}, true)

	// Create, authenticate, list, attempt mistaken token-in-path request, and revoke.
	rrCreate := doAuthRequest(
		server,
		http.MethodPost,
		"/api/v1/auth/tokens",
		legacyToken,
		`{"name":"log-audit","role":"read_only"}`,
	)
	if rrCreate.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201", rrCreate.Code)
	}
	var created dto.CreateTokenResponse
	if err := json.Unmarshal(rrCreate.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	_ = doAuthRequest(server, http.MethodGet, "/api/v1/auth/me", created.Token, "")
	_ = doAuthRequest(server, http.MethodGet, "/api/v1/auth/tokens", created.Token, "")                 // 403 logged at debug
	_ = doAuthRequest(server, http.MethodDelete, "/api/v1/auth/tokens/"+created.Token, legacyToken, "") // mistaken secret in path
	_ = doAuthRequest(server, http.MethodDelete, "/api/v1/auth/tokens/"+created.ID, legacyToken, "")
	_ = doAuthRequest(server, http.MethodGet, "/api/v1/auth/me", created.Token, "") // 401 logged at debug

	sum := sha256.Sum256([]byte(created.Token))
	hashHex := hex.EncodeToString(sum[:])

	// Also verify tokens.json actually persisted the hash so the check is non-vacuous.
	diskBytes, err := os.ReadFile(filepath.Join(dir, domain.AuthTokensConfigFile))
	if err != nil {
		t.Fatalf("read tokens.json: %v", err)
	}
	if !strings.Contains(string(diskBytes), hashHex) {
		t.Fatal("expected tokens.json to contain token SHA-256 hash")
	}

	captured := logBuf.String()
	if captured == "" {
		t.Fatal("expected debug HTTP logs to be captured")
	}
	if strings.Contains(captured, created.Token) {
		t.Errorf("HTTP logs leaked plaintext managed token: %s", captured)
	}
	if strings.Contains(captured, legacyToken) {
		t.Errorf("HTTP logs leaked legacy API_TOKEN: %s", captured)
	}
	if strings.Contains(captured, hashHex) {
		t.Errorf("HTTP logs leaked SHA-256 token hash: %s", captured)
	}
}

func TestAuthMiddlewareRejectedResponsesHaveNoStoreHeaders(t *testing.T) {
	const legacyToken = "legacy-admin-header-check-token-123456"

	t.Run("middleware 401 on /api/v1/auth/* sets Cache-Control no-store and Pragma no-cache", func(t *testing.T) {
		server, _, _ := newAuthTestServer(t, domain.Config{APIToken: legacyToken}, true)

		cases := []struct {
			method string
			path   string
			bearer string
			body   string
		}{
			{http.MethodGet, "/api/v1/auth/me", "", ""},
			{http.MethodGet, "/api/v1/auth/me", "uma_invalid", ""},
			{http.MethodGet, "/api/v1/auth/tokens", "", ""},
			{http.MethodPost, "/api/v1/auth/tokens", "uma_invalid", `{"name":"x","role":"read_only"}`},
			{http.MethodDelete, "/api/v1/auth/tokens/tok_0123456789abcdef", "", ""}, // pragma: allowlist secret
		}

		for _, tc := range cases {
			rr := doAuthRequest(server, tc.method, tc.path, tc.bearer, tc.body)
			if rr.Code != http.StatusUnauthorized {
				t.Errorf("%s %s status = %d, want 401", tc.method, tc.path, rr.Code)
			}
			if got := rr.Header().Get("WWW-Authenticate"); got != authWWWAuthenticateHeader {
				t.Errorf("%s %s WWW-Authenticate = %q, want %q", tc.method, tc.path, got, authWWWAuthenticateHeader)
			}
			assertNoStoreHeaders(t, rr)
		}
	})

	t.Run("writeLockMiddlewareDynamic 403 on /api/v1/auth/* sets Cache-Control no-store and Pragma no-cache", func(t *testing.T) {
		server, _, _ := newAuthTestServer(t, domain.Config{AllowUnauthenticatedWrites: false}, true)

		for _, tc := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodPost, "/api/v1/auth/tokens", `{"name":"x","role":"read_only"}`},
			{http.MethodDelete, "/api/v1/auth/tokens/tok_0123456789abcdef", ""}, // pragma: allowlist secret
		} {
			rr := doAuthRequest(server, tc.method, tc.path, "", tc.body)
			if rr.Code != http.StatusForbidden {
				t.Errorf("%s %s status = %d, want 403", tc.method, tc.path, rr.Code)
			}
			assertNoStoreHeaders(t, rr)
		}
	})

	t.Run("rbacMiddleware 403 for MCP connect secret sets Cache-Control no-store and Pragma no-cache", func(t *testing.T) {
		handler := rbacMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/tokens", nil)
		req = withAuthPrincipal(req, &domain.AuthPrincipal{
			Role:   domain.AuthRoleAdmin,
			Legacy: true,
			Source: domain.AuthSourceMCPConnectSecret,
		})
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rr.Code)
		}
		assertNoStoreHeaders(t, rr)
	})
}

func TestWriteLockMiddlewareSkipsLockCheckForSafeMethodsAndMCP(t *testing.T) {
	calls := 0
	mw := writeLockMiddlewareDynamic(func() bool {
		calls++
		return true
	})
	handler := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/system"},
		{http.MethodHead, "/api/v1/system"},
		{http.MethodOptions, "/api/v1/system"},
		{http.MethodPost, "/mcp"},
		{http.MethodPost, "/mcp-stateless"},
	} {
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, httptest.NewRequest(tc.method, tc.path, nil))
		if rr.Code != http.StatusOK {
			t.Errorf("%s %s status = %d, want 200", tc.method, tc.path, rr.Code)
		}
	}
	if calls != 0 {
		t.Fatalf("isLocked called %d times for safe methods and MCP paths, want 0", calls)
	}

	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/v1/auth/tokens", nil))
	if rr.Code != http.StatusForbidden {
		t.Fatalf("POST /api/v1/auth/tokens status = %d, want 403", rr.Code)
	}
	if calls != 1 {
		t.Fatalf("isLocked called %d times after write request, want 1", calls)
	}
	assertNoStoreHeaders(t, rr)
}

func TestAuthTokenNameSecretsRedactedInLogs(t *testing.T) {
	const (
		legacyToken = "legacy-admin-name-redact-token-123456"
		leakedTok   = "uma_leaked_in_name_1234567890abcdef" // pragma: allowlist secret
	)

	var logBuf bytes.Buffer
	origWriter := log.Writer()
	origLevel := logger.GetLevel()
	log.SetOutput(&logBuf)
	logger.SetLevel(logger.LevelInfo)
	t.Cleanup(func() {
		logger.SetLevel(origLevel)
		log.SetOutput(origWriter)
	})

	server, _, _ := newAuthTestServer(t, domain.Config{APIToken: legacyToken}, true)

	payload, err := json.Marshal(dto.CreateTokenRequest{
		Name: "oops " + leakedTok,
		Role: "read_only",
	})
	if err != nil {
		t.Fatal(err)
	}

	rrCreate := doAuthRequest(server, http.MethodPost, "/api/v1/auth/tokens", legacyToken, string(payload))
	if rrCreate.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201 (body=%s)", rrCreate.Code, rrCreate.Body.String())
	}
	var created dto.CreateTokenResponse
	if err := json.Unmarshal(rrCreate.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	rrRevoke := doAuthRequest(server, http.MethodDelete, "/api/v1/auth/tokens/"+created.ID, legacyToken, "")
	if rrRevoke.Code != http.StatusOK {
		t.Fatalf("revoke status = %d, want 200 (body=%s)", rrRevoke.Code, rrRevoke.Body.String())
	}

	captured := logBuf.String()
	if !strings.Contains(captured, "Created managed API token") || !strings.Contains(captured, "Revoked managed API token") {
		t.Fatalf("expected create and revoke audit logs to be captured, got: %s", captured)
	}
	if strings.Contains(captured, leakedTok) {
		t.Errorf("agent logs leaked raw secret embedded in token name: %s", captured)
	}
	if !strings.Contains(captured, "[REDACTED]") {
		t.Errorf("expected redacted placeholder in token audit logs, got: %s", captured)
	}
}
