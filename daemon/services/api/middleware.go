package api

import (
	"bufio"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
	"golang.org/x/time/rate"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

func corsMiddleware(allowedOrigin string) mux.MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Only set CORS headers when explicitly configured.
			// When no origin is set, cross-origin browser requests are blocked
			// by default (same-origin policy). Non-browser clients are unaffected.
			if allowedOrigin != "" {
				w.Header().Set("Access-Control-Allow-Origin", allowedOrigin)
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
			}

			if r.Method == "OPTIONS" {
				w.WriteHeader(http.StatusOK)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// healthPath is exempt from authentication so that external uptime monitoring
// keeps working without embedding a credential. It reports only liveness.
const healthPath = "/api/v1/health"

// swaggerPathPrefix is exempt because the Swagger UI is a browser page that
// cannot attach an Authorization header when fetching its own doc.json.
// Protecting it would leave the documentation UI permanently broken rather
// than merely gated. It serves the API schema — which is public in the
// repository — and no system data.
//
// The trailing slash matches the route registered in setupRoutes. Bare
// "/swagger" matches no route, so middleware never runs for it and it 404s
// like any other unknown path. If a redirect from "/swagger" is ever added,
// exempt that exact path here too — otherwise the redirect starts returning
// 401 as soon as a token is configured.
const swaggerPathPrefix = "/swagger/"

// isAuthExempt reports whether a path bypasses authentication. See healthPath
// and swaggerPathPrefix for why each is exempt.
func isAuthExempt(u *url.URL) bool {
	if u == nil {
		return false
	}
	return u.Path == healthPath || strings.HasPrefix(u.Path, swaggerPathPrefix)
}

// isAuthAPIPath reports whether the URL targets an /api/v1/auth/* endpoint
// whose responses (including middleware-rejected 401/403) must carry no-store headers.
func isAuthAPIPath(u *url.URL) bool {
	return u != nil && strings.HasPrefix(u.Path, "/api/v1/auth/")
}

// isMCPPath reports whether the URL targets a Streamable HTTP MCP endpoint.
func isMCPPath(u *url.URL) bool {
	if u == nil {
		return false
	}
	return u.Path == mcpStatelessPath || u.Path == "/mcp" || strings.HasPrefix(u.Path, "/mcp/")
}

// isMCPConnectSecretExempt reports whether u.Path is the exact single-segment
// path "/mcp/<secret>" matching expectedSecret in constant time without leaking
// the configured secret's length.
//
// Security note: MCP_CONNECT_SECRET enables header-free access to the MCP
// endpoint only (it is not equivalent to API_TOKEN and never grants access to
// REST API routes). Because the secret is carried in the URL path, it acts as a
// reusable bearer credential that may be stored in client configs or proxy logs
// and exposed on the wire over plain HTTP; use HTTPS for remote connections and
// enable read_only mode (or per-tool policies) if connected AI clients should
// not invoke state-changing MCP tools.
func isMCPConnectSecretExempt(u *url.URL, expectedSecret []byte) bool {
	if u == nil || len(expectedSecret) == 0 || !strings.HasPrefix(u.Path, "/mcp/") {
		return false
	}
	seg := strings.TrimPrefix(u.Path, "/mcp/")
	if seg == "" || strings.Contains(seg, "/") {
		return false
	}
	segHash := sha256.Sum256([]byte(seg))
	expectedHash := sha256.Sum256(expectedSecret)
	return subtle.ConstantTimeCompare(segHash[:], expectedHash[:]) == 1
}

// redactMCPPath replaces any credential segment after "/mcp/" with "/mcp/<redacted>"
// so secret connect URLs (and near-miss typos) never appear in request or error logs.
func redactMCPPath(path string) string {
	if strings.HasPrefix(path, "/mcp/") && len(path) > len("/mcp/") {
		return "/mcp/<redacted>"
	}
	return path
}

// redactLogPath redacts both /mcp/<secret> segments and any standalone uma_ tokens
// that a misconfigured client may accidentally include in a request URL path.
func redactLogPath(path string) string {
	return lib.Redact(redactMCPPath(path))
}

// mcpRejectionLogLimiter rate-limits info-level MCP rejection logs so a
// misconfigured polling client cannot flood the log file.
var mcpRejectionLogLimiter = rate.NewLimiter(rate.Every(5*time.Second), 5)

func logMCPRejection(category, method, path string) {
	if mcpRejectionLogLimiter.Allow() {
		logger.Info("MCP connection rejected: category=%s method=%s path=%s", category, method, redactMCPPath(path))
	}
}

// authMiddleware requires "Authorization: Bearer <token>" on every request when
// an API token is configured, except for the health endpoint and the Swagger UI
// (see isAuthExempt). When the token is empty the middleware is a no-op, so
// existing unauthenticated installs behave exactly as before after an upgrade.
//
// CORS preflights never reach this middleware: corsMiddleware runs earlier and
// short-circuits OPTIONS. That matters because browsers do not send
// Authorization on a preflight, so requiring it here would break legitimate
// cross-origin clients.
// authMiddlewareWithStore enforces bearer authentication whenever either the
// legacy API_TOKEN is configured or the managed token store has at least one
// active (non-revoked, non-expired) token. It attaches the verified
// domain.AuthPrincipal to the request context for downstream RBAC and MCP layers.
func authMiddlewareWithStore(token, mcpConnectSecret string, tokenStoreFn func() *domain.TokenStore) mux.MiddlewareFunc {
	expected := []byte(strings.TrimSpace(token))
	var expectedHash [sha256.Size]byte
	if len(expected) > 0 {
		expectedHash = sha256.Sum256(expected)
	}
	expectedSecret := []byte(strings.TrimSpace(mcpConnectSecret))

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL != nil && strings.HasPrefix(r.URL.Path, "/mcp/") && r.URL.Path != "/mcp/" {
				if isMCPConnectSecretExempt(r.URL, expectedSecret) {
					principal := &domain.AuthPrincipal{
						Role:   domain.AuthRoleAdmin,
						Legacy: true,
						Source: domain.AuthSourceMCPConnectSecret,
					}
					next.ServeHTTP(w, withAuthPrincipal(r, principal))
					return
				}
				RecordMCPConnectionEvent("not_found")
				logMCPRejection("not_found", r.Method, r.URL.Path)
				http.NotFound(w, r)
				return
			}

			var store *domain.TokenStore
			if tokenStoreFn != nil {
				store = tokenStoreFn()
			}
			authActive := len(expected) > 0 || (store != nil && store.HasActiveTokens())
			if !authActive {
				next.ServeHTTP(w, r)
				return
			}

			if isAuthExempt(r.URL) {
				next.ServeHTTP(w, r)
				return
			}

			presented := bearerToken(r)
			if len(expected) > 0 && presented != "" {
				presentedHash := sha256.Sum256([]byte(presented))
				if subtle.ConstantTimeCompare(presentedHash[:], expectedHash[:]) == 1 {
					principal := &domain.AuthPrincipal{
						Role:   domain.AuthRoleAdmin,
						Legacy: true,
						Source: domain.AuthSourceLegacyAPIToken,
					}
					next.ServeHTTP(w, withAuthPrincipal(r, principal))
					return
				}
			}

			if store != nil && presented != "" {
				if principal, ok := store.Authenticate(presented); ok {
					next.ServeHTTP(w, withAuthPrincipal(r, principal))
					return
				}
			}

			safePath := redactLogPath(r.URL.Path)
			if isMCPPath(r.URL) {
				RecordMCPConnectionEvent("auth_rejected")
				logMCPRejection("auth", r.Method, safePath)
			} else {
				logger.Debug("Rejected unauthenticated request: %s %s", r.Method, safePath)
			}
			if isAuthAPIPath(r.URL) {
				setAuthNoCacheHeaders(w)
			}
			w.Header().Set("WWW-Authenticate", authWWWAuthenticateHeader)
			respondJSON(w, http.StatusUnauthorized, map[string]string{"error": "Unauthorized"})
		})
	}
}

// bearerToken extracts the credential from an Authorization header. It returns
// an empty string when the header is absent or is not a Bearer credential; the
// caller's constant-time comparison then rejects it.
func bearerToken(r *http.Request) string {
	const prefix = "Bearer "
	header := r.Header.Get("Authorization")
	if len(header) < len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return ""
	}
	return strings.TrimSpace(header[len(prefix):])
}

// statusRecorder wraps http.ResponseWriter to capture the response status code.
// It preserves the http.Hijacker and http.Flusher interfaces and supports
// http.ResponseController unwrapping so WebSocket upgrades and MCP SSE streams work.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

// Flush delegates to the underlying ResponseWriter when it implements http.Flusher,
// enabling immediate delivery of SSE headers and chunks for streaming endpoints.
func (sr *statusRecorder) Flush() {
	if f, ok := sr.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap returns the underlying ResponseWriter so http.ResponseController can
// reach the connection for Flush, SetReadDeadline, and SetWriteDeadline.
func (sr *statusRecorder) Unwrap() http.ResponseWriter {
	return sr.ResponseWriter
}

// Hijack delegates to the underlying ResponseWriter's Hijack method
// so that WebSocket upgrades (which require http.Hijacker) continue to work.
func (sr *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := sr.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, fmt.Errorf("underlying ResponseWriter does not implement http.Hijacker")
}

func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		logger.Debug("%s %s %d %v", r.Method, redactLogPath(r.URL.Path), rec.status, time.Since(start))
	})
}

func recoveryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if err := recover(); err != nil {
				if err == http.ErrAbortHandler {
					panic(http.ErrAbortHandler)
				}
				logger.LogPanicWithStack("HTTP handler", err)
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// securityHeadersMiddleware adds standard security headers to every response.
func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-XSS-Protection", "1; mode=block")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("Permissions-Policy", "geolocation=(), camera=(), microphone=()")

		// Swagger UI requires inline scripts/styles; use a relaxed CSP for it.
		csp := "default-src 'self'"
		if r.URL != nil && (r.URL.Path == "/swagger" || strings.HasPrefix(r.URL.Path, "/swagger/")) {
			csp = "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'"
		}
		w.Header().Set("Content-Security-Policy", csp)

		next.ServeHTTP(w, r)
	})
}

// bodySizeLimitMiddleware limits the maximum request body size to prevent
// memory exhaustion attacks (CWE-770).
const maxRequestBodySize int64 = 1 * 1024 * 1024 // 1 MB

func bodySizeLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodySize)
		}
		next.ServeHTTP(w, r)
	})
}

// Rate limiting is per-client (keyed by source IP) rather than a single global
// bucket. The agent is a LAN-only appliance whose clients legitimately burst:
// the Home Assistant integration fetches 20-30 endpoints in parallel on every
// coordinator refresh (and retries rate-limited ones, amplifying the startup
// burst), the Web UI fires many requests per page load, and MCP/AI clients
// issue bursts of tool calls. A single global bucket (the previous 10 req/s,
// burst 20) let one client's burst throttle every other client and returned
// HTTP 429 on endpoints such as /unassigned, so their entities never appeared
// in Home Assistant.
//
// Giving each client IP its own bucket guarantees that legitimate LAN clients
// are never rate-limited by each other; the only way to be throttled is for a
// single client to exceed its own generous allowance — i.e. a genuine runaway
// loop — which the per-client cap still contains. Steady-state load per client
// is well under 1 req/s, so the limits below are sized for burst headroom.
const (
	rateLimitPerSecond = 50
	rateLimitBurst     = 100

	// rateLimiterClientTTL is how long an idle client's bucket is retained
	// before being swept, bounding memory for transient clients.
	rateLimiterClientTTL = 10 * time.Minute
	// rateLimiterCleanupInterval is the minimum gap between idle-bucket sweeps.
	rateLimiterCleanupInterval = time.Minute
)

// clientBucket is a single client's token bucket plus its last-seen time.
type clientBucket struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// perClientRateLimiter rate-limits each client (keyed by source IP) with its
// own token bucket so that one client's burst can never throttle another. Idle
// buckets are swept opportunistically to bound memory; no background goroutine
// is needed, which keeps construction side-effect-free.
type perClientRateLimiter struct {
	mu          sync.Mutex
	clients     map[string]*clientBucket
	rate        rate.Limit
	burst       int
	clock       func() time.Time
	lastCleanup time.Time
}

func newPerClientRateLimiter(r rate.Limit, burst int) *perClientRateLimiter {
	return &perClientRateLimiter{
		clients: make(map[string]*clientBucket),
		rate:    r,
		burst:   burst,
		clock:   time.Now,
	}
}

// allow reports whether a request from the given client key may proceed,
// consuming a token from that client's bucket. It also sweeps idle buckets at
// most once per rateLimiterCleanupInterval.
func (p *perClientRateLimiter) allow(key string) bool {
	p.mu.Lock()
	now := p.clock()
	if now.Sub(p.lastCleanup) >= rateLimiterCleanupInterval {
		for k, b := range p.clients {
			if now.Sub(b.lastSeen) > rateLimiterClientTTL {
				delete(p.clients, k)
			}
		}
		p.lastCleanup = now
	}
	b, ok := p.clients[key]
	if !ok {
		b = &clientBucket{limiter: rate.NewLimiter(p.rate, p.burst)}
		p.clients[key] = b
	}
	b.lastSeen = now
	limiter := b.limiter
	p.mu.Unlock()
	return limiter.Allow()
}

// clientKey extracts the client IP from a RemoteAddr ("host:port"), falling
// back to the raw value when it carries no port.
func clientKey(remoteAddr string) string {
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		return host
	}
	return remoteAddr
}

// rateLimitMiddleware applies a per-client rate limit to incoming requests to
// mitigate denial-of-service and brute-force abuse without throttling
// legitimate LAN clients against one another.
func rateLimitMiddleware(p *perClientRateLimiter) mux.MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := clientKey(r.RemoteAddr)
			if !p.allow(key) {
				// Log rejections so clients hitting the limit are diagnosable;
				// rate-limited requests short-circuit before loggingMiddleware.
				logger.Debug("Rate limit exceeded for client %s: %s %s", key, r.Method, redactLogPath(r.URL.Path))
				http.Error(w, http.StatusText(http.StatusTooManyRequests), http.StatusTooManyRequests)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// writesLockedMessage explains why a write was refused and how to unlock it.
const writesLockedMessage = "Write access is disabled because no API token is configured. " +
	"Set API_TOKEN in the plugin settings (or the API_TOKEN environment variable) " +
	"and send it as 'Authorization: Bearer <token>'."

// writeLockMiddlewareDynamic evaluates isLocked per request so creating or
// revoking managed tokens updates network write-lock behavior immediately.
// Safe methods pass, so monitoring clients keep working. MCP paths pass because
// every MCP message is a POST; the MCP server locks its write tools instead.
func writeLockMiddlewareDynamic(isLocked func() bool) mux.MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions || isMCPPath(r.URL) {
				next.ServeHTTP(w, r)
				return
			}
			if isLocked == nil || !isLocked() {
				next.ServeHTTP(w, r)
				return
			}
			if isAuthAPIPath(r.URL) {
				setAuthNoCacheHeaders(w)
			}
			respondJSON(w, http.StatusForbidden, map[string]string{"error": writesLockedMessage})
		})
	}
}

// csrfMiddleware validates the Origin header on state-changing requests to
// prevent cross-site request forgery. Non-browser clients that don't send
// an Origin header are allowed through.
func csrfMiddleware(allowedOrigin string) mux.MiddlewareFunc {
	// Normalize empty origin to wildcard, consistent with corsMiddleware.
	if allowedOrigin == "" {
		allowedOrigin = "*"
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Only check state-changing methods
			if r.Method == "GET" || r.Method == "HEAD" || r.Method == "OPTIONS" {
				next.ServeHTTP(w, r)
				return
			}

			origin := r.Header.Get("Origin")
			if origin == "" {
				// Non-browser clients (curl, API tools) don't send Origin
				next.ServeHTTP(w, r)
				return
			}

			// Parse and validate origin
			parsed, err := url.Parse(origin)
			if err != nil {
				if isMCPPath(r.URL) {
					RecordMCPConnectionEvent("origin_rejected")
					logMCPRejection("origin", r.Method, r.URL.Path)
				}
				respondJSON(w, http.StatusForbidden, map[string]string{"error": "Forbidden: invalid origin"})
				return
			}

			if allowedOrigin != "*" {
				// Strict mode: origin must match configured value
				if origin == allowedOrigin {
					next.ServeHTTP(w, r)
					return
				}
				if isMCPPath(r.URL) {
					RecordMCPConnectionEvent("origin_rejected")
					logMCPRejection("origin", r.Method, r.URL.Path)
				}
				respondJSON(w, http.StatusForbidden, map[string]string{"error": "Forbidden: origin not allowed"})
				return
			}

			// Wildcard mode: verify origin matches request origin (scheme + host + port)
			// to prevent drive-by CSRF from external websites.
			originScheme := parsed.Scheme
			originHostPort := parsed.Host // includes port if present

			requestScheme := "http"
			if r.TLS != nil {
				requestScheme = "https"
			}
			requestHostPort := r.Host

			// Exact origin match (scheme, host, and port)
			if originScheme == requestScheme && originHostPort == requestHostPort {
				next.ServeHTTP(w, r)
				return
			}

			// Allow localhost aliases to match each other only if scheme and port also match
			originHost := parsed.Hostname()
			requestHost := stripHostPort(r.Host)
			if isLocalhost(originHost) && isLocalhost(requestHost) {
				// Both are localhost variants, now verify scheme and port match
				originPort := parsed.Port()
				if originPort == "" {
					if originScheme == "https" {
						originPort = "443"
					} else {
						originPort = "80"
					}
				}

				requestPort := ""
				if _, port, err := net.SplitHostPort(requestHostPort); err == nil {
					requestPort = port
				} else {
					if requestScheme == "https" {
						requestPort = "443"
					} else {
						requestPort = "80"
					}
				}

				if originScheme == requestScheme && originPort == requestPort {
					next.ServeHTTP(w, r)
					return
				}
			}

			if isMCPPath(r.URL) {
				RecordMCPConnectionEvent("origin_rejected")
				logMCPRejection("origin", r.Method, r.URL.Path)
			}
			respondJSON(w, http.StatusForbidden, map[string]string{"error": "Forbidden: origin not allowed"})
		})
	}
}

// stripHostPort removes the port portion from a host:port string.
// It also normalizes bracketed IPv6 literals without an explicit port so the
// result matches url.URL.Hostname() behavior (e.g. "[::1]" → "::1").
func stripHostPort(hostport string) string {
	host, _, err := net.SplitHostPort(hostport)
	if err == nil {
		return host
	}

	// Handle bracketed IPv6 without port, e.g. "[::1]"
	if strings.HasPrefix(hostport, "[") && strings.HasSuffix(hostport, "]") {
		return hostport[1 : len(hostport)-1]
	}

	return hostport // already just a host
}

// isLocalhost returns true if the host is a loopback address or "localhost".
func isLocalhost(host string) bool {
	switch strings.ToLower(host) {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}
