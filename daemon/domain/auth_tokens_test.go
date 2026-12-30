package domain

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestCanonicalAuthDomains(t *testing.T) {
	want := []string{
		"alerts",
		"array",
		"collectors",
		"disks",
		"docker",
		"logs",
		"notifications",
		"scripts",
		"services",
		"settings",
		"shares",
		"system",
		"ups",
		"vm",
		"watchdog",
	}

	got := CanonicalAuthDomains()
	if len(got) != len(want) {
		t.Fatalf("len(CanonicalAuthDomains()) = %d, want %d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("CanonicalAuthDomains()[%d] = %q, want %q", i, got[i], want[i])
		}
		if !IsCanonicalAuthDomain(want[i]) {
			t.Errorf("IsCanonicalAuthDomain(%q) = false, want true", want[i])
		}
	}
	if IsCanonicalAuthDomain("unknown") || IsCanonicalAuthDomain("") || IsCanonicalAuthDomain("DOCKER") {
		t.Error("IsCanonicalAuthDomain accepted invalid domain")
	}
}

func TestAuthPrincipalHelpers(t *testing.T) {
	var nilPrincipal *AuthPrincipal
	if nilPrincipal.IsAuthenticated() || nilPrincipal.IsAdmin() || nilPrincipal.CanAccessOperatorDomain("docker") {
		t.Error("nil principal must not be authenticated or authorized")
	}

	unauth := &AuthPrincipal{Source: AuthSourceUnauthenticated}
	if unauth.IsAuthenticated() || unauth.IsAdmin() || unauth.CanAccessOperatorDomain("docker") {
		t.Error("unauthenticated principal must not be authenticated or authorized")
	}

	ro := &AuthPrincipal{ID: "tok_1", Name: "grafana", Role: AuthRoleReadOnly, Source: AuthSourceManagedToken}
	if !ro.IsAuthenticated() {
		t.Error("read_only principal should be authenticated")
	}
	if ro.IsAdmin() || ro.CanAccessOperatorDomain("docker") {
		t.Error("read_only principal must not have admin or operator access")
	}

	unscopedOp := &AuthPrincipal{ID: "tok_2", Name: "ops", Role: AuthRoleOperator, Source: AuthSourceManagedToken}
	if unscopedOp.IsAdmin() {
		t.Error("operator must not be admin")
	}
	if !unscopedOp.CanAccessOperatorDomain("docker") || !unscopedOp.CanAccessOperatorDomain("ups", "settings") {
		t.Error("unscoped operator should access any operator domain")
	}

	scopedOp := &AuthPrincipal{
		ID:      "tok_3",
		Name:    "ha",
		Role:    AuthRoleOperator,
		Domains: []string{"docker", "ups"},
		Source:  AuthSourceManagedToken,
	}
	if !scopedOp.CanAccessOperatorDomain("docker") {
		t.Error("scoped operator should access allowed domain docker")
	}
	if !scopedOp.CanAccessOperatorDomain("settings", "ups") {
		t.Error("scoped operator should access route matching any allowed domain")
	}
	if scopedOp.CanAccessOperatorDomain("vm") {
		t.Error("scoped operator must not access disallowed domain vm")
	}
	if scopedOp.CanAccessOperatorDomain() {
		t.Error("scoped operator must fail closed when no route domain is provided")
	}

	cloned := scopedOp.Clone()
	cloned.Domains[0] = "mutated"
	if scopedOp.Domains[0] != "docker" {
		t.Error("Clone() did not copy Domains slice")
	}

	admin := &AuthPrincipal{Role: AuthRoleAdmin, Legacy: true, Source: AuthSourceLegacyAPIToken}
	if !admin.IsAuthenticated() || !admin.IsAdmin() || !admin.CanAccessOperatorDomain("vm") {
		t.Error("admin principal should be authenticated, admin, and allowed all operator domains")
	}
}

func TestTokenStoreCreateAuthenticateAndReload(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	store := NewTokenStore(dir)
	store.nowFn = func() time.Time { return now }

	if err := store.Load(); err != nil {
		t.Fatalf("Load() on missing file returned error: %v", err)
	}
	if store.HasActiveTokens() {
		t.Fatal("empty store reported HasActiveTokens() == true")
	}

	expires := now.Add(24 * time.Hour)
	created, err := store.Create(CreateTokenInput{
		Name:      "  Home Assistant  ",
		Role:      AuthRoleOperator,
		Domains:   []string{"vm", "docker", "vm"},
		ExpiresAt: &expires,
	})
	if err != nil {
		t.Fatalf("Create() error: %v", err)
	}

	// Plaintext token format: uma_ + 32 random bytes base64url (43 chars).
	if !strings.HasPrefix(created.Token, TokenPrefix) {
		t.Fatalf("token %q missing %q prefix", created.Token, TokenPrefix)
	}
	rawPart := strings.TrimPrefix(created.Token, TokenPrefix)
	decoded, err := base64.RawURLEncoding.DecodeString(rawPart)
	if err != nil || len(decoded) != 32 {
		t.Fatalf("token entropy decode failed: len=%d err=%v", len(decoded), err)
	}
	if !strings.HasPrefix(created.Metadata.ID, "tok_") || len(created.Metadata.ID) != 20 {
		t.Errorf("unexpected token ID format: %q", created.Metadata.ID)
	}
	if created.Metadata.Prefix != created.Token[:12] {
		t.Errorf("Prefix = %q, want %q", created.Metadata.Prefix, created.Token[:12])
	}
	if created.Metadata.Name != "Home Assistant" {
		t.Errorf("Name = %q, want %q", created.Metadata.Name, "Home Assistant")
	}
	if len(created.Metadata.Domains) != 2 || created.Metadata.Domains[0] != "docker" || created.Metadata.Domains[1] != "vm" {
		t.Errorf("Domains = %v, want [docker vm]", created.Metadata.Domains)
	}
	if !store.HasActiveTokens() {
		t.Error("HasActiveTokens() = false after creating active token")
	}

	// Verify file permissions (0600) and SHA-256-only on-disk storage.
	tokensPath := filepath.Join(dir, AuthTokensConfigFile)
	info, err := os.Stat(tokensPath)
	if err != nil {
		t.Fatalf("Stat(%s): %v", tokensPath, err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("tokens.json mode = %o, want 0600", info.Mode().Perm())
	}
	rawBytes, err := os.ReadFile(tokensPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", tokensPath, err)
	}
	if strings.Contains(string(rawBytes), created.Token) {
		t.Fatal("plaintext token leaked into tokens.json")
	}
	expectedHash := sha256.Sum256([]byte(created.Token))
	expectedHex := hex.EncodeToString(expectedHash[:])
	if !strings.Contains(string(rawBytes), expectedHex) {
		t.Fatal("expected SHA-256 hex hash not found in tokens.json")
	}

	// Verify List() never exposes hash_sha256.
	list := store.List()
	if len(list) != 1 {
		t.Fatalf("len(List()) = %d, want 1", len(list))
	}
	listJSON, err := json.Marshal(list)
	if err != nil {
		t.Fatalf("json.Marshal(list): %v", err)
	}
	if strings.Contains(string(listJSON), expectedHex) || strings.Contains(string(listJSON), created.Token) {
		t.Fatal("List() output leaked hash or plaintext token")
	}

	// Authenticate valid token and verify LastUsedAt persisted on first use.
	principal, ok := store.Authenticate(created.Token)
	if !ok || principal == nil {
		t.Fatal("Authenticate() rejected valid token")
	}
	if principal.ID != created.Metadata.ID || principal.Name != "Home Assistant" || principal.Role != AuthRoleOperator || principal.Legacy || principal.Source != AuthSourceManagedToken {
		t.Errorf("unexpected principal: %+v", principal)
	}
	if len(principal.Domains) != 2 || principal.Domains[0] != "docker" || principal.Domains[1] != "vm" {
		t.Errorf("unexpected principal domains: %v", principal.Domains)
	}

	// Authenticate wrong/empty tokens.
	if p, ok := store.Authenticate(""); ok || p != nil {
		t.Error("Authenticate(\"\") succeeded")
	}
	if p, ok := store.Authenticate("uma_wrong_token"); ok || p != nil {
		t.Error("Authenticate(wrong) succeeded")
	}

	// Reload into a fresh TokenStore instance and verify persistence.
	reloaded := NewTokenStore(dir)
	reloaded.nowFn = func() time.Time { return now }
	if err := reloaded.Load(); err != nil {
		t.Fatalf("reloaded.Load() error: %v", err)
	}
	reloadedList := reloaded.List()
	if len(reloadedList) != 1 {
		t.Fatalf("reloaded List() len = %d, want 1", len(reloadedList))
	}
	if reloadedList[0].LastUsedAt == nil || !reloadedList[0].LastUsedAt.Equal(now) {
		t.Errorf("reloaded LastUsedAt = %v, want %v", reloadedList[0].LastUsedAt, now)
	}
	if _, ok := reloaded.Authenticate(created.Token); !ok {
		t.Error("reloaded store failed to authenticate persisted token")
	}

	// Advance clock by 30s (within 1-minute throttle) -> in-memory updates, disk not rewritten yet.
	t30 := now.Add(30 * time.Second)
	reloaded.nowFn = func() time.Time { return t30 }
	if _, ok := reloaded.Authenticate(created.Token); !ok {
		t.Fatal("Authenticate at t+30s failed")
	}
	if got := reloaded.List()[0].LastUsedAt; got == nil || !got.Equal(t30) {
		t.Errorf("in-memory LastUsedAt at t+30s = %v, want %v", got, t30)
	}

	// Advance clock past 1 minute -> LastUsedAt persists to disk.
	t65 := now.Add(65 * time.Second)
	reloaded.nowFn = func() time.Time { return t65 }
	if _, ok := reloaded.Authenticate(created.Token); !ok {
		t.Fatal("Authenticate at t+65s failed")
	}
	reloaded2 := NewTokenStore(dir)
	reloaded2.nowFn = func() time.Time { return t65 }
	if err := reloaded2.Load(); err != nil {
		t.Fatalf("reloaded2.Load() error: %v", err)
	}
	if got := reloaded2.List()[0].LastUsedAt; got == nil || !got.Equal(t65) {
		t.Errorf("persisted LastUsedAt at t+65s = %v, want %v", got, t65)
	}

	// Advance clock past expiry -> Authenticate fails and HasActiveTokens becomes false.
	expiredTime := expires.Add(time.Second)
	reloaded2.nowFn = func() time.Time { return expiredTime }
	if p, ok := reloaded2.Authenticate(created.Token); ok || p != nil {
		t.Error("expired token authenticated successfully")
	}
	if reloaded2.HasActiveTokens() {
		t.Error("HasActiveTokens() = true when only token is expired")
	}
}

func TestTokenStoreValidation(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	store := NewTokenStore(dir)
	store.nowFn = func() time.Time { return now }

	if _, err := store.Create(CreateTokenInput{Name: "Existing", Role: AuthRoleReadOnly}); err != nil {
		t.Fatalf("seed Create() error: %v", err)
	}

	past := now.Add(-time.Minute)
	equalNow := now
	longName := strings.Repeat("a", 129)

	tests := []struct {
		name    string
		input   CreateTokenInput
		wantErr error
	}{
		{name: "empty name", input: CreateTokenInput{Name: "   ", Role: AuthRoleReadOnly}, wantErr: ErrInvalidTokenName},
		{name: "name too long", input: CreateTokenInput{Name: longName, Role: AuthRoleReadOnly}, wantErr: ErrInvalidTokenName},
		{name: "control char in name", input: CreateTokenInput{Name: "bad\nname", Role: AuthRoleReadOnly}, wantErr: ErrInvalidTokenName},
		{name: "duplicate name case-insensitive", input: CreateTokenInput{Name: "existing", Role: AuthRoleAdmin}, wantErr: ErrDuplicateTokenName},
		{name: "invalid role", input: CreateTokenInput{Name: "r1", Role: AuthRole("superadmin")}, wantErr: ErrInvalidTokenRole},
		{name: "domains on read_only", input: CreateTokenInput{Name: "d1", Role: AuthRoleReadOnly, Domains: []string{"docker"}}, wantErr: ErrDomainsNotAllowed},
		{name: "domains on admin", input: CreateTokenInput{Name: "d2", Role: AuthRoleAdmin, Domains: []string{"docker"}}, wantErr: ErrDomainsNotAllowed},
		{name: "unknown domain on operator", input: CreateTokenInput{Name: "d3", Role: AuthRoleOperator, Domains: []string{"bogus"}}, wantErr: ErrInvalidTokenDomain},
		{name: "empty domain entry on operator", input: CreateTokenInput{Name: "d4", Role: AuthRoleOperator, Domains: []string{""}}, wantErr: ErrInvalidTokenDomain},
		{name: "past expiry", input: CreateTokenInput{Name: "e1", Role: AuthRoleReadOnly, ExpiresAt: &past}, wantErr: ErrInvalidTokenExpiry},
		{name: "equal-to-now expiry", input: CreateTokenInput{Name: "e2", Role: AuthRoleReadOnly, ExpiresAt: &equalNow}, wantErr: ErrInvalidTokenExpiry},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := store.Create(tt.input)
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("Create() error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestTokenStoreRevokeAndLockoutGuard(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	store := NewTokenStore(dir)
	store.nowFn = func() time.Time { return now }

	admin1, err := store.Create(CreateTokenInput{Name: "Admin 1", Role: AuthRoleAdmin})
	if err != nil {
		t.Fatalf("Create(admin1): %v", err)
	}
	ro, err := store.Create(CreateTokenInput{Name: "Grafana", Role: AuthRoleReadOnly})
	if err != nil {
		t.Fatalf("Create(ro): %v", err)
	}

	if got := store.ActiveAdminCount(); got != 1 {
		t.Fatalf("ActiveAdminCount() = %d, want 1", got)
	}

	// Unknown ID -> ErrTokenNotFound.
	if _, err := store.Revoke("tok_nonexistent", false); !errors.Is(err, ErrTokenNotFound) {
		t.Errorf("Revoke(unknown) error = %v, want ErrTokenNotFound", err)
	}

	// Last active admin without legacy API_TOKEN -> ErrLastAdminToken.
	if _, err := store.Revoke(admin1.Metadata.ID, false); !errors.Is(err, ErrLastAdminToken) {
		t.Errorf("Revoke(last admin, no legacy) error = %v, want ErrLastAdminToken", err)
	}
	if _, ok := store.Authenticate(admin1.Token); !ok {
		t.Fatal("admin1 should remain active after lockout guard refusal")
	}

	// Revoking non-admin always succeeds and is idempotent.
	revokedRO, err := store.Revoke(ro.Metadata.ID, false)
	if err != nil {
		t.Fatalf("Revoke(ro) error: %v", err)
	}
	if !revokedRO.Revoked {
		t.Error("Revoke(ro) returned Revoked=false")
	}
	if _, ok := store.Authenticate(ro.Token); ok {
		t.Error("revoked token still authenticated")
	}
	if _, err := store.Revoke(ro.Metadata.ID, false); err != nil {
		t.Errorf("idempotent Revoke(ro) error: %v", err)
	}

	// Reusing name of revoked token is permitted.
	if _, err := store.Create(CreateTokenInput{Name: "Grafana", Role: AuthRoleReadOnly}); err != nil {
		t.Errorf("Create() reusing revoked token name failed: %v", err)
	}

	// Adding a second admin allows revoking admin1 without legacy API_TOKEN.
	admin2, err := store.Create(CreateTokenInput{Name: "Admin 2", Role: AuthRoleAdmin})
	if err != nil {
		t.Fatalf("Create(admin2): %v", err)
	}
	if got := store.ActiveAdminCount(); got != 2 {
		t.Fatalf("ActiveAdminCount() = %d, want 2", got)
	}
	if _, err := store.Revoke(admin1.Metadata.ID, false); err != nil {
		t.Fatalf("Revoke(admin1 with 2 admins) error: %v", err)
	}
	if got := store.ActiveAdminCount(); got != 1 {
		t.Fatalf("ActiveAdminCount() = %d, want 1", got)
	}

	// Last admin CAN be revoked when legacy API_TOKEN is configured.
	if _, err := store.Revoke(admin2.Metadata.ID, true); err != nil {
		t.Fatalf("Revoke(last admin with legacy API_TOKEN) error: %v", err)
	}
	if got := store.ActiveAdminCount(); got != 0 {
		t.Fatalf("ActiveAdminCount() = %d, want 0", got)
	}
}

func TestTokenStoreFAT32ChmodToleranceAndCorruptLoad(t *testing.T) {
	dir := t.TempDir()
	store := NewTokenStore(dir)
	store.chmodFn = func(_ *os.File, _ os.FileMode) error {
		return syscall.EPERM
	}

	created, err := store.Create(CreateTokenInput{Name: "fat32-token", Role: AuthRoleAdmin})
	if err != nil {
		t.Fatalf("Create() with FAT32 EPERM chmod error failed: %v", err)
	}
	if _, ok := store.Authenticate(created.Token); !ok {
		t.Fatal("token created under FAT32 chmod tolerance failed to authenticate")
	}

	// Corrupt JSON must fail Load() cleanly (fail closed).
	corruptDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(corruptDir, AuthTokensConfigFile), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	corruptStore := NewTokenStore(corruptDir)
	if err := corruptStore.Load(); err == nil {
		t.Fatal("Load() on corrupt tokens.json returned nil, want error")
	}
}

func TestTokenStoreRollbackOnSaveFailureAndExpiredAdminRevoke(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	store := NewTokenStore(dir)
	store.nowFn = func() time.Time { return now }

	exp := now.Add(time.Hour)
	admin, err := store.Create(CreateTokenInput{Name: "Temp Admin", Role: AuthRoleAdmin, ExpiresAt: &exp})
	if err != nil {
		t.Fatalf("Create(admin): %v", err)
	}

	if got, ok := store.Get(admin.Metadata.ID); !ok || got.Name != "Temp Admin" {
		t.Fatalf("Get(%s) = (%v, %v), want Temp Admin", admin.Metadata.ID, got, ok)
	}
	if _, ok := store.Get("tok_missing"); ok {
		t.Error("Get(tok_missing) returned ok=true")
	}

	// Simulate disk sync failure on Create -> in-memory list must roll back.
	store.syncFileFn = func(_ *os.File) error { return errors.New("disk full") }
	if _, err := store.Create(CreateTokenInput{Name: "Rolled Back", Role: AuthRoleReadOnly}); err == nil {
		t.Fatal("Create() succeeded despite sync failure")
	}
	if len(store.List()) != 1 {
		t.Fatalf("List() len = %d after failed Create rollback, want 1", len(store.List()))
	}

	// Simulate disk sync failure on Revoke -> in-memory Revoked flag must roll back.
	store.nowFn = func() time.Time { return exp.Add(time.Minute) }
	if _, err := store.Revoke(admin.Metadata.ID, false); err == nil {
		t.Fatal("Revoke() succeeded despite sync failure")
	}
	if got, _ := store.Get(admin.Metadata.ID); got.Revoked {
		t.Fatal("Revoke() did not roll back Revoked flag on save error")
	}

	// Restore disk sync -> expired admin CAN be revoked even without legacy API_TOKEN.
	store.syncFileFn = nil
	revoked, err := store.Revoke(admin.Metadata.ID, false)
	if err != nil {
		t.Fatalf("Revoke(expired admin) error: %v", err)
	}
	if !revoked.Revoked {
		t.Error("expired admin not marked revoked")
	}

	if !IsTokenValidationError(ErrInvalidTokenName) || !IsTokenValidationError(ErrDuplicateTokenName) ||
		!IsTokenValidationError(ErrInvalidTokenRole) || !IsTokenValidationError(ErrDomainsNotAllowed) ||
		!IsTokenValidationError(ErrInvalidTokenDomain) || !IsTokenValidationError(ErrInvalidTokenExpiry) {
		t.Error("IsTokenValidationError returned false for validation error")
	}
	if IsTokenValidationError(ErrTokenNotFound) || IsTokenValidationError(ErrLastAdminToken) {
		t.Error("IsTokenValidationError returned true for non-validation error")
	}
}

func TestTokenStoreExpiredTokenAllowsNameReuse(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	store := NewTokenStore(dir)
	store.nowFn = func() time.Time { return now }

	exp := now.Add(time.Hour)
	first, err := store.Create(CreateTokenInput{
		Name:      "Rotatable",
		Role:      AuthRoleReadOnly,
		ExpiresAt: &exp,
	})
	if err != nil {
		t.Fatalf("Create(first): %v", err)
	}

	// While active, duplicate name (case-insensitive) must be rejected.
	store.nowFn = func() time.Time { return now.Add(30 * time.Minute) }
	if _, err := store.Create(CreateTokenInput{Name: "rotatable", Role: AuthRoleReadOnly}); !errors.Is(err, ErrDuplicateTokenName) {
		t.Fatalf("Create(duplicate while active) error = %v, want ErrDuplicateTokenName", err)
	}

	// Once expired, creating a replacement token with the same name must succeed.
	store.nowFn = func() time.Time { return exp.Add(time.Second) }
	replacement, err := store.Create(CreateTokenInput{Name: "rotatable", Role: AuthRoleOperator, Domains: []string{"docker"}})
	if err != nil {
		t.Fatalf("Create(replacement after expiry) error: %v", err)
	}
	if replacement.Metadata.ID == first.Metadata.ID {
		t.Error("replacement token must have a distinct ID")
	}
	if _, ok := store.Authenticate(first.Token); ok {
		t.Error("expired token must not authenticate")
	}
	if p, ok := store.Authenticate(replacement.Token); !ok || p == nil || p.ID != replacement.Metadata.ID {
		t.Errorf("replacement token failed to authenticate: ok=%v p=%+v", ok, p)
	}

	// While replacement is active, reusing the name again must be rejected.
	if _, err := store.Create(CreateTokenInput{Name: "ROTATABLE", Role: AuthRoleReadOnly}); !errors.Is(err, ErrDuplicateTokenName) {
		t.Fatalf("Create(duplicate while replacement active) error = %v, want ErrDuplicateTokenName", err)
	}
}

func TestTokenStoreLoadFailClosedValidation(t *testing.T) {
	validToken := "uma_load_validation_test_secret_0123456789abcdef"
	sum := sha256.Sum256([]byte(validToken))
	validHash := hex.EncodeToString(sum[:])

	t.Run("empty JSON object with version 0 and zero tokens succeeds", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, AuthTokensConfigFile), []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
		store := NewTokenStore(dir)
		if err := store.Load(); err != nil {
			t.Fatalf("Load() on empty object returned error: %v", err)
		}
		if len(store.List()) != 0 {
			t.Errorf("len(List()) = %d, want 0", len(store.List()))
		}
	})

	t.Run("valid version 1 with uppercase hex hash loads and authenticates", func(t *testing.T) {
		dir := t.TempDir()
		raw := `{
  "version": 1,
  "tokens": [
    {
      "id": "tok_valid1",
      "name": "Valid Op",
      "prefix": "uma_load_val",
      "hash_sha256": "` + strings.ToUpper(validHash) + `",
      "role": "operator",
      "domains": ["vm", "docker"],
      "created_at": "2026-06-01T12:00:00Z",
      "revoked": false
    }
  ]
}`
		if err := os.WriteFile(filepath.Join(dir, AuthTokensConfigFile), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		store := NewTokenStore(dir)
		if err := store.Load(); err != nil {
			t.Fatalf("Load() returned unexpected error: %v", err)
		}
		p, ok := store.Authenticate(validToken)
		if !ok || p == nil || p.ID != "tok_valid1" || len(p.Domains) != 2 || p.Domains[0] != "docker" || p.Domains[1] != "vm" {
			t.Fatalf("Authenticate() after Load() = (%+v, %v), want tok_valid1 with sorted [docker vm]", p, ok)
		}
	})

	invalidCases := []struct {
		name    string
		content string
	}{
		{
			name:    "unknown version 2",
			content: `{"version":2,"tokens":[]}`,
		},
		{
			name:    "negative version",
			content: `{"version":-1,"tokens":[]}`,
		},
		{
			name:    "version 0 with non-empty tokens",
			content: `{"version":0,"tokens":[{"id":"tok_1","name":"a","prefix":"uma_1","hash_sha256":"` + validHash + `","role":"read_only","created_at":"2026-06-01T12:00:00Z"}]}`,
		},
		{
			name:    "empty id",
			content: `{"version":1,"tokens":[{"id":"","name":"a","prefix":"uma_1","hash_sha256":"` + validHash + `","role":"read_only","created_at":"2026-06-01T12:00:00Z"}]}`,
		},
		{
			name: "duplicate ids",
			content: `{"version":1,"tokens":[` +
				`{"id":"tok_dup","name":"a","prefix":"uma_1","hash_sha256":"` + validHash + `","role":"read_only","created_at":"2026-06-01T12:00:00Z"},` +
				`{"id":"tok_dup","name":"b","prefix":"uma_2","hash_sha256":"` + validHash + `","role":"admin","created_at":"2026-06-01T12:00:00Z"}` +
				`]}`,
		},
		{
			name:    "short hash",
			content: `{"version":1,"tokens":[{"id":"tok_1","name":"a","prefix":"uma_1","hash_sha256":"abcd","role":"read_only","created_at":"2026-06-01T12:00:00Z"}]}`,
		},
		{
			name:    "non-hex 64-char hash",
			content: `{"version":1,"tokens":[{"id":"tok_1","name":"a","prefix":"uma_1","hash_sha256":"` + strings.Repeat("z", 64) + `","role":"read_only","created_at":"2026-06-01T12:00:00Z"}]}`,
		},
		{
			name:    "invalid role",
			content: `{"version":1,"tokens":[{"id":"tok_1","name":"a","prefix":"uma_1","hash_sha256":"` + validHash + `","role":"superadmin","created_at":"2026-06-01T12:00:00Z"}]}`,
		},
		{
			name:    "domains on read_only role",
			content: `{"version":1,"tokens":[{"id":"tok_1","name":"a","prefix":"uma_1","hash_sha256":"` + validHash + `","role":"read_only","domains":["docker"],"created_at":"2026-06-01T12:00:00Z"}]}`,
		},
		{
			name:    "domains on admin role",
			content: `{"version":1,"tokens":[{"id":"tok_1","name":"a","prefix":"uma_1","hash_sha256":"` + validHash + `","role":"admin","domains":["docker"],"created_at":"2026-06-01T12:00:00Z"}]}`,
		},
		{
			name:    "unknown domain on operator role",
			content: `{"version":1,"tokens":[{"id":"tok_1","name":"a","prefix":"uma_1","hash_sha256":"` + validHash + `","role":"operator","domains":["not_a_domain"],"created_at":"2026-06-01T12:00:00Z"}]}`,
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, AuthTokensConfigFile), []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			store := NewTokenStore(dir)
			if err := store.Load(); err == nil {
				t.Errorf("Load() succeeded for invalid case %q, want error", tc.name)
			}
		})
	}
}

func TestTokenStoreAuthenticateAndHasActiveDoNotBlockOnFsync(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	store := NewTokenStore(dir)
	store.nowFn = func() time.Time { return now }

	seed, err := store.Create(CreateTokenInput{Name: "seed", Role: AuthRoleReadOnly})
	if err != nil {
		t.Fatalf("Create(seed): %v", err)
	}
	// Trigger initial last_used_at persistence so subsequent reads within 1m are memory-only.
	if _, ok := store.Authenticate(seed.Token); !ok {
		t.Fatal("initial Authenticate(seed) failed")
	}

	inSync := make(chan struct{})
	releaseSync := make(chan struct{})
	var signaled atomic.Bool
	store.syncFileFn = func(f *os.File) error {
		if signaled.CompareAndSwap(false, true) {
			close(inSync)
			<-releaseSync
		}
		return f.Sync()
	}

	createDone := make(chan error, 1)
	go func() {
		_, err := store.Create(CreateTokenInput{Name: "slow-create", Role: AuthRoleReadOnly})
		createDone <- err
	}()

	select {
	case <-inSync:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Create to reach syncFileFn")
	}

	// Authenticate and HasActiveTokens must NOT stall while Create is blocked in USB fsync.
	readDone := make(chan struct{})
	go func() {
		if _, ok := store.Authenticate(seed.Token); !ok {
			t.Error("Authenticate(seed) failed during concurrent fsync")
		}
		if !store.HasActiveTokens() {
			t.Error("HasActiveTokens() = false during concurrent fsync")
		}
		close(readDone)
	}()

	select {
	case <-readDone:
	case <-time.After(500 * time.Millisecond):
		close(releaseSync)
		<-createDone
		t.Fatal("Authenticate/HasActiveTokens blocked on slow fsync")
	}

	close(releaseSync)
	if err := <-createDone; err != nil {
		t.Fatalf("Create(slow-create) failed: %v", err)
	}
}

func TestTokenStoreLastUsedDiskFailureStaysThrottled(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	store := NewTokenStore(dir)
	store.nowFn = func() time.Time { return now }

	tok, err := store.Create(CreateTokenInput{Name: "ro-flash", Role: AuthRoleReadOnly})
	if err != nil {
		t.Fatalf("Create(): %v", err)
	}

	var syncCalls atomic.Int32
	store.syncFileFn = func(_ *os.File) error {
		syncCalls.Add(1)
		return errors.New("read-only file system")
	}

	for range 10 {
		if _, ok := store.Authenticate(tok.Token); !ok {
			t.Fatal("Authenticate() failed on valid token")
		}
	}
	if got := syncCalls.Load(); got != 1 {
		t.Fatalf("syncFileFn calls within throttle window after error = %d, want 1", got)
	}

	// After 1 minute passes, it should attempt persistence once more.
	store.nowFn = func() time.Time { return now.Add(61 * time.Second) }
	for range 5 {
		if _, ok := store.Authenticate(tok.Token); !ok {
			t.Fatal("Authenticate() after 61s failed")
		}
	}
	if got := syncCalls.Load(); got != 2 {
		t.Fatalf("syncFileFn calls after throttle window elapsed = %d, want 2", got)
	}
}

func TestTokenStoreAuthenticateZeroPerRecordAllocations(t *testing.T) {
	dir := t.TempDir()
	store := NewTokenStore(dir)
	for i := range 32 {
		if _, err := store.Create(CreateTokenInput{
			Name: fmt.Sprintf("alloc-token-%d", i),
			Role: AuthRoleReadOnly,
		}); err != nil {
			t.Fatalf("Create(%d): %v", i, err)
		}
	}

	// Pre-sized miss check: per-record allocations would yield >= 32 allocs/op.
	allocs := testing.AllocsPerRun(50, func() {
		if _, ok := store.Authenticate("uma_nonexistent_token_for_alloc_check_0123456789"); ok {
			t.Error("unexpected match")
		}
	})
	if allocs > 2 {
		t.Errorf("Authenticate() miss allocated %.1f objects across 32 records, want <= 2 (zero per-record allocations)", allocs)
	}
}

func TestTokenStoreConcurrentAuthenticateCreateRevokeStress(t *testing.T) {
	dir := t.TempDir()
	store := NewTokenStore(dir)

	adminSeed, err := store.Create(CreateTokenInput{Name: "stress-admin-seed", Role: AuthRoleAdmin})
	if err != nil {
		t.Fatalf("Create(adminSeed): %v", err)
	}
	roSeed, err := store.Create(CreateTokenInput{Name: "stress-ro-seed", Role: AuthRoleReadOnly})
	if err != nil {
		t.Fatalf("Create(roSeed): %v", err)
	}

	var wg sync.WaitGroup
	// Concurrent readers/authenticators
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 40 {
				if p, ok := store.Authenticate(roSeed.Token); !ok || p == nil || p.ID != roSeed.Metadata.ID {
					t.Errorf("Authenticate(roSeed) failed: ok=%v p=%+v", ok, p)
					return
				}
				if !store.HasActiveTokens() {
					t.Error("HasActiveTokens() returned false while seeds active")
					return
				}
				_ = store.List()
				_ = store.ActiveAdminCount()
			}
		}()
	}

	// Concurrent creators & revokers
	for w := range 3 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 8 {
				created, err := store.Create(CreateTokenInput{
					Name: fmt.Sprintf("stress-w%d-%d", worker, i),
					Role: AuthRoleReadOnly,
				})
				if err != nil {
					t.Errorf("Create(w%d-%d) failed: %v", worker, i, err)
					return
				}
				if _, ok := store.Authenticate(created.Token); !ok {
					t.Errorf("Authenticate(w%d-%d) failed", worker, i)
					return
				}
				if _, err := store.Revoke(created.Metadata.ID, false); err != nil {
					t.Errorf("Revoke(w%d-%d) failed: %v", worker, i, err)
					return
				}
				if _, ok := store.Authenticate(created.Token); ok {
					t.Errorf("revoked token w%d-%d still authenticated", worker, i)
					return
				}
			}
		}(w)
	}

	wg.Wait()

	// Admin seed must still be intact and active.
	if _, ok := store.Authenticate(adminSeed.Token); !ok {
		t.Fatal("adminSeed failed to authenticate after stress test")
	}
}

func TestTokenStoreOnChangeAndNextExpiration(t *testing.T) {
	store := NewTokenStore(t.TempDir())
	if err := store.Load(); err != nil {
		t.Fatalf("Load(): %v", err)
	}

	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	store.nowFn = func() time.Time { return now }

	if _, ok := store.NextExpiration(); ok {
		t.Fatal("expected no NextExpiration on empty store")
	}

	var calls int
	var lastHasActive bool
	store.SetOnChange(func() {
		calls++
		// Must not deadlock when calling read methods inside callback.
		lastHasActive = store.HasActiveTokens()
		_, _ = store.NextExpiration()
	})

	// Non-expiring token triggers onChange but no NextExpiration.
	noExp, err := store.Create(CreateTokenInput{Name: "no-exp", Role: AuthRoleReadOnly})
	if err != nil {
		t.Fatalf("Create(no-exp): %v", err)
	}
	if calls != 1 || !lastHasActive {
		t.Fatalf("after Create(no-exp): calls=%d lastHasActive=%v, want 1 and true", calls, lastHasActive)
	}
	if _, ok := store.NextExpiration(); ok {
		t.Fatal("expected no NextExpiration when only non-expiring token exists")
	}

	// Add two expiring tokens; NextExpiration must return the earliest.
	expLater := now.Add(2 * time.Hour)
	expSooner := now.Add(15 * time.Minute)
	laterTok, err := store.Create(CreateTokenInput{Name: "later", Role: AuthRoleReadOnly, ExpiresAt: &expLater})
	if err != nil {
		t.Fatalf("Create(later): %v", err)
	}
	soonerTok, err := store.Create(CreateTokenInput{Name: "sooner", Role: AuthRoleReadOnly, ExpiresAt: &expSooner})
	if err != nil {
		t.Fatalf("Create(sooner): %v", err)
	}
	if calls != 3 {
		t.Fatalf("calls = %d, want 3", calls)
	}
	next, ok := store.NextExpiration()
	if !ok || !next.Equal(expSooner) {
		t.Fatalf("NextExpiration() = (%v, %v), want (%v, true)", next, ok, expSooner)
	}

	// Revoking sooner token advances NextExpiration to expLater and fires onChange.
	if _, err := store.Revoke(soonerTok.Metadata.ID, true); err != nil {
		t.Fatalf("Revoke(sooner): %v", err)
	}
	if calls != 4 {
		t.Fatalf("calls = %d, want 4", calls)
	}
	next, ok = store.NextExpiration()
	if !ok || !next.Equal(expLater) {
		t.Fatalf("NextExpiration() after revoke = (%v, %v), want (%v, true)", next, ok, expLater)
	}

	// Idempotent re-revoke must not fire onChange again.
	if _, err := store.Revoke(soonerTok.Metadata.ID, true); err != nil {
		t.Fatalf("re-revoke(sooner): %v", err)
	}
	if calls != 4 {
		t.Fatalf("calls after idempotent re-revoke = %d, want 4", calls)
	}

	// Advancing clock past expLater leaves no future expiration.
	now = expLater.Add(time.Second)
	if _, ok := store.NextExpiration(); ok {
		t.Fatal("expected no NextExpiration after all expiring tokens expired")
	}

	// Revoking remaining active token triggers onChange with HasActiveTokens == false.
	if _, err := store.Revoke(noExp.Metadata.ID, true); err != nil {
		t.Fatalf("Revoke(no-exp): %v", err)
	}
	if calls != 5 || lastHasActive {
		t.Fatalf("after revoking last active token: calls=%d lastHasActive=%v, want 5 and false", calls, lastHasActive)
	}
	_ = laterTok
}

func TestTokenStoreDefensiveErrorPaths(t *testing.T) {
	// Nil AuthPrincipal Clone returns nil.
	var nilPrincipal *AuthPrincipal
	if got := nilPrincipal.Clone(); got != nil {
		t.Fatalf("nil.Clone() = %+v, want nil", got)
	}

	// Empty configDir defaults to DefaultAuthTokensConfigDir.
	defStore := NewTokenStore("")
	wantPath := filepath.Join(DefaultAuthTokensConfigDir, AuthTokensConfigFile)
	if defStore.filePath != wantPath {
		t.Fatalf("default filePath = %q, want %q", defStore.filePath, wantPath)
	}
	// Nil nowFn falls back to time.Now().UTC().
	defStore.nowFn = nil
	if defStore.now().IsZero() {
		t.Fatal("now() returned zero time")
	}

	// Load returns error when tokens.json path is a directory (read error).
	badDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(badDir, AuthTokensConfigFile), 0o700); err != nil {
		t.Fatalf("mkdir tokens.json: %v", err)
	}
	sReadErr := NewTokenStore(badDir)
	if err := sReadErr.Load(); err == nil {
		t.Fatal("Load() on directory path succeeded, want error")
	}

	// Create returns error when configDir path is an existing regular file (MkdirAll fails).
	fileAsDir := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(fileAsDir, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	sMkdirErr := NewTokenStore(fileAsDir)
	if _, err := sMkdirErr.Create(CreateTokenInput{Name: "fail-mkdir", Role: AuthRoleReadOnly}); err == nil {
		t.Fatal("Create() with file as configDir succeeded, want error")
	}

	// Create returns error when configDir is read-only (CreateTemp fails).
	t.Run("read-only configDir fails CreateTemp", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses 0500 directory permissions")
		}
		roDir := t.TempDir()
		if err := os.Chmod(roDir, 0o500); err != nil {
			t.Fatalf("chmod 0500: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })
		sRO := NewTokenStore(roDir)
		if _, err := sRO.Create(CreateTokenInput{Name: "fail-ro", Role: AuthRoleReadOnly}); err == nil {
			t.Fatal("Create() in read-only dir succeeded, want error")
		}
	})
}
