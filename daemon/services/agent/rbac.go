package agent

import (
	"context"
	"errors"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/agent/tools"
)

// ErrForbidden indicates that an agent action or preference confirmation is
// outside the authenticated caller's or session's API token scope.
var ErrForbidden = errors.New("forbidden")

type callerPrincipalContextKey struct{}

// WithCallerPrincipal attaches the authenticated caller's AuthPrincipal to ctx
// for agent session scoping and tool-domain enforcement.
func WithCallerPrincipal(ctx context.Context, principal *domain.AuthPrincipal) context.Context {
	if principal == nil {
		return ctx
	}
	return context.WithValue(ctx, callerPrincipalContextKey{}, principal.Clone())
}

// CallerPrincipalFromContext extracts the authenticated caller's AuthPrincipal
// attached via WithCallerPrincipal, or nil when running unauthenticated/STDIO.
func CallerPrincipalFromContext(ctx context.Context) *domain.AuthPrincipal {
	if ctx == nil {
		return nil
	}
	p, ok := ctx.Value(callerPrincipalContextKey{}).(*domain.AuthPrincipal)
	if !ok || p == nil {
		return nil
	}
	return p
}

// principalPermitsTool reports whether principal may invoke tool.
// Unauthenticated/tokenless/STDIO callers (nil or unauthenticated principal)
// and admin principals are permitted. Mutating tools (RiskTier != RiskReadOnly)
// with an empty Domain fail closed and require admin.
func principalPermitsTool(principal *domain.AuthPrincipal, tool tools.Tool) bool {
	if principal == nil || !principal.IsAuthenticated() {
		return true
	}
	if principal.IsAdmin() {
		return true
	}
	if tool.RiskTier != dto.RiskReadOnly {
		if tool.Domain == "" {
			return false
		}
		return principal.CanAccessOperatorDomain(tool.Domain)
	}
	if tool.Domain != "" {
		return principal.CanAccessOperatorDomain(tool.Domain)
	}
	return true
}

func sessionScopePrincipal(sess *dto.AgentSession) *domain.AuthPrincipal {
	if sess == nil || sess.AuthRole == "" {
		return nil
	}
	return &domain.AuthPrincipal{
		Role:    domain.AuthRole(sess.AuthRole),
		Domains: sess.AuthDomains,
		Source:  domain.AuthSourceManagedToken,
	}
}

func scopePermitsTool(ctx context.Context, sess *dto.AgentSession, tool tools.Tool) bool {
	if !principalPermitsTool(sessionScopePrincipal(sess), tool) {
		return false
	}
	return principalPermitsTool(CallerPrincipalFromContext(ctx), tool)
}

func scopePermitsUnknownTool(ctx context.Context, sess *dto.AgentSession) bool {
	if sp := sessionScopePrincipal(sess); sp != nil && sp.IsAuthenticated() && !sp.IsAdmin() {
		return false
	}
	if cp := CallerPrincipalFromContext(ctx); cp != nil && cp.IsAuthenticated() && !cp.IsAdmin() {
		return false
	}
	return true
}
