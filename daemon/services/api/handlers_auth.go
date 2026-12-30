package api

import (
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/gorilla/mux"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

const authWWWAuthenticateHeader = `Bearer realm="unraid-management-agent"`

var authTokenIDRegex = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func setAuthNoCacheHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
}

func (s *Server) legacyAPITokenConfigured() bool {
	return s.ctx != nil && strings.TrimSpace(s.ctx.APIToken) != ""
}

// requireAuthTokenAdmin enforces verified admin bearer authentication on token
// management endpoints. When authentication is inactive (tokenless install),
// rbacMiddleware passes unauthenticated requests through, so this guard
// rejects them with 403 Forbidden even when ALLOW_UNAUTHENTICATED_WRITES=true.
func (s *Server) requireAuthTokenAdmin(w http.ResponseWriter, r *http.Request) bool {
	setAuthNoCacheHeaders(w)
	principal := AuthPrincipalFromContext(r.Context())
	if principal == nil || !principal.IsAdmin() || principal.Source == domain.AuthSourceMCPConnectSecret {
		respondWithError(w, http.StatusForbidden, "Token management requires a verified admin bearer API token")
		return false
	}
	return true
}

func tokenMetadataToDTO(meta domain.TokenMetadata) dto.TokenInfo {
	return dto.TokenInfo{
		ID:         meta.ID,
		Name:       meta.Name,
		Prefix:     meta.Prefix,
		Role:       string(meta.Role),
		Domains:    meta.Domains,
		CreatedAt:  meta.CreatedAt,
		ExpiresAt:  meta.ExpiresAt,
		LastUsedAt: meta.LastUsedAt,
		Revoked:    meta.Revoked,
	}
}

// handleAuthMe godoc
//
//	@Summary		Get current authenticated principal
//	@Description	Returns the effective authorization principal (ID, name, role, optional operator domains, and legacy flag) for the presented bearer token. Requires authentication; returns 401 Unauthorized when unauthenticated.
//	@Tags			Authentication
//	@Produce		json
//	@Security		BearerAuth
//	@Success		200	{object}	dto.AuthMeResponse	"Authenticated principal information"
//	@Failure		401	{object}	dto.Response		"Unauthorized"
//	@Router			/auth/me [get]
func (s *Server) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	setAuthNoCacheHeaders(w)

	principal := AuthPrincipalFromContext(r.Context())
	if principal == nil || !principal.IsAuthenticated() {
		w.Header().Set("WWW-Authenticate", authWWWAuthenticateHeader)
		respondWithError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	respondJSON(w, http.StatusOK, dto.AuthMeResponse{
		ID:      principal.ID,
		Name:    principal.Name,
		Role:    string(principal.Role),
		Domains: principal.Domains,
		Legacy:  principal.Legacy,
	})
}

// handleAuthTokensList godoc
//
//	@Summary		List managed API tokens
//	@Description	Lists metadata for all managed API tokens along with whether the legacy API_TOKEN is configured. Never returns plaintext secrets or SHA-256 hashes. Requires an admin bearer token.
//	@Tags			Authentication
//	@Produce		json
//	@Security		BearerAuth
//	@Success		200	{object}	dto.TokenListResponse	"Managed API token metadata list"
//	@Failure		401	{object}	dto.Response			"Unauthorized"
//	@Failure		403	{object}	dto.Response			"Admin bearer API token required"
//	@Failure		503	{object}	dto.Response			"Token store not initialized"
//	@Router			/auth/tokens [get]
func (s *Server) handleAuthTokensList(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuthTokenAdmin(w, r) {
		return
	}

	store := s.TokenStore()
	if store == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Token store is not initialized")
		return
	}

	list := store.List()
	tokens := make([]dto.TokenInfo, 0, len(list))
	for _, meta := range list {
		tokens = append(tokens, tokenMetadataToDTO(meta))
	}

	respondJSON(w, http.StatusOK, dto.TokenListResponse{
		Tokens:                   tokens,
		LegacyAPITokenConfigured: s.legacyAPITokenConfigured(),
	})
}

// handleAuthTokenCreate godoc
//
//	@Summary		Create a scoped API token
//	@Description	Creates a new SHA-256 hashed managed API token with a role (read_only, operator, or admin), optional operator domain allowlist, and optional future expiration timestamp. Returns the plaintext uma_ token secret exactly once with 201 Created. Requires an admin bearer token.
//	@Tags			Authentication
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			request	body		dto.CreateTokenRequest	true	"Scoped token specification"
//	@Success		201		{object}	dto.CreateTokenResponse	"Created token with one-time plaintext secret"
//	@Failure		400		{object}	dto.Response			"Invalid token request"
//	@Failure		401		{object}	dto.Response			"Unauthorized"
//	@Failure		403		{object}	dto.Response			"Admin bearer API token required"
//	@Failure		413		{object}	dto.Response			"Request body too large"
//	@Failure		503		{object}	dto.Response			"Token store not initialized"
//	@Failure		500		{object}	dto.Response			"Failed to persist API token"
//	@Router			/auth/tokens [post]
func (s *Server) handleAuthTokenCreate(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuthTokenAdmin(w, r) {
		return
	}

	store := s.TokenStore()
	if store == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Token store is not initialized")
		return
	}

	var req dto.CreateTokenRequest
	if !decodeStrictJSON(w, r, &req) {
		return
	}

	created, err := store.Create(domain.CreateTokenInput{
		Name:      req.Name,
		Role:      domain.AuthRole(strings.TrimSpace(req.Role)),
		Domains:   req.Domains,
		ExpiresAt: req.ExpiresAt,
	})
	if err != nil {
		if domain.IsTokenValidationError(err) {
			respondWithError(w, http.StatusBadRequest, err.Error())
			return
		}
		logger.Error("API: Failed to create managed API token: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Failed to create API token")
		return
	}

	logger.Info("API: Created managed API token id=%s name=%q role=%s", created.Metadata.ID, lib.Redact(created.Metadata.Name), created.Metadata.Role)

	respondJSON(w, http.StatusCreated, dto.CreateTokenResponse{
		Token:     created.Token,
		TokenInfo: tokenMetadataToDTO(created.Metadata),
	})
}

// handleAuthTokenRevoke godoc
//
//	@Summary		Revoke a managed API token
//	@Description	Revokes a managed API token by ID. Returns 404 Not Found if the token ID is unknown and 409 Conflict if revoking it would remove the last active non-expired admin token while no legacy API_TOKEN is configured. Requires an admin bearer token.
//	@Tags			Authentication
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id	path		string					true	"Managed API token ID"
//	@Success		200	{object}	dto.RevokeTokenResponse	"Token revoked successfully"
//	@Failure		400	{object}	dto.Response			"Invalid token ID"
//	@Failure		401	{object}	dto.Response			"Unauthorized"
//	@Failure		403	{object}	dto.Response			"Admin bearer API token required"
//	@Failure		404	{object}	dto.Response			"Token not found"
//	@Failure		409	{object}	dto.Response			"Cannot revoke the last active admin token without legacy API_TOKEN"
//	@Failure		503	{object}	dto.Response			"Token store not initialized"
//	@Failure		500	{object}	dto.Response			"Failed to persist token revocation"
//	@Router			/auth/tokens/{id} [delete]
func (s *Server) handleAuthTokenRevoke(w http.ResponseWriter, r *http.Request) {
	if !s.requireAuthTokenAdmin(w, r) {
		return
	}

	store := s.TokenStore()
	if store == nil {
		respondWithError(w, http.StatusServiceUnavailable, "Token store is not initialized")
		return
	}

	id := mux.Vars(r)["id"]
	if !authTokenIDRegex.MatchString(id) {
		respondWithError(w, http.StatusBadRequest, "Invalid token ID format")
		return
	}

	meta, err := store.Revoke(id, s.legacyAPITokenConfigured())
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrTokenNotFound):
			respondWithError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, domain.ErrLastAdminToken):
			respondWithError(w, http.StatusConflict, err.Error())
		default:
			logger.Error("API: Failed to revoke managed API token %s: %v", lib.Redact(id), err)
			respondWithError(w, http.StatusInternalServerError, "Failed to revoke API token")
		}
		return
	}

	logger.Info("API: Revoked managed API token id=%s name=%q role=%s", meta.ID, lib.Redact(meta.Name), meta.Role)

	respondJSON(w, http.StatusOK, dto.RevokeTokenResponse{
		Success:   true,
		Message:   "API token revoked successfully",
		Token:     tokenMetadataToDTO(*meta),
		Timestamp: time.Now().UTC(),
	})
}
