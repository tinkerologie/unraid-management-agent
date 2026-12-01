package controllers

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
)

func TestParseContainerEnv(t *testing.T) {
	raw := []string{
		"TZ=UTC",
		"CONTAINS_EQUALS=a=b=c",
		"EMPTY_VAL=",
		"UNSET_VAR",
		"API_TOKEN=super-secret-value", // pragma: allowlist secret
		"DB_PASSWORD=",                 // pragma: allowlist secret
		"DATABASE_URL=postgres://app:mysecretpw@db:5432/prod", // pragma: allowlist secret
		"PUBLIC_URL=https://example.com/api",
	}

	redacted := ParseContainerEnv(raw, false)
	if len(redacted) != len(raw) {
		t.Fatalf("len = %d, want %d", len(redacted), len(raw))
	}
	if redacted[0].Key != "TZ" || redacted[0].Value == nil || *redacted[0].Value != "UTC" || redacted[0].Unset || redacted[0].Redacted {
		t.Fatalf("unexpected entry[0]: %+v", redacted[0])
	}
	if redacted[1].Key != "CONTAINS_EQUALS" || redacted[1].Value == nil || *redacted[1].Value != "a=b=c" {
		t.Fatalf("first '=' split failed: %+v", redacted[1])
	}
	if redacted[2].Key != "EMPTY_VAL" || redacted[2].Value == nil || *redacted[2].Value != "" || redacted[2].Unset {
		t.Fatalf("empty string should have non-nil pointer & Unset=false: %+v", redacted[2])
	}
	if redacted[3].Key != "UNSET_VAR" || redacted[3].Value != nil || !redacted[3].Unset {
		t.Fatalf("unset entry should have nil Value & Unset=true: %+v", redacted[3])
	}
	if !redacted[4].Redacted || redacted[4].Value == nil || *redacted[4].Value != redactedEnvValue {
		t.Fatalf("expected API_TOKEN redacted, got %+v", redacted[4])
	}
	if !redacted[5].Redacted || redacted[5].Value == nil || *redacted[5].Value != redactedEnvValue {
		t.Fatalf("expected DB_PASSWORD redacted, got %+v", redacted[5])
	}
	if !redacted[6].Redacted || redacted[6].Value == nil || *redacted[6].Value != redactedEnvValue {
		t.Fatalf("expected DATABASE_URL with password redacted, got %+v", redacted[6])
	}
	if redacted[7].Redacted || redacted[7].Value == nil || *redacted[7].Value != "https://example.com/api" {
		t.Fatalf("expected non-secret PUBLIC_URL unredacted, got %+v", redacted[7])
	}

	// Verify JSON serialization distinguishes EMPTY_VAL ("value":"") from UNSET_VAR ("unset":true, no "value").
	encoded, err := json.Marshal(redacted)
	if err != nil {
		t.Fatal(err)
	}
	s := string(encoded)
	if !strings.Contains(s, `{"key":"EMPTY_VAL","value":""}`) {
		t.Fatalf("expected explicit empty string JSON, got %s", s)
	}
	if !strings.Contains(s, `{"key":"UNSET_VAR","unset":true}`) {
		t.Fatalf("expected unset JSON without value, got %s", s)
	}

	rawOut := ParseContainerEnv(raw, true)
	if rawOut[4].Redacted || rawOut[4].Value == nil || *rawOut[4].Value != "super-secret-value" {
		t.Fatalf("expected raw secret when includeSecrets=true, got %+v", rawOut[4]) // pragma: allowlist secret
	}
}

func TestDockerControllerContainerConfig(t *testing.T) {
	inspected := container.InspectResponse{
		ID:    "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789", // pragma: allowlist secret
		Name:  "/plex",
		State: &container.State{Status: "exited"}, // Stopped containers must inspect cleanly too
		Config: &container.Config{
			Image:      "plexinc/pms-docker:latest",
			User:       "1000:1000",
			WorkingDir: "/config",
			Cmd:        []string{"/init"},
			Entrypoint: []string{"/entrypoint.sh"},
			Env: []string{
				"PLEX_CLAIM=claim-xyz",
				"API_KEY=secret123", // pragma: allowlist secret
				"EMPTY=",
				"UNSET",
			},
			Labels: map[string]string{
				"com.docker.compose.project": "media",
				"com.docker.compose.service": "plex",
			},
			Healthcheck: &container.HealthConfig{
				Test:          []string{"CMD-SHELL", "curl -f http://localhost:32400/identity"},
				Interval:      30 * time.Second,
				Timeout:       5 * time.Second,
				StartPeriod:   60 * time.Second,
				StartInterval: 5 * time.Second,
				Retries:       3,
			},
		},
		HostConfig: &container.HostConfig{
			RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped, MaximumRetryCount: 5},
		},
		Mounts: []container.MountPoint{
			{Type: mount.TypeBind, Source: "/mnt/user/appdata/plex", Destination: "/config", Mode: "rw", RW: true, Propagation: mount.PropagationRPrivate},
		},
		NetworkSettings: &container.NetworkSettings{
			Networks: map[string]*network.EndpointSettings{
				"z-net": {NetworkID: "net2", IPAddress: netip.MustParseAddr("172.18.0.2"), GwPriority: -1},
				"a-net": {NetworkID: "net1", IPAddress: netip.MustParseAddr("192.168.1.50"), Gateway: netip.MustParseAddr("192.168.1.1"), GlobalIPv6Address: netip.MustParseAddr("fd00::10"), Aliases: []string{"plex"}},
			},
		},
	}

	engine := &composeInspectEngine{container: inspected}
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", srv.URL)

	dc := NewDockerController()
	if _, err := dc.ContainerConfig(context.Background(), "../bad", false); err == nil {
		t.Fatal("expected validation error for bad ref")
	}

	cfg, err := dc.ContainerConfig(context.Background(), "plex", false)
	if err != nil {
		t.Fatalf("ContainerConfig failed: %v", err)
	}
	if cfg.ContainerID != "abcdef012345" || cfg.ContainerName != "plex" || cfg.State != "exited" || !cfg.EnvRedacted {
		t.Fatalf("unexpected identity/state: %+v", cfg)
	}
	if cfg.User != "1000:1000" || cfg.WorkingDir != "/config" || !slices.Equal(cfg.Cmd, []string{"/init"}) || !slices.Equal(cfg.Entrypoint, []string{"/entrypoint.sh"}) {
		t.Fatalf("unexpected process config: %+v", cfg)
	}
	if cfg.Compose == nil || cfg.Compose.Project != "media" || cfg.Compose.Service != "plex" {
		t.Fatalf("expected Compose metadata, got %+v", cfg.Compose)
	}
	if cfg.Healthcheck == nil || cfg.Healthcheck.Interval != "30s" || cfg.Healthcheck.Retries != 3 {
		t.Fatalf("unexpected healthcheck: %+v", cfg.Healthcheck)
	}
	if cfg.RestartPolicy.Name != "unless-stopped" || cfg.RestartPolicy.MaximumRetryCount != 5 {
		t.Fatalf("unexpected restart policy: %+v", cfg.RestartPolicy)
	}
	if len(cfg.Mounts) != 1 || cfg.Mounts[0].Destination != "/config" || !cfg.Mounts[0].RW {
		t.Fatalf("unexpected mounts: %+v", cfg.Mounts)
	}
	if len(cfg.Networks) != 2 || cfg.Networks[0].Network != "a-net" || cfg.Networks[1].GwPriority != -1 {
		t.Fatalf("networks should be sorted and preserve gw_priority: %+v", cfg.Networks)
	}
	if !cfg.Env[1].Redacted || *cfg.Env[1].Value != redactedEnvValue {
		t.Fatalf("expected API_KEY redacted by default: %+v", cfg.Env[1])
	}

	rawCfg, err := dc.ContainerConfig(context.Background(), "plex", true)
	if err != nil {
		t.Fatalf("ContainerConfig(includeSecrets=true) failed: %v", err) // pragma: allowlist secret
	}
	if rawCfg.EnvRedacted || rawCfg.Env[1].Redacted || *rawCfg.Env[1].Value != "secret123" {
		t.Fatalf("expected unredacted secret when includeSecrets=true: %+v", rawCfg.Env[1]) // pragma: allowlist secret
	}

	engine.notFound = true
	if _, err := dc.ContainerConfig(context.Background(), "missing", false); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not found error, got %v", err)
	}
}
