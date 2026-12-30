package dto

import "time"

// CreateTokenRequest represents the request payload for POST /api/v1/auth/tokens.
type CreateTokenRequest struct {
	Name      string     `json:"name"`
	Role      string     `json:"role"`
	Domains   []string   `json:"domains,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// TokenInfo represents safe metadata for a managed API token.
// Plaintext token secrets and SHA-256 hashes are never included.
type TokenInfo struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	Role       string     `json:"role"`
	Domains    []string   `json:"domains,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	Revoked    bool       `json:"revoked"`
}

// CreateTokenResponse represents the 201 Created response for POST /api/v1/auth/tokens.
// Token holds the plaintext uma_ secret returned exactly once upon creation.
type CreateTokenResponse struct {
	Token string `json:"token"`
	TokenInfo
}

// TokenListResponse represents the response payload for GET /api/v1/auth/tokens.
type TokenListResponse struct {
	Tokens                   []TokenInfo `json:"tokens"`
	LegacyAPITokenConfigured bool        `json:"legacy_api_token_configured"`
}

// RevokeTokenResponse represents the response payload for DELETE /api/v1/auth/tokens/{id}.
type RevokeTokenResponse struct {
	Success   bool      `json:"success"`
	Message   string    `json:"message"`
	Token     TokenInfo `json:"token"`
	Timestamp time.Time `json:"timestamp"`
}

// AuthMeResponse represents the response payload for GET /api/v1/auth/me.
type AuthMeResponse struct {
	ID      string   `json:"id,omitempty"`
	Name    string   `json:"name,omitempty"`
	Role    string   `json:"role"`
	Domains []string `json:"domains,omitempty"`
	Legacy  bool     `json:"legacy"`
}
