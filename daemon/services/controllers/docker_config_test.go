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
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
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

func TestContainerConfigSecurityImageHealthAndSecretMounts(t *testing.T) {
	checkTime := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)

	t.Run("hardened container with resolved image, healthy state, and secret mount", func(t *testing.T) {
		inspected := container.InspectResponse{
			ID:              "1111111111112222222222223333333333334444444444445555555555556666",
			Name:            "/traefik",
			Image:           "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			AppArmorProfile: "",
			State: &container.State{
				Status: container.StateRunning,
				Health: &container.Health{
					Status:        container.Healthy,
					FailingStreak: 0,
					Log: []*container.HealthcheckResult{
						{Start: checkTime.Add(-time.Second), End: checkTime, ExitCode: 0, Output: "OK"},
					},
				},
			},
			Config: &container.Config{
				Image: "traefik:v3.2",
				User:  "65532",
			},
			HostConfig: &container.HostConfig{
				ReadonlyRootfs: true,
				Privileged:     false,
				GroupAdd:       []string{"1000"},
				CapAdd:         []string{"NET_BIND_SERVICE"},
				CapDrop:        []string{"ALL"},
				SecurityOpt:    []string{"no-new-privileges:true", "seccomp=/etc/docker/seccomp.json", "apparmor=custom-traefik"},
			},
			Mounts: []container.MountPoint{
				// Secret bind mount: Docker leaves Mode empty and RW=false.
				{Type: mount.TypeBind, Source: "/boot/secrets/cf_token", Destination: "/run/secrets/cf_token", Mode: "", RW: false},
				{Type: mount.TypeBind, Source: "/mnt/user/appdata/traefik", Destination: "/etc/traefik", Mode: "ro", RW: false},
				{Type: mount.TypeBind, Source: "/mnt/user/appdata/traefik/acme", Destination: "/acme", Mode: "", RW: true},
			},
		}
		img := &image.InspectResponse{
			ID:           "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			RepoDigests:  []string{"traefik@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
			Architecture: "amd64",
			Os:           "linux",
		}

		engine := &composeInspectEngine{container: inspected, image: img}
		srv := httptest.NewServer(engine)
		t.Cleanup(srv.Close)
		t.Setenv("DOCKER_HOST", srv.URL)

		dc := NewDockerController()
		cfg, err := dc.ContainerConfig(context.Background(), "traefik", false)
		if err != nil {
			t.Fatalf("ContainerConfig failed: %v", err)
		}

		if !cfg.Security.ReadOnly || cfg.Security.Privileged || !cfg.Security.NoNewPrivileges {
			t.Fatalf("unexpected security flags: %+v", cfg.Security)
		}
		if cfg.Security.User != "65532" {
			t.Fatalf("security.user = %q, want 65532", cfg.Security.User)
		}
		if !slices.Equal(cfg.Security.GroupAdd, []string{"1000"}) ||
			!slices.Equal(cfg.Security.CapAdd, []string{"NET_BIND_SERVICE"}) ||
			!slices.Equal(cfg.Security.CapDrop, []string{"ALL"}) {
			t.Fatalf("unexpected security slices: %+v", cfg.Security)
		}
		if cfg.Security.Seccomp != "custom" || cfg.Security.AppArmor != "custom" {
			t.Fatalf("seccomp/apparmor = %q/%q, want custom/custom", cfg.Security.Seccomp, cfg.Security.AppArmor)
		}

		if cfg.ImageInfo == nil || cfg.ImageInfo.Ref != "traefik:v3.2" ||
			cfg.ImageInfo.Digest != "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" ||
			cfg.ImageInfo.Architecture != "amd64" || cfg.ImageInfo.OS != "linux" {
			t.Fatalf("unexpected image_info: %+v", cfg.ImageInfo)
		}

		if cfg.Health.Status != "healthy" || cfg.Health.FailingStreak != 0 || cfg.Health.LastCheck == nil || !cfg.Health.LastCheck.Equal(checkTime) {
			t.Fatalf("unexpected health: %+v", cfg.Health)
		}

		if len(cfg.Mounts) != 3 {
			t.Fatalf("len(mounts) = %d, want 3", len(cfg.Mounts))
		}
		if cfg.Mounts[0].Mode != "ro" || cfg.Mounts[0].RW {
			t.Fatalf("secret bind mount not normalized to ro/false: %+v", cfg.Mounts[0])
		}
		if cfg.Mounts[1].Mode != "ro" || cfg.Mounts[1].RW {
			t.Fatalf("ro mount mismatch: %+v", cfg.Mounts[1])
		}
		if cfg.Mounts[2].Mode != "rw" || !cfg.Mounts[2].RW {
			t.Fatalf("rw mount with empty mode not normalized to rw/true: %+v", cfg.Mounts[2])
		}

		rawJSON, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		js := string(rawJSON)
		if !strings.Contains(js, `"mode":"ro","rw":false`) {
			t.Fatalf("expected explicit mode:ro and rw:false in JSON, got %s", js)
		}
	})

	t.Run("plain container without healthcheck or hardening", func(t *testing.T) {
		inspected := container.InspectResponse{
			ID:              "2222222222223333333333334444444444445555555555556666666666667777",
			Name:            "/plain",
			Image:           "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
			Platform:        "linux",
			State:           &container.State{Status: container.StateRunning},
			Config:          &container.Config{Image: "alpine:3.20"},
			HostConfig:      &container.HostConfig{},
			AppArmorProfile: "",
		}
		engine := &composeInspectEngine{container: inspected}
		srv := httptest.NewServer(engine)
		t.Cleanup(srv.Close)
		t.Setenv("DOCKER_HOST", srv.URL)

		dc := NewDockerController()
		cfg, err := dc.ContainerConfig(context.Background(), "plain", false)
		if err != nil {
			t.Fatalf("ContainerConfig failed: %v", err)
		}
		if cfg.Security.ReadOnly || cfg.Security.Privileged || cfg.Security.NoNewPrivileges {
			t.Fatalf("plain container should have false security booleans: %+v", cfg.Security)
		}
		if cfg.Security.Seccomp != "default" || cfg.Security.AppArmor != "" {
			t.Fatalf("plain seccomp/apparmor = %q/%q, want default/empty", cfg.Security.Seccomp, cfg.Security.AppArmor)
		}
		if cfg.Health.Status != "none" || cfg.Health.FailingStreak != 0 || cfg.Health.LastCheck != nil {
			t.Fatalf("expected explicit health status none, got %+v", cfg.Health)
		}
		if cfg.ImageInfo == nil || cfg.ImageInfo.Digest != inspected.Image || cfg.ImageInfo.OS != "linux" {
			t.Fatalf("expected graceful image_info fallback when ImageInspect 404s: %+v", cfg.ImageInfo)
		}

		rawJSON, err := json.Marshal(cfg.Security)
		if err != nil {
			t.Fatal(err)
		}
		js := string(rawJSON)
		if strings.Contains(js, `:null`) {
			t.Fatalf("security slices must serialize as [], not null: %s", js)
		}
	})

	t.Run("seccomp and apparmor classification matrix", func(t *testing.T) {
		cases := []struct {
			name         string
			privileged   bool
			securityOpt  []string
			appArmorProf string
			wantNoNew    bool
			wantSeccomp  string
			wantAppArmor string
		}{
			{
				name:         "privileged defaults seccomp unconfined",
				privileged:   true,
				wantSeccomp:  "unconfined",
				wantAppArmor: "",
			},
			{
				name:         "unconfined seccomp and docker-default apparmor",
				securityOpt:  []string{"seccomp=unconfined", "no-new-privileges=false"},
				appArmorProf: "docker-default",
				wantNoNew:    false,
				wantSeccomp:  "unconfined",
				wantAppArmor: "default",
			},
			{
				name:         "bare no-new-privileges and unconfined apparmor",
				securityOpt:  []string{"no-new-privileges", "apparmor:unconfined"},
				wantNoNew:    true,
				wantSeccomp:  "default",
				wantAppArmor: "unconfined",
			},
			{
				name:         "apparmor profile custom without security_opt",
				appArmorProf: "my-custom-profile",
				wantSeccomp:  "default",
				wantAppArmor: "custom",
			},
			{
				name:         "seccomp builtin and label with colon",
				securityOpt:  []string{"seccomp=builtin", "label=user:container_u", "apparmor=default"},
				wantSeccomp:  "default",
				wantAppArmor: "default",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sec := buildContainerSecurityConfig(container.InspectResponse{
					AppArmorProfile: tc.appArmorProf,
					HostConfig: &container.HostConfig{
						Privileged:  tc.privileged,
						SecurityOpt: tc.securityOpt,
					},
				})
				if sec.NoNewPrivileges != tc.wantNoNew || sec.Seccomp != tc.wantSeccomp || sec.AppArmor != tc.wantAppArmor {
					t.Fatalf("got (noNew=%v, seccomp=%q, apparmor=%q), want (%v, %q, %q)",
						sec.NoNewPrivileges, sec.Seccomp, sec.AppArmor, tc.wantNoNew, tc.wantSeccomp, tc.wantAppArmor)
				}
			})
		}
	})

	t.Run("image manifest descriptor, digest matching, and health edge cases", func(t *testing.T) {
		imgInfo := buildContainerImageInfo(container.InspectResponse{
			Config: &container.Config{Image: "ghcr.io/org/app@sha256:1111111111111111111111111111111111111111111111111111111111111111"},
			ImageManifestDescriptor: &ocispec.Descriptor{
				Digest:   digest.Digest("sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"),
				Platform: &ocispec.Platform{Architecture: "arm64", OS: "linux"},
			},
		}, nil)
		if imgInfo == nil || imgInfo.Digest != "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd" || imgInfo.Architecture != "arm64" || imgInfo.OS != "linux" {
			t.Fatalf("unexpected manifest descriptor image_info: %+v", imgInfo)
		}
		if empty := buildContainerImageInfo(container.InspectResponse{}, nil); empty != nil {
			t.Fatalf("expected nil for empty image info, got %+v", empty)
		}
		if got := resolveImageDigest("ghcr.io/org/app:latest", []string{"other@sha256:1111", "ghcr.io/org/app@sha256:2222"}, "sha256:fallback"); got != "sha256:2222" {
			t.Fatalf("resolveImageDigest matched wrong repo digest: %q", got)
		}
		if got := resolveImageDigest("local/app:dev", []string{"malformed-entry"}, "sha256:localid"); got != "sha256:localid" {
			t.Fatalf("resolveImageDigest fallback failed: %q", got)
		}

		health := ExtractContainerHealth(&container.State{
			Health: &container.Health{
				Status:        container.Starting,
				FailingStreak: 1,
				Log: []*container.HealthcheckResult{
					{Start: checkTime},
					nil,
				},
			},
		})
		if health.Status != "starting" || health.FailingStreak != 1 || health.LastCheck == nil || !health.LastCheck.Equal(checkTime) {
			t.Fatalf("unexpected start-only health extraction: %+v", health)
		}
	})
}
