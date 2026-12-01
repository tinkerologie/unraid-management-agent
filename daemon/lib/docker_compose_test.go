package lib

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

func TestExtractAndApplyComposeMetadata(t *testing.T) {
	if got := ExtractComposeMetadata(nil); got != nil {
		t.Fatalf("expected nil for nil labels, got %+v", got)
	}
	if got := ExtractComposeMetadata(map[string]string{ComposeLabelService: "plex"}); got != nil {
		t.Fatalf("expected nil without project label, got %+v", got)
	}
	if got := ExtractComposeMetadata(map[string]string{ComposeLabelProject: "   "}); got != nil {
		t.Fatalf("expected nil for whitespace-only project label, got %+v", got)
	}

	labels := map[string]string{
		ComposeLabelProject:     " media ",
		ComposeLabelService:     " plex ",
		ComposeLabelWorkingDir:  " /mnt/user/compose/media ",
		ComposeLabelConfigFiles: " /mnt/user/compose/media/compose.yml , , /mnt/user/compose/media/override.yml ",
	}
	meta := ExtractComposeMetadata(labels)
	if meta == nil {
		t.Fatal("expected metadata, got nil")
	}
	if meta.Project != "media" || meta.Service != "plex" || meta.WorkingDir != "/mnt/user/compose/media" {
		t.Fatalf("unexpected metadata fields: %+v", meta)
	}
	wantFiles := []string{"/mnt/user/compose/media/compose.yml", "/mnt/user/compose/media/override.yml"}
	if !slices.Equal(meta.ConfigFiles, wantFiles) {
		t.Fatalf("ConfigFiles = %v, want %v", meta.ConfigFiles, wantFiles)
	}

	var info dto.ContainerInfo
	ApplyComposeMetadata(nil, labels) // must not panic
	ApplyComposeMetadata(&info, labels)
	if info.ComposeProject != "media" || info.ComposeService != "plex" || info.ComposeWorkingDir != "/mnt/user/compose/media" || !slices.Equal(info.ComposeConfigFiles, wantFiles) {
		t.Fatalf("ApplyComposeMetadata populated unexpected fields: %+v", info)
	}

	// Clearing Compose fields when container is no longer Compose-managed.
	ApplyComposeMetadata(&info, map[string]string{})
	if info.ComposeProject != "" || info.ComposeService != "" || info.ComposeWorkingDir != "" || info.ComposeConfigFiles != nil {
		t.Fatalf("expected cleared Compose fields, got %+v", info)
	}
}

func TestGroupContainersByCompose(t *testing.T) {
	containers := []dto.ContainerInfo{
		{ID: "2", Name: "media-radarr", State: "running", ComposeProject: "media", ComposeService: "radarr"},
		{ID: "1", Name: "media-sonarr", State: "exited"}, // Shares name prefix but NOT Compose-managed
		{ID: "3", Name: "media-plex", State: "stopped", ComposeProject: "media", ComposeService: "plex", ComposeWorkingDir: "/stacks/media", ComposeConfigFiles: []string{"/stacks/media/compose.yaml"}},
		{ID: "4", Name: "alpha-db", State: "running", ComposeProject: "alpha", ComposeService: "db"},
	}

	grouped := GroupContainersByCompose(containers)
	if len(grouped.Standalone) != 1 || grouped.Standalone[0].Name != "media-sonarr" {
		t.Fatalf("unexpected standalone containers: %+v", grouped.Standalone)
	}
	if len(grouped.Projects) != 2 {
		t.Fatalf("expected 2 projects, got %d", len(grouped.Projects))
	}
	if grouped.Projects[0].Project != "alpha" || grouped.Projects[1].Project != "media" {
		t.Fatalf("projects not sorted: %+v", grouped.Projects)
	}
	media := grouped.Projects[1]
	if media.RunningCount != 1 || media.TotalCount != 2 {
		t.Fatalf("media counts = (%d,%d), want (1,2)", media.RunningCount, media.TotalCount)
	}
	if !slices.Equal(media.Services, []string{"plex", "radarr"}) {
		t.Fatalf("media services = %v, want [plex radarr]", media.Services)
	}
	if media.WorkingDir != "/stacks/media" || !slices.Equal(media.ConfigFiles, []string{"/stacks/media/compose.yaml"}) {
		t.Fatalf("unexpected media metadata: working_dir=%q files=%v", media.WorkingDir, media.ConfigFiles)
	}
}

func TestIsSensitiveEnvKey(t *testing.T) {
	sensitive := []string{
		"API_KEY",
		"DATABASE_PASSWORD", // pragma: allowlist secret
		"DB_PASS",           // pragma: allowlist secret
		"PASS_PHRASE",       // pragma: allowlist secret
		"JWT_SIGNING_KEY",   // pragma: allowlist secret
		"GITHUB_TOKEN",      // pragma: allowlist secret
		"AUTH_HEADER",       // pragma: allowlist secret
		"SESSION_SECRET",    // pragma: allowlist secret
		"POSTGRES_DSN",
		"KEY",
	}
	for _, k := range sensitive {
		if !IsSensitiveEnvKey(k) {
			t.Errorf("expected IsSensitiveEnvKey(%q) = true", k)
		}
	}

	nonSensitive := []string{"", "   ", "TZ", "PUID", "PGID", "KEYBOARD_LAYOUT", "BYPASS_CACHE", "PORT", "HOST"}
	for _, k := range nonSensitive {
		if IsSensitiveEnvKey(k) {
			t.Errorf("expected IsSensitiveEnvKey(%q) = false", k)
		}
	}
}

func TestValidateDockerNetworkRef(t *testing.T) {
	valid := []string{"bridge", "br0", "br0.10", "my_net-1", "0123456789ab", strings.Repeat("a", 64)}
	for _, ref := range valid {
		if err := ValidateDockerNetworkRef(ref); err != nil {
			t.Errorf("ValidateDockerNetworkRef(%q) unexpected error: %v", ref, err)
		}
	}

	invalid := []string{"", strings.Repeat("a", 129), "../net", "a/b", `a\b`, "a\x00b", "my net", "-flag", "bad$net"}
	for _, ref := range invalid {
		if err := ValidateDockerNetworkRef(ref); err == nil {
			t.Errorf("ValidateDockerNetworkRef(%q) expected error", ref)
		}
	}
}

func TestExecCommandWithEnvAndDir(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	out, err := ExecCommandWithEnvAndDir(ctx, dir, []string{"UMA_TEST_ENV=allowlisted_val"}, "/bin/sh", "-c", "pwd && printf '%s' \"$UMA_TEST_ENV\"")
	if err != nil {
		t.Fatalf("unexpected error: %v (out=%q)", err, out)
	}
	resolvedDir, _ := filepath.EvalSymlinks(dir)
	if !strings.Contains(out, resolvedDir) && !strings.Contains(out, dir) {
		t.Fatalf("expected pwd %q in output %q", dir, out)
	}
	if !strings.Contains(out, "allowlisted_val") {
		t.Fatalf("expected allowlisted env in output %q", out)
	}

	// Non-zero exit should return combined output verbatim plus error.
	badFile := filepath.Join(dir, "missing-target")
	_ = os.Remove(badFile)
	failOut, failErr := ExecCommandWithEnvAndDir(ctx, dir, nil, "/bin/sh", "-c", "echo boom-err >&2; exit 2")
	if failErr == nil || !strings.Contains(failOut, "boom-err") {
		t.Fatalf("expected error with verbatim output, got out=%q err=%v", failOut, failErr)
	}
}
