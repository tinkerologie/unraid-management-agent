package api

import (
	"context"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/auth"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
)

// verifiedCredential is set by the HTTP auth middleware only after a configured
// bearer token or connect secret passes constant-time verification.
type verifiedCredential struct{}

// authPrincipalKey stores the authenticated *domain.AuthPrincipal on the request context.
type authPrincipalKey struct{}

// mcpPrincipalProof wraps *domain.AuthPrincipal in an unexported package-private
// type so caller-controlled headers or JSON can never forge TokenInfo.Extra["principal"].
type mcpPrincipalProof struct {
	principal *domain.AuthPrincipal
}

func withAuthPrincipal(r *http.Request, principal *domain.AuthPrincipal) *http.Request {
	if principal == nil {
		return r
	}
	ctx := context.WithValue(r.Context(), authPrincipalKey{}, principal.Clone())
	if principal.IsAuthenticated() {
		ctx = context.WithValue(ctx, verifiedCredential{}, true)
	}
	return r.WithContext(ctx)
}

// AuthPrincipalFromContext returns a clone of the authenticated principal
// attached to ctx, or nil when the request is unauthenticated.
func AuthPrincipalFromContext(ctx context.Context) *domain.AuthPrincipal {
	if ctx == nil {
		return nil
	}
	p, ok := ctx.Value(authPrincipalKey{}).(*domain.AuthPrincipal)
	if !ok || p == nil {
		return nil
	}
	return p.Clone()
}

// streamAuthorization returns a check that a stream's managed token is still
// active, or nil when the request did not use a managed token.
func (s *Server) streamAuthorization(ctx context.Context) func() bool {
	principal := AuthPrincipalFromContext(ctx)
	if principal == nil || principal.Source != domain.AuthSourceManagedToken {
		return nil
	}
	return func() bool {
		store := s.TokenStore()
		return store != nil && store.IsActive(principal.ID)
	}
}

func hasVerifiedCredential(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	if p := AuthPrincipalFromContext(ctx); p != nil {
		return p.IsAuthenticated()
	}
	verified, _ := ctx.Value(verifiedCredential{}).(bool)
	return verified
}

func verifyMCPRequestCredential(ctx context.Context, _ string, _ *http.Request) (*auth.TokenInfo, error) {
	if !hasVerifiedCredential(ctx) {
		return nil, auth.ErrInvalidToken
	}
	extra := map[string]any{
		"verified": verifiedCredential{},
	}
	if principal := AuthPrincipalFromContext(ctx); principal != nil {
		extra["principal"] = mcpPrincipalProof{principal: principal}
	}
	return &auth.TokenInfo{Extra: extra}, nil
}

// withMCPRequestCredential bridges our HTTP middleware into the SDK's
// per-message TokenInfo. A session may outlive its initializing request, so
// the MCP tools must read CallToolRequest.Extra, not the session context.
func withMCPRequestCredential(next http.Handler) http.Handler {
	verified := auth.RequireBearerToken(verifyMCPRequestCredential,
		&auth.RequireBearerTokenOptions{AllowMissingExpiration: true},
	)(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hasVerifiedCredential(r.Context()) {
			next.ServeHTTP(w, r)
			return
		}
		// The SDK expects a Bearer header even when the actual accepted
		// credential came from the connect-secret path. Pass a placeholder
		// instead of retaining the configured credential in SDK metadata.
		request := r.Clone(r.Context())
		request.Header.Set("Authorization", "Bearer verified")
		verified.ServeHTTP(w, request)
	})
}

// HasMCPRequestCredential checks the API-issued transport proof attached to an
// individual MCP message. Client-controlled headers and JSON cannot supply it.
func HasMCPRequestCredential(token *auth.TokenInfo) bool {
	if token == nil {
		return false
	}
	_, verified := token.Extra["verified"].(verifiedCredential)
	return verified
}

// MCPRequestPrincipal returns a clone of the API-issued authenticated principal
// attached to an individual MCP message, or nil if absent or untrusted.
func MCPRequestPrincipal(token *auth.TokenInfo) *domain.AuthPrincipal {
	if token == nil {
		return nil
	}
	proof, ok := token.Extra["principal"].(mcpPrincipalProof)
	if !ok || proof.principal == nil {
		return nil
	}
	return proof.principal.Clone()
}
