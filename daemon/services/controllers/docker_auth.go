package controllers

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/moby/moby/api/types/registry"
)

const defaultDockerConfigPath = "/root/.docker/config.json"

type dockerConfigFile struct {
	Auths map[string]dockerAuthConfigEntry `json:"auths"`
}

type dockerAuthConfigEntry struct {
	Auth          string `json:"auth"`
	Username      string `json:"username"`
	Password      string `json:"password"`
	IdentityToken string `json:"identitytoken"`
}

type resolvedRegistryAuth struct {
	Registry string
	Encoded  string
	Secrets  []string
}

func dockerConfigPath() string {
	if dir := strings.TrimSpace(os.Getenv("DOCKER_CONFIG")); dir != "" {
		return filepath.Join(dir, "config.json")
	}
	return defaultDockerConfigPath
}

// extractImageRegistry extracts and normalizes the registry authority from a
// Docker image reference, defaulting unqualified references to index.docker.io.
func extractImageRegistry(imageRef string) string {
	ref := strings.TrimSpace(imageRef)
	if ref == "" {
		return "index.docker.io"
	}
	if at := strings.IndexByte(ref, '@'); at != -1 {
		ref = ref[:at]
	}
	firstSlash := strings.IndexByte(ref, '/')
	if firstSlash == -1 {
		return "index.docker.io"
	}
	first := ref[:firstSlash]
	if first != "localhost" && !strings.ContainsAny(first, ".:") {
		return "index.docker.io"
	}
	return normalizeRegistryAuthority(first)
}

// normalizeRegistryAuthority strips schemes and paths, lowercases host[:port],
// and canonicalizes Docker Hub aliases to index.docker.io.
func normalizeRegistryAuthority(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Host != "" {
			s = u.Host
		} else {
			s = strings.TrimPrefix(s, "https://")
			s = strings.TrimPrefix(s, "http://")
		}
	}
	if slash := strings.IndexByte(s, '/'); slash != -1 {
		s = s[:slash]
	}
	s = strings.ToLower(strings.TrimSpace(s))
	switch s {
	case "docker.io", "index.docker.io", "registry-1.docker.io":
		return "index.docker.io"
	default:
		return s
	}
}

func resolveRegistryAuthForImage(imageRef string) resolvedRegistryAuth {
	targetRegistry := extractImageRegistry(imageRef)
	res := resolvedRegistryAuth{Registry: targetRegistry}

	data, err := os.ReadFile(dockerConfigPath())
	if err != nil {
		return res
	}
	var cfg dockerConfigFile
	if err := json.Unmarshal(data, &cfg); err != nil || len(cfg.Auths) == 0 {
		return res
	}

	var matchedKey string
	var matched dockerAuthConfigEntry
	found := false

	// Prefer exact non-normalized key match when present; otherwise fall back to
	// normalized authority match (no cross-registry fallback).
	for key, entry := range cfg.Auths {
		norm := normalizeRegistryAuthority(key)
		if norm == "" || norm != targetRegistry {
			continue
		}
		if !entryHasCredentials(entry) {
			continue
		}
		if !found || strings.EqualFold(strings.TrimSpace(key), targetRegistry) {
			matchedKey = key
			matched = entry
			found = true
		}
	}
	if !found {
		return res
	}

	authCfg, secrets := buildRegistryAuthConfig(matched, matchedKey)
	if authCfg == (registry.AuthConfig{}) {
		return res
	}
	rawJSON, err := json.Marshal(authCfg) //nolint:gosec // G117: encodes Docker X-Registry-Auth payload for Moby client
	if err != nil {
		return res
	}
	encoded := base64.URLEncoding.EncodeToString(rawJSON)
	secrets = appendUniqueSecret(secrets, encoded)
	res.Encoded = encoded
	res.Secrets = secrets // pragma: allowlist secret
	return res
}

func entryHasCredentials(entry dockerAuthConfigEntry) bool {
	return strings.TrimSpace(entry.Auth) != "" ||
		strings.TrimSpace(entry.IdentityToken) != "" ||
		strings.TrimSpace(entry.Username) != "" ||
		strings.TrimSpace(entry.Password) != ""
}

func buildRegistryAuthConfig(entry dockerAuthConfigEntry, serverAddress string) (registry.AuthConfig, []string) {
	var secrets []string
	var authCfg registry.AuthConfig

	if token := strings.TrimSpace(entry.IdentityToken); token != "" {
		authCfg.IdentityToken = token
		authCfg.ServerAddress = strings.TrimSpace(serverAddress)
		secrets = appendUniqueSecret(secrets, token)
		return authCfg, secrets
	}

	username := entry.Username
	password := entry.Password // pragma: allowlist secret
	if rawAuth := strings.TrimSpace(entry.Auth); rawAuth != "" {
		secrets = appendUniqueSecret(secrets, rawAuth)
		if u, p, ok := decodeBasicAuth(rawAuth); ok {
			if username == "" {
				username = u
			}
			if password == "" {
				password = p
			}
		} else {
			authCfg.Auth = rawAuth
			authCfg.ServerAddress = strings.TrimSpace(serverAddress)
			return authCfg, secrets
		}
	}

	if username == "" && password == "" {
		return registry.AuthConfig{}, nil
	}

	authCfg.Username = username
	authCfg.Password = password // pragma: allowlist secret
	authCfg.ServerAddress = strings.TrimSpace(serverAddress)
	secrets = appendUniqueSecret(secrets, password)
	if username != "" || password != "" {
		rawPair := base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
		secrets = appendUniqueSecret(secrets, rawPair)
	}
	return authCfg, secrets
}

func decodeBasicAuth(encoded string) (username, password string, ok bool) {
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		decoded, err = base64.URLEncoding.DecodeString(encoded)
		if err != nil {
			return "", "", false
		}
	}
	u, p, found := strings.Cut(string(decoded), ":")
	if !found {
		return "", "", false
	}
	return u, p, true
}

func appendUniqueSecret(secrets []string, s string) []string {
	if s == "" {
		return secrets
	}
	for _, existing := range secrets {
		if existing == s {
			return secrets
		}
	}
	return append(secrets, s)
}

func redactRegistrySecrets(text string, secrets []string) string {
	if text == "" {
		return ""
	}
	redacted := text
	for _, secret := range secrets { // pragma: allowlist secret
		if secret == "" {
			continue
		}
		redacted = strings.ReplaceAll(redacted, secret, "[REDACTED]")
		if escaped := url.QueryEscape(secret); escaped != "" && escaped != secret {
			redacted = strings.ReplaceAll(redacted, escaped, "[REDACTED]")
		}
	}
	return redacted
}

func isRegistryAuthError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no basic auth credentials") ||
		strings.Contains(msg, "unauthorized") ||
		strings.Contains(msg, "authentication required") ||
		strings.Contains(msg, "incorrect username or password") ||
		strings.Contains(msg, "401") ||
		strings.Contains(msg, "denied: requested access to the resource is denied")
}

func classifyRegistryError(err error, stage, imageRef string, secrets []string) error {
	if err == nil {
		return nil
	}
	var updateErr *DockerUpdateError
	if errors.As(err, &updateErr) {
		return err
	}
	reg := extractImageRegistry(imageRef)
	if isRegistryAuthError(err) {
		return &DockerUpdateError{
			Stage:         stage,
			StatusCode:    http.StatusBadGateway,
			PublicMessage: fmt.Sprintf("Registry authentication failed for %s; verify host Docker credentials", reg),
			Err:           errors.New(redactRegistrySecrets(err.Error(), secrets)),
		}
	}
	return &DockerUpdateError{
		Stage:         stage,
		StatusCode:    http.StatusBadGateway,
		PublicMessage: fmt.Sprintf("Registry request failed at stage %s for %s", stage, reg),
		Err:           errors.New(redactRegistrySecrets(err.Error(), secrets)),
	}
}
