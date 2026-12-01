package controllers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestExtractAndNormalizeRegistryAuthority(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		imageRef string
		want     string
	}{
		{name: "official short image", imageRef: "nginx:latest", want: "index.docker.io"},
		{name: "docker hub org image", imageRef: "linuxserver/plex:latest", want: "index.docker.io"},
		{name: "explicit docker.io", imageRef: "docker.io/library/alpine:3.20", want: "index.docker.io"},
		{name: "explicit index.docker.io", imageRef: "index.docker.io/org/app:v1", want: "index.docker.io"},
		{name: "ghcr", imageRef: "ghcr.io/tinkerologie/app:latest", want: "ghcr.io"},
		{name: "private registry with port", imageRef: "registry.example.com:5000/team/svc:1.0@sha256:abc", want: "registry.example.com:5000"},
		{name: "localhost registry", imageRef: "localhost/dev/app:latest", want: "localhost"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := extractImageRegistry(tc.imageRef); got != tc.want {
				t.Fatalf("extractImageRegistry(%q) = %q, want %q", tc.imageRef, got, tc.want)
			}
		})
	}
}

func TestResolveRegistryAuthForImage(t *testing.T) {
	t.Run("missing config yields empty auth", func(t *testing.T) {
		t.Setenv("DOCKER_CONFIG", t.TempDir())
		auth := resolveRegistryAuthForImage("ghcr.io/org/app:latest")
		if auth.Encoded != "" || len(auth.Secrets) != 0 {
			t.Fatalf("expected empty auth, got %+v", auth)
		}
	})

	t.Run("strict registry matching with docker hub alias and no cross-registry fallback", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("DOCKER_CONFIG", dir)

		hubPair := base64.StdEncoding.EncodeToString([]byte("hubuser:hub-secret-pass"))
		ghcrPair := base64.StdEncoding.EncodeToString([]byte("ghuser:ghp_SuperSecretToken123"))
		cfg := map[string]any{
			"auths": map[string]any{
				"https://index.docker.io/v1/": map[string]any{"auth": hubPair},
				"ghcr.io":                     map[string]any{"auth": ghcrPair},
				"registry.internal:5000/v2/": map[string]any{
					"username": "reguser",
					"password": "reg-password-sentinel",
				},
				"token.example.com": map[string]any{
					"identitytoken": "id-token-sentinel",
				},
			},
		}
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "config.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}

		// Docker Hub alias
		hubAuth := resolveRegistryAuthForImage("docker.io/library/nginx:latest")
		if hubAuth.Encoded == "" {
			t.Fatal("expected Docker Hub auth header")
		}
		decodedHub, err := base64.URLEncoding.DecodeString(hubAuth.Encoded)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(decodedHub), `"hubuser"`) || !strings.Contains(string(decodedHub), `"hub-secret-pass"`) {
			t.Fatalf("unexpected decoded hub auth: %s", decodedHub)
		}

		// Private registry with port + path normalization
		regAuth := resolveRegistryAuthForImage("registry.internal:5000/app/img:1")
		if regAuth.Encoded == "" {
			t.Fatal("expected private registry auth header")
		}
		decodedReg, err := base64.URLEncoding.DecodeString(regAuth.Encoded)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(decodedReg), `"reg-password-sentinel"`) {
			t.Fatalf("unexpected decoded registry auth: %s", decodedReg)
		}

		// IdentityToken entry
		tokAuth := resolveRegistryAuthForImage("token.example.com/ns/app:latest")
		if tokAuth.Encoded == "" {
			t.Fatal("expected identitytoken auth header")
		}
		decodedTok, err := base64.URLEncoding.DecodeString(tokAuth.Encoded)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(decodedTok), `"id-token-sentinel"`) {
			t.Fatalf("unexpected decoded token auth: %s", decodedTok)
		}

		// Unconfigured registry must NOT fall back to other registry credentials
		otherAuth := resolveRegistryAuthForImage("quay.io/org/app:latest")
		if otherAuth.Encoded != "" || len(otherAuth.Secrets) != 0 {
			t.Fatalf("expected no cross-registry fallback, got %+v", otherAuth)
		}
	})
}

func TestRegistryErrorRedactionNoSecretLeaks(t *testing.T) {
	t.Parallel()
	secrets := []string{
		"super-secret-password!",
		"base64AuthSentinel==",
		"encodedHeaderSentinel",
	}
	rawErr := fmt.Errorf("unauthorized: header=%s pass=%s escaped=%s raw=%s",
		"encodedHeaderSentinel", "super-secret-password!", "super-secret-password%21", "base64AuthSentinel==")

	classified := classifyRegistryError(rawErr, "pull", "ghcr.io/org/app:latest", secrets)
	if status := HTTPStatusCode(classified); status != http.StatusBadGateway {
		t.Fatalf("HTTPStatusCode = %d, want 502", status)
	}
	for _, secret := range append(secrets, "super-secret-password%21") { // pragma: allowlist secret
		if strings.Contains(classified.Error(), secret) {
			t.Fatalf("secret %q leaked in internal error: %s", secret, classified.Error())
		}
		pub := PublicUpdateErrorMessage(classified, "")
		if strings.Contains(pub, secret) {
			t.Fatalf("secret %q leaked in public message: %s", secret, pub)
		}
	}
	if !strings.Contains(PublicUpdateErrorMessage(classified, ""), "Registry authentication failed for ghcr.io") {
		t.Fatalf("unexpected public message: %q", PublicUpdateErrorMessage(classified, ""))
	}
}

func TestRegistryAuthHeadersSentToEngine(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", dir)
	rawCfg, err := json.Marshal(map[string]any{
		"auths": map[string]any{
			"ghcr.io": map[string]any{
				"username": "octocat",
				"password": "ghcr-sentinel-password",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), rawCfg, 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var distAuthHeader string
	var pullAuthHeader string
	const wantDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(r.URL.Path, "/v1.56")
		switch {
		case path == "/_ping":
			w.Header().Set("API-Version", "1.56")
		case strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/json"):
			_, _ = fmt.Fprint(w, `{"Id":"aaaaaaaaaaaa0001","Name":"/private-app","Image":"sha256:old","Config":{"Image":"ghcr.io/org/private-app:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`)
		case path == "/images/sha256:old/json" || path == "/images/ghcr.io/org/private-app:latest/json":
			_, _ = fmt.Fprintf(w, `{"Id":"sha256:old","RepoDigests":["ghcr.io/org/private-app@%s"]}`, wantDigest)
		case strings.HasPrefix(path, "/distribution/") && strings.HasSuffix(path, "/json"):
			distAuthHeader = r.Header.Get("X-Registry-Auth")
			_, _ = fmt.Fprintf(w, `{"Descriptor":{"digest":%q}}`, wantDigest)
		case path == "/images/create":
			pullAuthHeader = r.Header.Get("X-Registry-Auth")
			_, _ = fmt.Fprintln(w, `{"status":"pulled"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", srv.URL)

	dc := NewDockerController()
	t.Cleanup(func() { _ = dc.Close() })

	info, err := dc.CheckContainerUpdate(context.Background(), "private-app")
	if err != nil {
		t.Fatalf("CheckContainerUpdate failed: %v", err)
	}
	if info.LatestDigest != wantDigest {
		t.Fatalf("LatestDigest = %q, want %q", info.LatestDigest, wantDigest)
	}

	res, err := dc.UpdateContainerWithOptions(context.Background(), "private-app", DockerUpdateOptions{
		Pull:     true,
		Recreate: false,
	})
	if err != nil {
		t.Fatalf("UpdateContainerWithOptions failed: %v", err)
	}
	if !res.Pulled || res.Recreated {
		t.Fatalf("unexpected update result: %+v", res)
	}

	mu.Lock()
	defer mu.Unlock()
	for name, hdr := range map[string]string{"DistributionInspect": distAuthHeader, "ImagePull": pullAuthHeader} {
		if hdr == "" {
			t.Fatalf("%s did not receive X-Registry-Auth header", name)
		}
		decoded, err := base64.URLEncoding.DecodeString(hdr)
		if err != nil {
			t.Fatalf("%s header base64 decode failed: %v", name, err)
		}
		if !strings.Contains(string(decoded), "ghcr-sentinel-password") {
			t.Fatalf("%s X-Registry-Auth missing expected credentials: %s", name, decoded)
		}
	}
}

func TestClassifyRegistryErrorNonAuth(t *testing.T) {
	t.Parallel()
	err := classifyRegistryError(errors.New("dial tcp: connection refused"), "pull", "ghcr.io/org/app:latest", nil)
	if HTTPStatusCode(err) != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", HTTPStatusCode(err))
	}
	if !strings.Contains(PublicUpdateErrorMessage(err, ""), "ghcr.io") {
		t.Fatalf("unexpected message: %s", PublicUpdateErrorMessage(err, ""))
	}
	// Already classified error passes through unchanged.
	if same := classifyRegistryError(err, "other", "nginx:latest", nil); same != err {
		t.Fatalf("expected existing DockerUpdateError to pass through")
	}
	if classifyRegistryError(nil, "pull", "nginx:latest", nil) != nil {
		t.Fatal("expected nil for nil error")
	}
}

func TestDockerAuthHelpersAndErrors(t *testing.T) {
	t.Parallel()
	if got := extractImageRegistry(""); got != "index.docker.io" {
		t.Fatalf("empty image registry = %q", got)
	}
	if got := normalizeRegistryAuthority(""); got != "" {
		t.Fatalf("empty authority = %q", got)
	}
	if got := normalizeRegistryAuthority("http://registry-1.docker.io/v2/"); got != "index.docker.io" {
		t.Fatalf("registry-1 alias = %q", got)
	}
	if got := redactRegistrySecrets("", []string{"x"}); got != "" {
		t.Fatalf("expected empty redaction, got %q", got)
	}
	if got := redactRegistrySecrets("hello", []string{"", "world"}); got != "hello" {
		t.Fatalf("unexpected redaction: %q", got)
	}

	// URL-encoded basic auth & invalid/non-colon auth fallback
	urlAuth := base64.URLEncoding.EncodeToString([]byte("u:p-1"))
	if u, p, ok := decodeBasicAuth(urlAuth); !ok || u != "u" || p != "p-1" {
		t.Fatalf("decodeBasicAuth URL failed: u=%q p=%q ok=%v", u, p, ok)
	}
	if _, _, ok := decodeBasicAuth("not-valid-base64!!!"); ok {
		t.Fatal("expected invalid base64 to fail")
	}
	if _, _, ok := decodeBasicAuth(base64.StdEncoding.EncodeToString([]byte("nocolon"))); ok {
		t.Fatal("expected missing colon to fail")
	}
	cfg, secrets := buildRegistryAuthConfig(dockerAuthConfigEntry{Auth: "opaque-token"}, "ghcr.io")
	if cfg.Auth != "opaque-token" || len(secrets) != 1 {
		t.Fatalf("unexpected opaque auth build: cfg=%+v secrets=%v", cfg, secrets)
	}
	if emptyCfg, _ := buildRegistryAuthConfig(dockerAuthConfigEntry{}, "ghcr.io"); emptyCfg.Username != "" {
		t.Fatalf("expected empty auth config, got %+v", emptyCfg)
	}

	// DockerUpdateError methods & nil safety
	var nilErr *DockerUpdateError
	if nilErr.Error() != "" || nilErr.Unwrap() != nil {
		t.Fatal("expected nil DockerUpdateError methods to return zero values")
	}
	inner := errors.New("boom")
	pubOnly := &DockerUpdateError{Stage: "validate", StatusCode: http.StatusBadRequest, PublicMessage: "bad input"}
	if pubOnly.Error() != "bad input" {
		t.Fatalf("pubOnly.Error() = %q", pubOnly.Error())
	}
	wrapped := &DockerUpdateError{Stage: "pull", StatusCode: http.StatusBadGateway, PublicMessage: "pull failed", Err: inner}
	if !errors.Is(wrapped, inner) || wrapped.Error() != "boom" {
		t.Fatalf("wrapped error mismatch: %v", wrapped)
	}
	if HTTPStatusCode(inner) != http.StatusInternalServerError {
		t.Fatalf("unclassified HTTPStatusCode = %d", HTTPStatusCode(inner))
	}
	if PublicUpdateErrorMessage(inner, "fallback") != "fallback" {
		t.Fatal("expected fallback public message")
	}
}
