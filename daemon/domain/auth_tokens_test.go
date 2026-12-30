package domain

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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
