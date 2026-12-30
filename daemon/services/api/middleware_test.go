package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"golang.org/x/time/rate"
)

func TestCorsMiddleware(t *testing.T) {
	handler := corsMiddleware("*")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	t.Run("sets CORS headers", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/test", nil)
		rr := httptest.NewRecorder()

		handler.ServeHTTP(rr, req)

		if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "*" {
			t.Errorf("Access-Control-Allow-Origin = %q, want %q", got, "*")
		}
		if got := rr.Header().Get("Access-Control-Allow-Methods"); got != "GET, POST, PUT, PATCH, DELETE, OPTIONS" {
			t.Errorf("Access-Control-Allow-Methods = %q, want %q", got, "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		}
		if got := rr.Header().Get("Access-Control-Allow-Headers"); got != "Content-Type, Authorization" {
			t.Errorf("Access-Control-Allow-Headers = %q, want %q", got, "Content-Type, Authorization")
		}
	})

	t.Run("handles OPTIONS preflight", func(t *testing.T) {
		req := httptest.NewRequest("OPTIONS", "/test", nil)
		rr := httptest.NewRecorder()

		handler.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Errorf("OPTIONS request returned status %d, want %d", rr.Code, http.StatusOK)
		}
	})

	t.Run("passes through GET request", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/test", nil)
		rr := httptest.NewRecorder()

		handler.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Errorf("GET request returned status %d, want %d", rr.Code, http.StatusOK)
		}
	})

	t.Run("passes through POST request", func(t *testing.T) {
		req := httptest.NewRequest("POST", "/test", nil)
		rr := httptest.NewRecorder()

		handler.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Errorf("POST request returned status %d, want %d", rr.Code, http.StatusOK)
		}
	})

	t.Run("custom origin", func(t *testing.T) {
		h := corsMiddleware("https://example.com")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		req := httptest.NewRequest("GET", "/test", nil)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "https://example.com" {
			t.Errorf("Access-Control-Allow-Origin = %q, want %q", got, "https://example.com")
		}
	})

	t.Run("empty origin omits CORS headers", func(t *testing.T) {
		h := corsMiddleware("")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		req := httptest.NewRequest("GET", "/test", nil)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("Access-Control-Allow-Origin = %q, want empty (no CORS headers when origin unconfigured)", got)
		}
	})
}

func TestLoggingMiddleware(t *testing.T) {
	called := false
	handler := loggingMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))

	t.Run("passes request to next handler", func(t *testing.T) {
		called = false
		req := httptest.NewRequest("GET", "/test", nil)
		rr := httptest.NewRecorder()

		handler.ServeHTTP(rr, req)

		if !called {
			t.Error("Next handler was not called")
		}
		if rr.Code != http.StatusOK {
			t.Errorf("Status code = %d, want %d", rr.Code, http.StatusOK)
		}
	})

	t.Run("handles different HTTP methods", func(t *testing.T) {
		methods := []string{"GET", "POST", "PUT", "DELETE", "PATCH"}
		for _, method := range methods {
			called = false
			req := httptest.NewRequest(method, "/test", nil)
			rr := httptest.NewRecorder()

			handler.ServeHTTP(rr, req)

			if !called {
				t.Errorf("Handler not called for %s method", method)
			}
		}
	})
}

func TestRecoveryMiddleware(t *testing.T) {
	t.Run("recovers from panic", func(t *testing.T) {
		handler := recoveryMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			panic("test panic")
		}))

		req := httptest.NewRequest("GET", "/test", nil)
		rr := httptest.NewRecorder()

		// Should not panic
		handler.ServeHTTP(rr, req)

		if rr.Code != http.StatusInternalServerError {
			t.Errorf("Status code = %d, want %d", rr.Code, http.StatusInternalServerError)
		}
	})

	t.Run("passes through without panic", func(t *testing.T) {
		handler := recoveryMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest("GET", "/test", nil)
		rr := httptest.NewRecorder()

		handler.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Errorf("Status code = %d, want %d", rr.Code, http.StatusOK)
		}
	})

	t.Run("recovers from string panic", func(t *testing.T) {
		handler := recoveryMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			panic("string panic message")
		}))

		req := httptest.NewRequest("GET", "/test", nil)
		rr := httptest.NewRecorder()

		handler.ServeHTTP(rr, req)

		if rr.Code != http.StatusInternalServerError {
			t.Errorf("Status code = %d, want %d", rr.Code, http.StatusInternalServerError)
		}
	})

	t.Run("recovers from error panic", func(t *testing.T) {
		handler := recoveryMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			panic("error: something went wrong")
		}))

		req := httptest.NewRequest("GET", "/test", nil)
		rr := httptest.NewRecorder()

		handler.ServeHTTP(rr, req)

		if rr.Code != http.StatusInternalServerError {
			t.Errorf("Status code = %d, want %d", rr.Code, http.StatusInternalServerError)
		}
	})

	t.Run("re-panics http.ErrAbortHandler without writing 500", func(t *testing.T) {
		handler := recoveryMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("partial"))
			panic(http.ErrAbortHandler)
		}))

		req := httptest.NewRequest("GET", "/test", nil)
		rr := httptest.NewRecorder()

		var recovered any
		func() {
			defer func() {
				recovered = recover()
			}()
			handler.ServeHTTP(rr, req)
		}()

		if recovered != http.ErrAbortHandler {
			t.Fatalf("recovered = %v, want http.ErrAbortHandler", recovered)
		}
		if rr.Code != http.StatusOK {
			t.Errorf("Status code = %d, want %d", rr.Code, http.StatusOK)
		}
		if strings.Contains(rr.Body.String(), "Internal Server Error") {
			t.Errorf("body unexpectedly contains 500 error: %q", rr.Body.String())
		}
	})
}

func TestMiddlewareChain(t *testing.T) {
	// Test that middlewares can be chained
	finalHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("success"))
	})

	handler := corsMiddleware("*")(loggingMiddleware(recoveryMiddleware(finalHandler)))

	req := httptest.NewRequest("GET", "/test", nil)
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("Chained middleware returned status %d, want %d", rr.Code, http.StatusOK)
	}

	// Check CORS headers are set
	if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("Access-Control-Allow-Origin = %q, want %q", got, "*")
	}
}

func TestRateLimitMiddleware(t *testing.T) {
	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	// A near-zero refill rate isolates the burst capacity from time-based
	// replenishment for a deterministic test.
	const negligibleRefill = rate.Limit(0.001)

	requestFrom := func(handler http.Handler, addr string) int {
		req := httptest.NewRequest("GET", "/api/v1/unassigned", nil)
		req.RemoteAddr = addr
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr.Code
	}

	t.Run("allows requests within burst", func(t *testing.T) {
		const burst = 5
		handler := rateLimitMiddleware(newPerClientRateLimiter(negligibleRefill, burst))(okHandler)

		for i := range burst {
			if code := requestFrom(handler, "192.168.0.10:5000"); code != http.StatusOK {
				t.Fatalf("request %d within burst returned %d, want %d", i+1, code, http.StatusOK)
			}
		}
	})

	t.Run("rejects requests beyond burst with 429", func(t *testing.T) {
		const burst = 3
		handler := rateLimitMiddleware(newPerClientRateLimiter(negligibleRefill, burst))(okHandler)

		for i := range burst {
			if code := requestFrom(handler, "192.168.0.10:5000"); code != http.StatusOK {
				t.Fatalf("request %d within burst returned %d, want %d", i+1, code, http.StatusOK)
			}
		}

		// The next request from the same client exceeds its burst.
		if code := requestFrom(handler, "192.168.0.10:5000"); code != http.StatusTooManyRequests {
			t.Errorf("request beyond burst returned %d, want %d", code, http.StatusTooManyRequests)
		}
	})

	t.Run("one client's burst does not throttle another", func(t *testing.T) {
		const burst = 2
		handler := rateLimitMiddleware(newPerClientRateLimiter(negligibleRefill, burst))(okHandler)

		// Exhaust client A's bucket entirely.
		for range burst {
			_ = requestFrom(handler, "192.168.0.10:5000")
		}
		if code := requestFrom(handler, "192.168.0.10:5000"); code != http.StatusTooManyRequests {
			t.Fatalf("client A beyond burst returned %d, want %d", code, http.StatusTooManyRequests)
		}

		// Client B (different IP) must still be served from its own bucket.
		if code := requestFrom(handler, "192.168.0.99:6000"); code != http.StatusOK {
			t.Errorf("client B returned %d, want %d — buckets are not per-client", code, http.StatusOK)
		}
	})

	t.Run("port-less RemoteAddr is handled", func(t *testing.T) {
		handler := rateLimitMiddleware(newPerClientRateLimiter(negligibleRefill, 1))(okHandler)
		if code := requestFrom(handler, "192.168.0.10"); code != http.StatusOK {
			t.Errorf("port-less client returned %d, want %d", code, http.StatusOK)
		}
	})
}

// TestRateLimitDefaultsAbsorbIntegrationBurst guards against regressing the
// limits back to values too small for the Home Assistant integration's
// parallel startup fetch (~20-30 endpoints at once, plus retries). See the
// rationale in middleware.go.
func TestRateLimitDefaultsAbsorbIntegrationBurst(t *testing.T) {
	const minimumParallelEndpoints = 30
	if rateLimitBurst < minimumParallelEndpoints {
		t.Errorf("rateLimitBurst = %d, want >= %d to absorb the integration's parallel fetch",
			rateLimitBurst, minimumParallelEndpoints)
	}
	if rateLimitPerSecond <= 0 {
		t.Errorf("rateLimitPerSecond = %d, want > 0", rateLimitPerSecond)
	}
}

func TestPerClientRateLimiterCleanup(t *testing.T) {
	p := newPerClientRateLimiter(rate.Limit(1), 1)
	base := time.Unix(1_700_000_000, 0)
	current := base
	p.clock = func() time.Time { return current }

	if !p.allow("10.0.0.1") {
		t.Fatal("first request should be allowed")
	}
	if len(p.clients) != 1 {
		t.Fatalf("expected 1 client bucket, got %d", len(p.clients))
	}

	// Advance past the TTL and the cleanup interval; a request from a new client
	// triggers a sweep that evicts the now-idle bucket.
	current = base.Add(rateLimiterClientTTL + rateLimiterCleanupInterval + time.Second)
	if !p.allow("10.0.0.2") {
		t.Fatal("new client request should be allowed")
	}
	if _, ok := p.clients["10.0.0.1"]; ok {
		t.Error("idle client bucket should have been swept")
	}
	if _, ok := p.clients["10.0.0.2"]; !ok {
		t.Error("active client bucket should be present")
	}
}

func TestMiddlewareChainWithPanic(t *testing.T) {
	// Test that recovery works in chain
	panicHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("chain panic")
	})

	handler := corsMiddleware("*")(loggingMiddleware(recoveryMiddleware(panicHandler)))

	req := httptest.NewRequest("GET", "/test", nil)
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Errorf("Status code = %d, want %d", rr.Code, http.StatusInternalServerError)
	}

	// CORS headers should still be set
	if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("Access-Control-Allow-Origin = %q, want %q", got, "*")
	}
}

func TestAuthMiddleware(t *testing.T) {
	const token = "s3cr3t-token"

	// reached records whether the request made it past the middleware.
	newHandler := func(configured string, reached *bool) http.Handler {
		return authMiddlewareWithStore(configured, "", nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			*reached = true
			w.WriteHeader(http.StatusOK)
		}))
	}

	t.Run("no token configured leaves the API open", func(t *testing.T) {
		reached := false
		req := httptest.NewRequest("POST", "/api/v1/system", nil)
		rr := httptest.NewRecorder()

		newHandler("", &reached).ServeHTTP(rr, req)

		if !reached {
			t.Error("handler was not reached; unauthenticated behaviour must be preserved when no token is set")
		}
		if rr.Code != http.StatusOK {
			t.Errorf("status = %d, want %d", rr.Code, http.StatusOK)
		}
	})

	t.Run("whitespace-only token is treated as unset", func(t *testing.T) {
		reached := false
		req := httptest.NewRequest("GET", "/api/v1/system", nil)
		rr := httptest.NewRecorder()

		newHandler("   ", &reached).ServeHTTP(rr, req)

		if !reached {
			t.Error("handler was not reached; a whitespace-only token must not enable auth")
		}
	})

	tests := []struct {
		name       string
		path       string
		authHeader string
		wantStatus int
		wantReach  bool
	}{
		{
			name:       "correct bearer token is accepted",
			path:       "/api/v1/system",
			authHeader: "Bearer " + token,
			wantStatus: http.StatusOK,
			wantReach:  true,
		},
		{
			name:       "scheme match is case-insensitive",
			path:       "/api/v1/system",
			authHeader: "bearer " + token,
			wantStatus: http.StatusOK,
			wantReach:  true,
		},
		{
			name:       "surrounding whitespace is trimmed",
			path:       "/api/v1/system",
			authHeader: "Bearer   " + token + "  ",
			wantStatus: http.StatusOK,
			wantReach:  true,
		},
		{
			name:       "missing header is rejected",
			path:       "/api/v1/system",
			authHeader: "",
			wantStatus: http.StatusUnauthorized,
			wantReach:  false,
		},
		{
			name:       "wrong token is rejected",
			path:       "/api/v1/system",
			authHeader: "Bearer wrong-token",
			wantStatus: http.StatusUnauthorized,
			wantReach:  false,
		},
		{
			name:       "token as a prefix of the expected value is rejected",
			path:       "/api/v1/system",
			authHeader: "Bearer s3cr3t",
			wantStatus: http.StatusUnauthorized,
			wantReach:  false,
		},
		{
			name:       "non-bearer scheme is rejected",
			path:       "/api/v1/system",
			authHeader: "Basic " + token,
			wantStatus: http.StatusUnauthorized,
			wantReach:  false,
		},
		{
			name:       "bare token without a scheme is rejected",
			path:       "/api/v1/system",
			authHeader: token,
			wantStatus: http.StatusUnauthorized,
			wantReach:  false,
		},
		{
			name:       "mcp endpoint is protected",
			path:       "/mcp",
			authHeader: "",
			wantStatus: http.StatusUnauthorized,
			wantReach:  false,
		},
		{
			name:       "metrics endpoint is protected",
			path:       "/metrics",
			authHeader: "",
			wantStatus: http.StatusUnauthorized,
			wantReach:  false,
		},
		{
			name:       "health endpoint stays open for uptime monitoring",
			path:       healthPath,
			authHeader: "",
			wantStatus: http.StatusOK,
			wantReach:  true,
		},
		{
			name:       "swagger UI stays open so the docs page keeps working",
			path:       "/swagger/index.html",
			authHeader: "",
			wantStatus: http.StatusOK,
			wantReach:  true,
		},
		{
			name:       "swagger doc.json stays open (the UI fetches it without a header)",
			path:       "/swagger/doc.json",
			authHeader: "",
			wantStatus: http.StatusOK,
			wantReach:  true,
		},
		{
			// The exemption is a prefix match on "/swagger/", so a path that
			// merely starts with the same letters must still be protected.
			name:       "path resembling the swagger prefix is still protected",
			path:       "/swaggerish/secrets",
			authHeader: "",
			wantStatus: http.StatusUnauthorized,
			wantReach:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reached := false
			req := httptest.NewRequest("GET", tt.path, nil)
			if tt.authHeader != "" {
				req.Header.Set("Authorization", tt.authHeader)
			}
			rr := httptest.NewRecorder()

			newHandler(token, &reached).ServeHTTP(rr, req)

			if rr.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", rr.Code, tt.wantStatus)
			}
			if reached != tt.wantReach {
				t.Errorf("handler reached = %v, want %v", reached, tt.wantReach)
			}
			if tt.wantStatus == http.StatusUnauthorized {
				if got := rr.Header().Get("WWW-Authenticate"); got == "" {
					t.Error("WWW-Authenticate header missing on 401 response")
				}
			}
		})
	}
}

func TestBearerToken(t *testing.T) {
	tests := []struct {
		name   string
		header string
		want   string
	}{
		{name: "standard bearer", header: "Bearer abc123", want: "abc123"},
		{name: "lowercase scheme", header: "bearer abc123", want: "abc123"},
		{name: "mixed-case scheme", header: "BeArEr abc123", want: "abc123"},
		{name: "extra whitespace trimmed", header: "Bearer   abc123  ", want: "abc123"},
		{name: "empty header", header: "", want: ""},
		{name: "basic scheme", header: "Basic abc123", want: ""},
		{name: "scheme only", header: "Bearer ", want: ""},
		{name: "no scheme", header: "abc123", want: ""},
		{name: "shorter than prefix", header: "Bear", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/", nil)
			if tt.header != "" {
				req.Header.Set("Authorization", tt.header)
			}
			if got := bearerToken(req); got != tt.want {
				t.Errorf("bearerToken() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestStatusRecorderFlushAndUnwrap(t *testing.T) {
	tests := []struct {
		name        string
		writeStatus int
		wantStatus  int
	}{
		{name: "default status 200 preserved after flush without WriteHeader", writeStatus: 0, wantStatus: http.StatusOK},
		{name: "explicit status preserved after flush", writeStatus: http.StatusAccepted, wantStatus: http.StatusAccepted},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			var capturedRec *statusRecorder

			handler := loggingMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				rec, ok := w.(*statusRecorder)
				if !ok {
					t.Fatalf("expected *statusRecorder, got %T", w)
				}
				capturedRec = rec

				if _, ok := w.(http.Flusher); !ok {
					t.Fatal("statusRecorder does not implement http.Flusher")
				}
				if got := rec.Unwrap(); got != rr {
					t.Errorf("Unwrap() = %v, want %v", got, rr)
				}

				if tt.writeStatus != 0 {
					w.WriteHeader(tt.writeStatus)
				}
				_, _ = w.Write([]byte(": ok\n\n"))

				if err := http.NewResponseController(w).Flush(); err != nil {
					t.Fatalf("http.NewResponseController(w).Flush() failed: %v", err)
				}
			}))

			req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
			handler.ServeHTTP(rr, req)

			if !rr.Flushed {
				t.Error("expected underlying ResponseRecorder.Flushed to be true")
			}
			if capturedRec == nil || capturedRec.status != tt.wantStatus {
				t.Errorf("recorded status = %v, want %d", capturedRec, tt.wantStatus)
			}
			if rr.Code != tt.wantStatus {
				t.Errorf("ResponseRecorder.Code = %d, want %d", rr.Code, tt.wantStatus)
			}
		})
	}
}

func TestAuthMiddlewareWithMCPSecret(t *testing.T) {
	const (
		token  = "rest-api-token-1234567890"
		secret = "mcp_secret_abcdefghijklmnopqrstuvwxyz123456"
	)

	tests := []struct {
		name       string
		apiToken   string
		mcpSecret  string
		path       string
		authHeader string
		wantStatus int
		wantReach  bool
	}{
		{
			name:       "exact secret path skips bearer auth",
			apiToken:   token,
			mcpSecret:  secret,
			path:       "/mcp/" + secret,
			wantStatus: http.StatusOK,
			wantReach:  true,
		},
		{
			name:       "wrong secret path is rejected with 404",
			apiToken:   token,
			mcpSecret:  secret,
			path:       "/mcp/wrong_secret_abcdefghijklmnopqrstuvwxyz",
			wantStatus: http.StatusNotFound,
			wantReach:  false,
		},
		{
			name:       "extra path segment after secret is rejected with 404",
			apiToken:   token,
			mcpSecret:  secret,
			path:       "/mcp/" + secret + "/extra",
			wantStatus: http.StatusNotFound,
			wantReach:  false,
		},
		{
			name:       "/mcp returns 401 with WWW-Authenticate when token is set",
			apiToken:   token,
			mcpSecret:  secret,
			path:       "/mcp",
			wantStatus: http.StatusUnauthorized,
			wantReach:  false,
		},
		{
			name:       "/mcp with valid bearer succeeds",
			apiToken:   token,
			mcpSecret:  secret,
			path:       "/mcp",
			authHeader: "Bearer " + token,
			wantStatus: http.StatusOK,
			wantReach:  true,
		},
		{
			name:       "/mcp stays open without an API token",
			apiToken:   "",
			mcpSecret:  secret,
			path:       "/mcp",
			wantStatus: http.StatusOK,
			wantReach:  true,
		},
		{
			name:       "empty secret disables exemption on /mcp/",
			apiToken:   token,
			mcpSecret:  "",
			path:       "/mcp/",
			wantStatus: http.StatusUnauthorized,
			wantReach:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reached := false
			h := authMiddlewareWithStore(tt.apiToken, tt.mcpSecret, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				reached = true
				w.WriteHeader(http.StatusOK)
			}))

			req := httptest.NewRequest(http.MethodPost, tt.path, nil)
			if tt.authHeader != "" {
				req.Header.Set("Authorization", tt.authHeader)
			}
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)

			if rr.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", rr.Code, tt.wantStatus)
			}
			if reached != tt.wantReach {
				t.Errorf("reached = %v, want %v", reached, tt.wantReach)
			}
			if tt.wantStatus == http.StatusUnauthorized && rr.Header().Get("WWW-Authenticate") == "" {
				t.Error("expected WWW-Authenticate header on 401")
			}
		})
	}
}

func TestRedactMCPPath(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{in: "/mcp", want: "/mcp"},
		{in: "/mcp/", want: "/mcp/"},
		{in: "/mcp/super-secret-value", want: "/mcp/<redacted>"},
		{in: "/api/v1/system", want: "/api/v1/system"},
	}
	for _, tt := range tests {
		if got := redactMCPPath(tt.in); got != tt.want {
			t.Errorf("redactMCPPath(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestWriteLockMiddleware(t *testing.T) {
	tests := []struct {
		name        string
		locked      bool
		method      string
		path        string
		wantReached bool
	}{
		{"locked GET passes", true, http.MethodGet, "/api/v1/system", true},
		{"locked HEAD passes", true, http.MethodHead, "/api/v1/system", true},
		{"locked OPTIONS passes", true, http.MethodOptions, "/api/v1/system", true},
		{"locked WebSocket upgrade passes", true, http.MethodGet, "/api/v1/ws", true},
		{"locked user script execute is refused", true, http.MethodPost, "/api/v1/user-scripts/x/execute", false},
		{"locked reboot is refused", true, http.MethodPost, "/api/v1/system/reboot", false},
		{"locked PUT is refused", true, http.MethodPut, "/api/v1/settings/system", false},
		{"locked PATCH is refused", true, http.MethodPatch, "/api/v1/alerts/rules/x", false},
		{"locked DELETE is refused", true, http.MethodDelete, "/api/v1/alerts/rules/x", false},
		{"locked tool policy PUT is refused", true, http.MethodPut, "/api/v1/mcp/tool-policy", false},
		{"locked MCP endpoint passes", true, http.MethodPost, "/mcp", true},
		{"locked MCP trailing slash passes", true, http.MethodPost, "/mcp/", true},
		{"locked MCP connect secret passes", true, http.MethodPost, "/mcp/some-connect-secret", true},
		{"locked stateless MCP endpoint passes", true, http.MethodPost, "/mcp-stateless", true},
		{"locked stateless MCP lookalike is refused", true, http.MethodPost, "/mcp-statelessx", false},
		{"locked stateless MCP subpath is refused", true, http.MethodPost, "/mcp-stateless/x", false},
		{"locked MCP lookalike is refused", true, http.MethodPost, "/mcpfoo", false},
		{"unlocked POST passes", false, http.MethodPost, "/api/v1/system/reboot", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reached := false
			handler := writeLockMiddlewareDynamic(func() bool { return tt.locked })(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				reached = true
				w.WriteHeader(http.StatusOK)
			}))
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, httptest.NewRequest(tt.method, tt.path, nil))

			if reached != tt.wantReached {
				t.Fatalf("handler reached = %v, want %v", reached, tt.wantReached)
			}
			if tt.wantReached {
				return
			}
			if rr.Code != http.StatusForbidden {
				t.Errorf("status = %d, want %d", rr.Code, http.StatusForbidden)
			}
			var body map[string]string
			if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
				t.Fatalf("response is not JSON: %v", err)
			}
			if body["error"] != writesLockedMessage {
				t.Errorf("error = %q, want %q", body["error"], writesLockedMessage)
			}
		})
	}
}

// TestWriteLockWiring checks the lock through the real router: it applies
// only while no token is configured and the opt-out is off (#245).
func TestWriteLockWiring(t *testing.T) {
	const token = "wiring-test-token-1234567890"

	tests := []struct {
		name       string
		ctx        *domain.Context
		authHeader string
		method     string
		wantStatus int
	}{
		{"no token refuses writes", &domain.Context{}, "", http.MethodPost, http.StatusForbidden},
		{"whitespace token refuses writes", &domain.Context{Config: domain.Config{APIToken: "   "}}, "", http.MethodPost, http.StatusForbidden},
		{"no token still serves reads", &domain.Context{}, "", http.MethodGet, http.StatusOK},
		{"opt-out allows writes", &domain.Context{Config: domain.Config{AllowUnauthenticatedWrites: true}}, "", http.MethodPost, http.StatusBadRequest},
		{"token without credentials is unauthorized", &domain.Context{Config: domain.Config{APIToken: token}}, "", http.MethodPost, http.StatusUnauthorized},
		{"token with credentials allows writes", &domain.Context{Config: domain.Config{APIToken: token}}, "Bearer " + token, http.MethodPost, http.StatusBadRequest},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := NewServer(tt.ctx)
			// An empty notification is rejected by the handler with 400, so a
			// request that gets past the lock never changes anything.
			path := "/api/v1/notifications"
			if tt.method == http.MethodGet {
				path = healthPath
			}
			req := httptest.NewRequest(tt.method, path, strings.NewReader(""))
			if tt.authHeader != "" {
				req.Header.Set("Authorization", tt.authHeader)
			}
			rr := httptest.NewRecorder()
			server.router.ServeHTTP(rr, req)

			if rr.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", rr.Code, tt.wantStatus)
			}
		})
	}
}

// Verify the exact stateless route through the router while REST writes are locked.
func TestRegisterMCPStatelessRoute(t *testing.T) {
	server := NewServer(&domain.Context{})
	t.Cleanup(server.Stop)

	postStatus := func(path string) int {
		t.Helper()
		response := httptest.NewRecorder()
		server.GetRouter().ServeHTTP(response, httptest.NewRequest(http.MethodPost, path, nil))
		return response.Code
	}

	server.RegisterMCPStatelessRoute(nil)
	if status := postStatus("/mcp-stateless"); status != http.StatusNotFound {
		t.Fatalf("nil handler registered the route: got %d, want 404", status)
	}

	server.RegisterMCPStatelessRoute(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	if status := postStatus("/mcp-stateless"); status != http.StatusNoContent {
		t.Errorf("stateless POST under the network write lock: got %d, want 204", status)
	}
	for _, path := range []string{"/mcp-stateless/", "/mcp-stateless/example", "/mcp-statelessx"} {
		if status := postStatus(path); status != http.StatusNotFound {
			t.Errorf("POST %s: got %d, want 404", path, status)
		}
	}
}
