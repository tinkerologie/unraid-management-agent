package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
)

type composeInspectEngine struct {
	container container.InspectResponse
	image     *image.InspectResponse
	listItems []container.Summary
	notFound  bool
}

func (e *composeInspectEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if strings.HasSuffix(r.URL.Path, "/_ping") || r.URL.Path == "/version" {
		_ = json.NewEncoder(w).Encode(map[string]any{"ApiVersion": "1.48"})
		return
	}
	if r.URL.Path == "/containers/json" || strings.HasSuffix(r.URL.Path, "/containers/json") {
		_ = json.NewEncoder(w).Encode(e.listItems)
		return
	}
	if strings.Contains(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/json") {
		if e.notFound {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "No such container"})
			return
		}
		_ = json.NewEncoder(w).Encode(e.container)
		return
	}
	if strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json") {
		if e.image != nil {
			_ = json.NewEncoder(w).Encode(e.image)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "No such image"})
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

func TestComposeRecreateSuccessAndModes(t *testing.T) {
	for _, running := range []bool{true, false} {
		name := "stopped"
		wantFlag := "--no-start"
		if running {
			name = "running"
			wantFlag = "-d"
		}
		t.Run(name, func(t *testing.T) {
			stackDir := t.TempDir()
			composeFile := filepath.Join(stackDir, "compose.yaml")
			if err := os.WriteFile(composeFile, []byte("services:\n  web:\n    image: nginx:alpine\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			origID := "1111111111111111111111111111111111111111111111111111111111111111"
			recreatedID := "2222222222222222222222222222222222222222222222222222222222222222"
			engine := &composeInspectEngine{
				container: container.InspectResponse{
					ID:    origID,
					Name:  "/media-web",
					State: &container.State{Running: running, Status: container.ContainerState(name)},
					Config: &container.Config{
						Labels: map[string]string{
							"com.docker.compose.project":              "media",
							"com.docker.compose.service":              "web",
							"com.docker.compose.project.working_dir":  stackDir,
							"com.docker.compose.project.config_files": composeFile,
						},
					},
				},
			}
			srv := httptest.NewServer(engine)
			t.Cleanup(srv.Close)
			t.Setenv("DOCKER_HOST", srv.URL)
			t.Setenv("LEAKED_UNRELATED_SECRET", "should-not-pass-through") // pragma: allowlist secret

			var recorded [][]string
			var recordedEnv []string
			var recordedDir string
			dc := NewDockerController()
			dc.composeResolveFn = func(context.Context, []string) (string, []string, error) {
				return "docker", []string{"compose"}, nil
			}
			dc.composeExecFn = func(_ context.Context, dir string, env []string, binary string, args ...string) (string, error) {
				call := append([]string{binary}, args...)
				recorded = append(recorded, call)
				recordedEnv = env
				recordedDir = dir
				if slices.Contains(args, "--services") {
					return "db\nweb\n", nil
				}
				if slices.Contains(args, "up") {
					engine.container.ID = recreatedID
					return "Recreated web", nil
				}
				return "", nil
			}

			res, err := dc.ComposeRecreate(context.Background(), "media-web")
			if err != nil {
				t.Fatalf("ComposeRecreate failed: %v", err)
			}
			if !res.Recreated || res.Project != "media" || res.Service != "web" || res.NewContainerID != recreatedID[:12] {
				t.Fatalf("unexpected result: %+v", res)
			}
			if recordedDir != stackDir {
				t.Fatalf("working dir = %q, want %q", recordedDir, stackDir)
			}
			if len(recorded) != 3 {
				t.Fatalf("expected 3 commands (config -q, config --services, up), got %d: %v", len(recorded), recorded)
			}
			upCmd := recorded[2]
			if !slices.Contains(upCmd, "--force-recreate") || !slices.Contains(upCmd, "--no-deps") || !slices.Contains(upCmd, wantFlag) || upCmd[len(upCmd)-1] != "web" {
				t.Fatalf("unexpected up command: %v (want flag %s)", upCmd, wantFlag)
			}
			if !slices.Contains(recordedEnv, "DOCKER_HOST="+srv.URL) {
				t.Fatalf("expected pinned DOCKER_HOST=%s in env: %v", srv.URL, recordedEnv)
			}
			for _, e := range recordedEnv {
				if strings.HasPrefix(e, "LEAKED_UNRELATED_SECRET=") {
					t.Fatalf("non-allowlisted env var leaked into compose execution: %s", e)
				}
			}
		})
	}
}

func TestComposeRecreateValidationAndPreflightFailures(t *testing.T) {
	stackDir := t.TempDir()
	composeFile := filepath.Join(stackDir, "compose.yaml")
	if err := os.WriteFile(composeFile, []byte("services:\n  web:\n    image: nginx:alpine\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	dc := NewDockerController()
	if _, err := dc.ComposeRecreate(context.Background(), "../bad"); err == nil {
		t.Fatal("expected error for invalid container ref")
	}

	t.Run("not found", func(t *testing.T) {
		srv := httptest.NewServer(&composeInspectEngine{notFound: true})
		t.Cleanup(srv.Close)
		t.Setenv("DOCKER_HOST", srv.URL)
		_, err := NewDockerController().ComposeRecreate(context.Background(), "missing")
		if err == nil || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("expected not found error, got %v", err)
		}
	})

	cases := []struct {
		name      string
		labels    map[string]string
		execFn    composeExecFunc
		wantInErr string
	}{
		{
			name:      "non-compose container",
			labels:    map[string]string{"other": "1"},
			wantInErr: "not managed by Docker Compose",
		},
		{
			name: "missing service label",
			labels: map[string]string{
				"com.docker.compose.project":              "media",
				"com.docker.compose.project.config_files": composeFile,
			},
			wantInErr: "com.docker.compose.service",
		},
		{
			name: "missing config_files label",
			labels: map[string]string{
				"com.docker.compose.project": "media",
				"com.docker.compose.service": "web",
			},
			wantInErr: "com.docker.compose.project.config_files",
		},
		{
			name: "relative or traversal path in label",
			labels: map[string]string{
				"com.docker.compose.project":              "media",
				"com.docker.compose.service":              "web",
				"com.docker.compose.project.config_files": stackDir + "/../compose.yaml",
			},
			wantInErr: "parent traversal",
		},
		{
			name: "missing file on disk",
			labels: map[string]string{
				"com.docker.compose.project":              "media",
				"com.docker.compose.service":              "web",
				"com.docker.compose.project.config_files": filepath.Join(stackDir, "nope.yaml"),
			},
			wantInErr: "cannot stat file",
		},
		{
			name: "config_files points to directory",
			labels: map[string]string{
				"com.docker.compose.project":              "media",
				"com.docker.compose.service":              "web",
				"com.docker.compose.project.config_files": stackDir,
			},
			wantInErr: "expected regular file",
		},
		{
			name: "working_dir points to file",
			labels: map[string]string{
				"com.docker.compose.project":              "media",
				"com.docker.compose.service":              "web",
				"com.docker.compose.project.working_dir":  composeFile,
				"com.docker.compose.project.config_files": composeFile,
			},
			wantInErr: "expected directory",
		},
		{
			name: "preflight config -q failure aborts verbatim without mutating",
			labels: map[string]string{
				"com.docker.compose.project":              "media",
				"com.docker.compose.service":              "web",
				"com.docker.compose.project.config_files": composeFile,
			},
			execFn: func(_ context.Context, _ string, _ []string, _ string, args ...string) (string, error) {
				if slices.Contains(args, "up") {
					t.Fatal("up must not run when preflight config validation fails")
				}
				return "yaml: line 3: invalid mapping", errors.New("exit status 1")
			},
			wantInErr: "yaml: line 3: invalid mapping",
		},
		{
			name: "service missing from compose config",
			labels: map[string]string{
				"com.docker.compose.project":              "media",
				"com.docker.compose.service":              "web",
				"com.docker.compose.project.config_files": composeFile,
			},
			execFn: func(_ context.Context, _ string, _ []string, _ string, args ...string) (string, error) {
				if slices.Contains(args, "up") {
					t.Fatal("up must not run when target service is absent from compose file")
				}
				if slices.Contains(args, "--services") {
					return "db\ncache\n", nil
				}
				return "", nil
			},
			wantInErr: "not found in compose configuration",
		},
		{
			name: "up failure returns verbatim output",
			labels: map[string]string{
				"com.docker.compose.project":              "media",
				"com.docker.compose.service":              "web",
				"com.docker.compose.project.config_files": composeFile,
			},
			execFn: func(_ context.Context, _ string, _ []string, _ string, args ...string) (string, error) {
				if slices.Contains(args, "--services") {
					return "web\n", nil
				}
				if slices.Contains(args, "up") {
					return "port 80 already allocated", errors.New("exit status 1")
				}
				return "", nil
			},
			wantInErr: "port 80 already allocated",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			engine := &composeInspectEngine{
				container: container.InspectResponse{
					ID:     "3333333333333333333333333333333333333333333333333333333333333333",
					Name:   "/web",
					Config: &container.Config{Labels: tc.labels},
				},
			}
			srv := httptest.NewServer(engine)
			t.Cleanup(srv.Close)
			t.Setenv("DOCKER_HOST", srv.URL)

			ctrl := NewDockerController()
			ctrl.composeResolveFn = func(context.Context, []string) (string, []string, error) {
				return "docker", []string{"compose"}, nil
			}
			ctrl.composeExecFn = tc.execFn

			_, err := ctrl.ComposeRecreate(context.Background(), "web")
			if err == nil || !strings.Contains(err.Error(), tc.wantInErr) {
				t.Fatalf("got err=%v, want substring %q", err, tc.wantInErr)
			}
		})
	}
}

func TestComposeTargetReservationConflict(t *testing.T) {
	release, err := reserveComposeTarget("media", "web")
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	if _, err := reserveComposeTarget("media", "web"); err == nil {
		t.Fatal("expected conflict error on concurrent reserveComposeTarget")
	}
}

func TestComposeHelpersAndCLIDiscovery(t *testing.T) {
	if _, err := validateAbsolutePathBase(""); err == nil {
		t.Fatal("expected empty path error")
	}
	if _, err := validateAbsolutePathBase("/tmp/a\x00b"); err == nil {
		t.Fatal("expected NUL path error")
	}
	if _, err := validateAbsolutePathBase("relative/file.yml"); err == nil {
		t.Fatal("expected relative path error")
	}
	if _, err := validateAbsoluteDirectory(filepath.Join(t.TempDir(), "does-not-exist")); err == nil {
		t.Fatal("expected missing dir error")
	}

	t.Setenv("HOME", "")
	t.Setenv("DOCKER_TLS_VERIFY", "1")
	t.Setenv("DOCKER_CERT_PATH", "/etc/docker/certs")
	env := composeAllowlistedEnv("")
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "DOCKER_HOST=unix:///var/run/docker.sock") ||
		!strings.Contains(joined, "DOCKER_TLS_VERIFY=1") ||
		!strings.Contains(joined, "DOCKER_CERT_PATH=/etc/docker/certs") {
		t.Fatalf("unexpected allowlisted env: %v", env)
	}

	// Fake bin dir for resolveComposeCLI: docker compose plugin, docker-compose fallback, and missing binary.
	binDir := t.TempDir()
	dockerBin := filepath.Join(binDir, "docker")
	if err := os.WriteFile(dockerBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	ctrl := NewDockerController()
	if execFn := ctrl.composeExec(); execFn == nil {
		t.Fatal("expected non-nil default composeExec")
	}
	bin, prefix, err := ctrl.resolveComposeCLI(context.Background(), []string{"PATH=" + binDir})
	if err != nil || bin != "docker" || !slices.Equal(prefix, []string{"compose"}) {
		t.Fatalf("expected docker compose plugin, got bin=%q prefix=%v err=%v", bin, prefix, err)
	}

	// Failing docker compose falls back to standalone docker-compose.
	if err := os.WriteFile(dockerBin, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	dcBin := filepath.Join(binDir, "docker-compose")
	if err := os.WriteFile(dcBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	bin, prefix, err = ctrl.resolveComposeCLI(context.Background(), []string{"PATH=" + binDir})
	if err != nil || bin != "docker-compose" || prefix != nil {
		t.Fatalf("expected docker-compose fallback, got bin=%q prefix=%v err=%v", bin, prefix, err)
	}

	// Empty PATH fails cleanly.
	t.Setenv("PATH", t.TempDir())
	if _, _, err := ctrl.resolveComposeCLI(context.Background(), nil); err == nil {
		t.Fatal("expected error when no compose binary in PATH")
	}

	// Special file (FIFO) must be rejected so Compose cannot block on it.
	fifoPath := filepath.Join(t.TempDir(), "compose.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := validateAbsoluteRegularFile(fifoPath); err == nil {
		t.Fatal("expected validateAbsoluteRegularFile to reject FIFO")
	}

	// Replacement resolution: prefers verified old-name/container-number match, leaves empty when ambiguous across replicas.
	origID := "1111111111111111111111111111111111111111111111111111111111111111"
	renamedNewID := "4444444444444444444444444444444444444444444444444444444444444444"
	siblingID := "5555555555555555555555555555555555555555555555555555555555555555"
	renameEngine := &composeInspectEngine{
		notFound: true,
		listItems: []container.Summary{
			{
				ID:     siblingID,
				Labels: map[string]string{"com.docker.compose.project": "media", "com.docker.compose.service": "web", "com.docker.compose.container-number": "2"},
			},
			{
				ID:     renamedNewID,
				Labels: map[string]string{"com.docker.compose.project": "media", "com.docker.compose.service": "web", "com.docker.compose.container-number": "1"},
			},
		},
	}
	srv := httptest.NewServer(renameEngine)
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	t.Setenv("DOCKER_HOST", srv.URL)
	ctrl2 := NewDockerController()
	if err := ctrl2.initClient(); err != nil {
		t.Fatal(err)
	}
	if got := ctrl2.resolveRecreatedComposeContainerID(context.Background(), "media", "web", "1", origID, "old-name"); got != renamedNewID[:12] {
		t.Fatalf("expected instance-1 replacement ID %q, got %q", renamedNewID[:12], got)
	}
	// Ambiguous replicas without container-number must return empty string rather than picking a sibling.
	if got := ctrl2.resolveRecreatedComposeContainerID(context.Background(), "media", "web", "", origID, "old-name"); got != "" {
		t.Fatalf("expected empty NewContainerID when multiple replicas exist without container-number, got %q", got)
	}
	renameEngine.listItems = nil
	if got := ctrl2.resolveRecreatedComposeContainerID(context.Background(), "media", "web", "1", origID, "old-name"); got != "" {
		t.Fatalf("expected empty NewContainerID when replacement cannot be verified, got %q", got)
	}
}
