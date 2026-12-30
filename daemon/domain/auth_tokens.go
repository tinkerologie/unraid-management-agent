package domain

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

const (
	// DefaultAuthTokensConfigDir is the default directory for managed API tokens on Unraid.
	DefaultAuthTokensConfigDir = "/boot/config/plugins/unraid-management-agent" //nolint:gosec // G101: filesystem path, not a credential
	// AuthTokensConfigFile is the filename where hashed managed API tokens are stored.
	AuthTokensConfigFile = "tokens.json"

	// TokenPrefix is the fixed prefix on all generated managed API tokens.
	TokenPrefix = "uma_"

	tokenRandomBytes           = 32
	tokenIDRandomBytes         = 8
	tokenDisplayPrefixLen      = 12
	maxTokenNameLen            = 128
	tokenStoreFormatVersion    = 1
	lastUsedPersistMinInterval = time.Minute
)

// AuthRole defines the authorization tier for an authenticated principal.
type AuthRole string

const (
	// AuthRoleReadOnly permits monitoring GET endpoints, WebSocket, /auth/me, and read-only MCP tools.
	AuthRoleReadOnly AuthRole = "read_only"
	// AuthRoleOperator permits read_only access plus operational controls (optionally domain-scoped).
	AuthRoleOperator AuthRole = "operator"
	// AuthRoleAdmin permits full access across all REST and MCP endpoints.
	AuthRoleAdmin AuthRole = "admin"
)

// IsValid reports whether r is one of the supported authorization roles.
func (r AuthRole) IsValid() bool {
	switch r {
	case AuthRoleReadOnly, AuthRoleOperator, AuthRoleAdmin:
		return true
	default:
		return false
	}
}

// AuthSource identifies how a request principal was authenticated.
type AuthSource string

const (
	// AuthSourceUnauthenticated indicates no verified credential was presented.
	AuthSourceUnauthenticated AuthSource = "unauthenticated"
	// AuthSourceLegacyAPIToken indicates authentication via the single global API_TOKEN.
	AuthSourceLegacyAPIToken AuthSource = "legacy_api_token"
	// AuthSourceManagedToken indicates authentication via a SHA-256 hashed managed token.
	AuthSourceManagedToken AuthSource = "managed_token"
	// AuthSourceMCPConnectSecret indicates authentication via the /mcp/<secret> path credential.
	AuthSourceMCPConnectSecret AuthSource = "mcp_connect_secret" //nolint:gosec // G101: enum identifier, not a credential
)

// canonicalAuthDomains is the exact sorted list of 15 canonical operator domains from Spec #446.
var canonicalAuthDomains = []string{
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

var canonicalAuthDomainSet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(canonicalAuthDomains))
	for _, d := range canonicalAuthDomains {
		m[d] = struct{}{}
	}
	return m
}()

// CanonicalAuthDomains returns a copy of the 15 canonical operator domains in sorted order.
func CanonicalAuthDomains() []string {
	out := make([]string, len(canonicalAuthDomains))
	copy(out, canonicalAuthDomains)
	return out
}

// IsCanonicalAuthDomain reports whether domain is one of the 15 canonical operator domains.
func IsCanonicalAuthDomain(domain string) bool {
	_, ok := canonicalAuthDomainSet[domain]
	return ok
}

// Sentinel errors returned by TokenStore operations.
var (
	ErrInvalidTokenName   = errors.New("token name must be 1 to 128 printable characters")
	ErrDuplicateTokenName = errors.New("an active token with this name already exists")
	ErrInvalidTokenRole   = errors.New("invalid token role: must be read_only, operator, or admin")
	ErrDomainsNotAllowed  = errors.New("domains may only be specified for the operator role")
	ErrInvalidTokenDomain = errors.New("invalid operator domain")
	ErrInvalidTokenExpiry = errors.New("expires_at must be strictly in the future")
	ErrTokenNotFound      = errors.New("token not found")
	ErrLastAdminToken     = errors.New("cannot revoke the last active admin token when no legacy API_TOKEN is configured")
)

// IsTokenValidationError reports whether err is a client input validation error.
func IsTokenValidationError(err error) bool {
	return errors.Is(err, ErrInvalidTokenName) ||
		errors.Is(err, ErrDuplicateTokenName) ||
		errors.Is(err, ErrInvalidTokenRole) ||
		errors.Is(err, ErrDomainsNotAllowed) ||
		errors.Is(err, ErrInvalidTokenDomain) ||
		errors.Is(err, ErrInvalidTokenExpiry)
}

// AuthPrincipal represents the authenticated identity attached to a request.
type AuthPrincipal struct {
	ID      string     `json:"id,omitempty"`
	Name    string     `json:"name,omitempty"`
	Role    AuthRole   `json:"role"`
	Domains []string   `json:"domains,omitempty"`
	Legacy  bool       `json:"legacy"`
	Source  AuthSource `json:"source"`
}

// IsAuthenticated reports whether the principal represents a verified credential.
func (p *AuthPrincipal) IsAuthenticated() bool {
	return p != nil && p.Source != "" && p.Source != AuthSourceUnauthenticated
}

// IsAdmin reports whether the principal is an authenticated admin.
func (p *AuthPrincipal) IsAdmin() bool {
	return p.IsAuthenticated() && p.Role == AuthRoleAdmin
}

// CanAccessOperatorDomain reports whether the principal is authorized to execute
// an operational action associated with any of the given canonical domains.
// Admins and unscoped operators (empty Domains) are permitted for all operator
// domains; domain-scoped operators must match at least one of the listed domains.
func (p *AuthPrincipal) CanAccessOperatorDomain(domains ...string) bool {
	if !p.IsAuthenticated() {
		return false
	}
	if p.Role == AuthRoleAdmin {
		return true
	}
	if p.Role != AuthRoleOperator {
		return false
	}
	if len(p.Domains) == 0 {
		return true
	}
	if len(domains) == 0 {
		return false
	}
	for _, want := range domains {
		if slices.Contains(p.Domains, want) {
			return true
		}
	}
	return false
}

// Clone returns a deep copy of the principal so callers cannot mutate shared state.
func (p *AuthPrincipal) Clone() *AuthPrincipal {
	if p == nil {
		return nil
	}
	cp := *p
	cp.Domains = cloneStringSlice(p.Domains)
	return &cp
}

// TokenMetadata is the safe public representation of a managed token.
// It never contains plaintext token material or SHA-256 hashes.
type TokenMetadata struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	Role       AuthRole   `json:"role"`
	Domains    []string   `json:"domains,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	Revoked    bool       `json:"revoked"`
}

// CreateTokenInput describes a request to mint a new managed API token.
type CreateTokenInput struct {
	Name      string
	Role      AuthRole
	Domains   []string
	ExpiresAt *time.Time
}

// CreatedToken carries the one-time plaintext token alongside its safe metadata.
type CreatedToken struct {
	Token    string
	Metadata TokenMetadata
}

type tokenRecord struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Prefix     string `json:"prefix"`
	HashSHA256 string `json:"hash_sha256"`
	hashBytes  [sha256.Size]byte
	Role       AuthRole   `json:"role"`
	Domains    []string   `json:"domains,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	Revoked    bool       `json:"revoked"`
}

func (r *tokenRecord) metadata() TokenMetadata {
	return TokenMetadata{
		ID:         r.ID,
		Name:       r.Name,
		Prefix:     r.Prefix,
		Role:       r.Role,
		Domains:    cloneStringSlice(r.Domains),
		CreatedAt:  r.CreatedAt,
		ExpiresAt:  cloneTimePtr(r.ExpiresAt),
		LastUsedAt: cloneTimePtr(r.LastUsedAt),
		Revoked:    r.Revoked,
	}
}

func (r *tokenRecord) isActive(now time.Time) bool {
	if r.Revoked {
		return false
	}
	if r.ExpiresAt != nil && !now.Before(*r.ExpiresAt) {
		return false
	}
	return true
}

type tokenStoreFile struct {
	Version int           `json:"version"`
	Tokens  []tokenRecord `json:"tokens"`
}

// TokenStore manages SHA-256 hashed scoped API tokens persisted atomically to tokens.json.
//
// Lock ordering: persistMu MUST always be acquired before mu. Never acquire
// persistMu while holding mu. Disk I/O (Load/writeFileAtomic) runs under
// persistMu only so read paths (Authenticate, HasActiveTokens, List) under
// mu.RLock never stall on slow USB flash fsync operations.
type TokenStore struct {
	persistMu     sync.Mutex
	mu            sync.RWMutex
	filePath      string
	records       []tokenRecord
	lastPersisted map[string]time.Time
	onChange      func()
	nowFn         func() time.Time
	chmodFn       func(*os.File, os.FileMode) error
	syncFileFn    func(*os.File) error
	syncDirFn     func(string) error
}

// NewTokenStore creates a TokenStore backed by <configDir>/tokens.json.
// When configDir is empty, DefaultAuthTokensConfigDir is used.
func NewTokenStore(configDir string) *TokenStore {
	if configDir == "" {
		configDir = DefaultAuthTokensConfigDir
	}
	return &TokenStore{
		filePath:      filepath.Join(configDir, AuthTokensConfigFile),
		records:       make([]tokenRecord, 0),
		lastPersisted: make(map[string]time.Time),
		nowFn:         time.Now,
	}
}

func (s *TokenStore) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn().UTC()
	}
	return time.Now().UTC()
}

// SetOnChange registers a callback invoked outside all TokenStore locks after
// a token is successfully created or revoked. Passing nil clears the callback.
func (s *TokenStore) SetOnChange(fn func()) {
	s.mu.Lock()
	s.onChange = fn
	s.mu.Unlock()
}

func (s *TokenStore) notifyOnChange() {
	s.mu.RLock()
	fn := s.onChange
	s.mu.RUnlock()
	if fn != nil {
		fn()
	}
}

// NextExpiration returns the earliest future expiration timestamp among all
// active (non-revoked, non-expired) managed tokens.
func (s *TokenStore) NextExpiration() (time.Time, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	now := s.now()
	var earliest time.Time
	found := false
	for i := range s.records {
		rec := &s.records[i]
		if rec.ExpiresAt == nil || !rec.isActive(now) {
			continue
		}
		if !found || rec.ExpiresAt.Before(earliest) {
			earliest = *rec.ExpiresAt
			found = true
		}
	}
	return earliest, found
}

// Load reads persisted token records from disk. A missing file starts cleanly with zero tokens.
func (s *TokenStore) Load() error {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	// #nosec G304 -- filePath is constructed from the configured plugin config directory and fixed filename.
	data, err := os.ReadFile(s.filePath)
	if err != nil {
		if os.IsNotExist(err) {
			s.mu.Lock()
			s.records = make([]tokenRecord, 0)
			s.lastPersisted = make(map[string]time.Time)
			s.mu.Unlock()
			return nil
		}
		return fmt.Errorf("reading auth tokens file: %w", err)
	}

	var file tokenStoreFile
	if err := json.Unmarshal(data, &file); err != nil {
		return fmt.Errorf("parsing auth tokens file: %w", err)
	}

	if file.Version != tokenStoreFormatVersion && (file.Version != 0 || len(file.Tokens) > 0) {
		return fmt.Errorf("unsupported auth tokens file version %d in %s", file.Version, s.filePath)
	}

	records := make([]tokenRecord, 0, len(file.Tokens))
	seenIDs := make(map[string]struct{}, len(file.Tokens))
	lastPersisted := make(map[string]time.Time, len(file.Tokens))
	for _, rec := range file.Tokens {
		if rec.ID == "" {
			return fmt.Errorf("invalid token record in %s: empty id", s.filePath)
		}
		if _, dup := seenIDs[rec.ID]; dup {
			return fmt.Errorf("duplicate token id %q in %s", rec.ID, s.filePath)
		}
		seenIDs[rec.ID] = struct{}{}

		rec.HashSHA256 = strings.ToLower(rec.HashSHA256)
		if len(rec.HashSHA256) != sha256.Size*2 {
			return fmt.Errorf("invalid token hash length for id %q in %s", rec.ID, s.filePath)
		}
		decodedHash, err := hex.DecodeString(rec.HashSHA256)
		if err != nil || len(decodedHash) != sha256.Size {
			return fmt.Errorf("invalid token hash encoding for id %q in %s", rec.ID, s.filePath)
		}
		copy(rec.hashBytes[:], decodedHash)

		if !rec.Role.IsValid() {
			return fmt.Errorf("invalid token role %q for id %q in %s", rec.Role, rec.ID, s.filePath)
		}
		domains, err := validateTokenDomains(rec.Role, rec.Domains)
		if err != nil {
			return fmt.Errorf("invalid token domains for id %q in %s: %w", rec.ID, s.filePath, err)
		}
		rec.Domains = domains

		rec.CreatedAt = rec.CreatedAt.UTC()
		if rec.ExpiresAt != nil {
			t := rec.ExpiresAt.UTC()
			rec.ExpiresAt = &t
		}
		if rec.LastUsedAt != nil {
			t := rec.LastUsedAt.UTC()
			rec.LastUsedAt = &t
			lastPersisted[rec.ID] = t
		}
		records = append(records, rec)
	}

	s.mu.Lock()
	s.records = records
	s.lastPersisted = lastPersisted
	s.mu.Unlock()
	return nil
}

// Create validates input, generates a new cryptographically random uma_ token,
// persists its SHA-256 hash atomically, and returns the plaintext token once.
func (s *TokenStore) Create(input CreateTokenInput) (*CreatedToken, error) {
	name, err := validateTokenName(input.Name)
	if err != nil {
		return nil, err
	}
	if !input.Role.IsValid() {
		return nil, ErrInvalidTokenRole
	}

	domains, err := validateTokenDomains(input.Role, input.Domains)
	if err != nil {
		return nil, err
	}

	changed := false
	defer func() {
		if changed {
			s.notifyOnChange()
		}
	}()

	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	s.mu.RLock()
	now := s.now()

	var expiresAt *time.Time
	if input.ExpiresAt != nil {
		exp := input.ExpiresAt.UTC()
		if !exp.After(now) {
			s.mu.RUnlock()
			return nil, ErrInvalidTokenExpiry
		}
		expiresAt = &exp
	}

	for i := range s.records {
		if s.records[i].isActive(now) && strings.EqualFold(s.records[i].Name, name) {
			s.mu.RUnlock()
			return nil, ErrDuplicateTokenName
		}
	}

	plaintext, err := generateTokenPlaintext()
	if err != nil {
		s.mu.RUnlock()
		return nil, fmt.Errorf("generating token secret: %w", err)
	}
	id, err := s.generateUniqueIDLocked()
	if err != nil {
		s.mu.RUnlock()
		return nil, fmt.Errorf("generating token id: %w", err)
	}

	hashSum := sha256.Sum256([]byte(plaintext))
	rec := tokenRecord{
		ID:         id,
		Name:       name,
		Prefix:     plaintext[:tokenDisplayPrefixLen],
		HashSHA256: hex.EncodeToString(hashSum[:]),
		hashBytes:  hashSum,
		Role:       input.Role,
		Domains:    domains,
		CreatedAt:  now,
		ExpiresAt:  expiresAt,
		Revoked:    false,
	}

	snapshot := append(s.snapshotRecordsLocked(), rec)
	meta := rec.metadata()
	s.mu.RUnlock()

	if err := s.writeFileAtomic(snapshot); err != nil {
		return nil, fmt.Errorf("persisting auth tokens: %w", err)
	}

	s.mu.Lock()
	s.records = append(s.records, rec)
	s.mu.Unlock()
	changed = true

	return &CreatedToken{
		Token:    plaintext,
		Metadata: meta,
	}, nil
}

// List returns safe metadata copies for all stored tokens (never plaintext or hashes).
func (s *TokenStore) List() []TokenMetadata {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]TokenMetadata, len(s.records))
	for i := range s.records {
		out[i] = s.records[i].metadata()
	}
	return out
}

// Get returns safe metadata for a single token by ID (never plaintext or hashes).
func (s *TokenStore) Get(id string) (*TokenMetadata, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for i := range s.records {
		if s.records[i].ID == id {
			meta := s.records[i].metadata()
			return &meta, true
		}
	}
	return nil, false
}

// HasActiveTokens reports whether at least one non-revoked, non-expired token exists.
func (s *TokenStore) HasActiveTokens() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	now := s.now()
	for i := range s.records {
		if s.records[i].isActive(now) {
			return true
		}
	}
	return false
}

// ActiveAdminCount returns the number of active (non-revoked, non-expired) admin tokens.
func (s *TokenStore) ActiveAdminCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.activeAdminCountLocked(s.now())
}

func (s *TokenStore) activeAdminCountLocked(now time.Time) int {
	count := 0
	for i := range s.records {
		if s.records[i].Role == AuthRoleAdmin && s.records[i].isActive(now) {
			count++
		}
	}
	return count
}

// Authenticate verifies a presented bearer token against all stored SHA-256 hashes
// in constant time without early exit. On a match for an active token, it updates
// LastUsedAt in memory and persists it on first use or when at least one minute has
// elapsed since the last persisted timestamp.
func (s *TokenStore) Authenticate(presented string) (*AuthPrincipal, bool) {
	if presented == "" {
		return nil, false
	}

	sum := sha256.Sum256([]byte(presented))

	s.mu.RLock()
	now := s.now()
	var matchedID string
	var principal *AuthPrincipal

	for i := range s.records {
		rec := &s.records[i]
		eq := subtle.ConstantTimeCompare(sum[:], rec.hashBytes[:])
		if eq == 1 && rec.isActive(now) {
			matchedID = rec.ID
			principal = &AuthPrincipal{
				ID:      rec.ID,
				Name:    rec.Name,
				Role:    rec.Role,
				Domains: cloneStringSlice(rec.Domains),
				Legacy:  false,
				Source:  AuthSourceManagedToken,
			}
			// Continue scanning all records to prevent timing side-channels.
		}
	}
	s.mu.RUnlock()

	if principal == nil {
		return nil, false
	}

	s.recordLastUsed(matchedID, now)
	return principal, true
}

func (s *TokenStore) recordLastUsed(id string, now time.Time) {
	shouldPersist := false

	s.mu.Lock()
	idx := -1
	for i := range s.records {
		if s.records[i].ID == id {
			idx = i
			break
		}
	}
	if idx >= 0 && s.records[idx].isActive(now) {
		usedAt := now
		s.records[idx].LastUsedAt = &usedAt

		prevPersisted, hasPersisted := s.lastPersisted[id]
		if !hasPersisted || now.Sub(prevPersisted) >= lastUsedPersistMinInterval {
			// Advance lastPersisted before releasing mu so concurrent requests
			// and failed writes on a read-only /boot flash stay throttled.
			s.lastPersisted[id] = usedAt
			shouldPersist = true
		}
	}
	s.mu.Unlock()

	if !shouldPersist {
		return
	}

	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	s.mu.RLock()
	snapshot := s.snapshotRecordsLocked()
	s.mu.RUnlock()

	if err := s.writeFileAtomic(snapshot); err != nil {
		logger.Warning("Auth: failed to persist token last_used_at for %s: %v", id, err)
	}
}

// Revoke marks a managed token as revoked and persists the change atomically.
// Revoking an already revoked token is idempotent. If legacyAPITokenConfigured is
// false and revoking this token would remove the last active non-expired admin
// token, ErrLastAdminToken is returned without mutating the store.
func (s *TokenStore) Revoke(id string, legacyAPITokenConfigured bool) (*TokenMetadata, error) {
	changed := false
	defer func() {
		if changed {
			s.notifyOnChange()
		}
	}()

	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	s.mu.RLock()
	idx := -1
	for i := range s.records {
		if s.records[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		s.mu.RUnlock()
		return nil, ErrTokenNotFound
	}

	rec := &s.records[idx]
	if rec.Revoked {
		meta := rec.metadata()
		s.mu.RUnlock()
		return &meta, nil
	}

	now := s.now()
	if !legacyAPITokenConfigured && rec.Role == AuthRoleAdmin && rec.isActive(now) {
		if s.activeAdminCountLocked(now) <= 1 {
			s.mu.RUnlock()
			return nil, ErrLastAdminToken
		}
	}

	snapshot := s.snapshotRecordsLocked()
	snapshot[idx].Revoked = true
	s.mu.RUnlock()

	if err := s.writeFileAtomic(snapshot); err != nil {
		return nil, fmt.Errorf("persisting auth token revocation: %w", err)
	}

	s.mu.Lock()
	if idx < len(s.records) && s.records[idx].ID == id {
		s.records[idx].Revoked = true
	} else {
		for i := range s.records {
			if s.records[i].ID == id {
				s.records[i].Revoked = true
				idx = i
				break
			}
		}
	}
	meta := s.records[idx].metadata()
	s.mu.Unlock()
	changed = true

	return &meta, nil
}

func (s *TokenStore) snapshotRecordsLocked() []tokenRecord {
	out := make([]tokenRecord, len(s.records))
	for i := range s.records {
		rec := s.records[i]
		rec.Domains = cloneStringSlice(rec.Domains)
		rec.ExpiresAt = cloneTimePtr(rec.ExpiresAt)
		rec.LastUsedAt = cloneTimePtr(rec.LastUsedAt)
		out[i] = rec
	}
	return out
}

func (s *TokenStore) writeFileAtomic(records []tokenRecord) error {
	payload := tokenStoreFile{
		Version: tokenStoreFormatVersion,
		Tokens:  records,
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling auth tokens: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(s.filePath)
	// #nosec G301 -- plugin config directory requires 0750 permissions matching existing stores.
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("creating auth tokens directory: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".tokens-*.tmp")
	if err != nil {
		return fmt.Errorf("creating temp auth tokens file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("writing temp auth tokens file: %w", err)
	}

	chmod := s.chmodFn
	if chmod == nil {
		chmod = (*os.File).Chmod
	}
	if err := chmod(tmp, 0o600); err != nil {
		if isTolerableChmodError(err) {
			logger.Debug("Auth: unable to set mode 0600 on %s (tolerable on FAT32): %v", tmpPath, err)
		} else {
			_ = tmp.Close()
			return fmt.Errorf("setting permissions on auth tokens file: %w", err)
		}
	}

	syncFile := s.syncFileFn
	if syncFile == nil {
		syncFile = (*os.File).Sync
	}
	if err := syncFile(tmp); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("syncing temp auth tokens file: %w", err)
	}

	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing temp auth tokens file: %w", err)
	}

	if err := os.Rename(tmpPath, s.filePath); err != nil {
		return fmt.Errorf("renaming auth tokens file: %w", err)
	}
	cleanup = false

	syncDir := s.syncDirFn
	if syncDir == nil {
		syncDir = syncTokenParentDir
	}
	if err := syncDir(dir); err != nil {
		logger.Debug("Auth: unable to sync directory %s (tolerable on unsupported filesystems): %v", dir, err)
	}

	return nil
}

func isTolerableChmodError(err error) bool {
	return errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP)
}

func syncTokenParentDir(dir string) error {
	// #nosec G304 -- dir is filepath.Dir of the configured tokens.json path.
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

func validateTokenName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > maxTokenNameLen {
		return "", ErrInvalidTokenName
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", ErrInvalidTokenName
		}
	}
	return name, nil
}

func validateTokenDomains(role AuthRole, domains []string) ([]string, error) {
	if len(domains) == 0 {
		return nil, nil
	}
	if role != AuthRoleOperator {
		return nil, ErrDomainsNotAllowed
	}
	seen := make(map[string]struct{}, len(domains))
	out := make([]string, 0, len(domains))
	for _, raw := range domains {
		d := strings.TrimSpace(raw)
		if !IsCanonicalAuthDomain(d) {
			return nil, fmt.Errorf("%w: %q", ErrInvalidTokenDomain, raw)
		}
		if _, dup := seen[d]; dup {
			continue
		}
		seen[d] = struct{}{}
		out = append(out, d)
	}
	sort.Strings(out)
	return out, nil
}

func generateTokenPlaintext() (string, error) {
	buf := make([]byte, tokenRandomBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return TokenPrefix + base64.RawURLEncoding.EncodeToString(buf), nil
}

func (s *TokenStore) generateUniqueIDLocked() (string, error) {
	buf := make([]byte, tokenIDRandomBytes)
	for range 16 {
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		candidate := "tok_" + hex.EncodeToString(buf)
		exists := false
		for i := range s.records {
			if s.records[i].ID == candidate {
				exists = true
				break
			}
		}
		if !exists {
			return candidate, nil
		}
	}
	return "", errors.New("failed to allocate unique token ID")
}

func cloneStringSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
}
