package controllers

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

var composeRecreatesInProgress sync.Map

type composeExecFunc func(ctx context.Context, dir string, env []string, command string, args ...string) (string, error)
type composeResolveFunc func(ctx context.Context, env []string) (string, []string, error)

func reserveComposeTarget(project, service string) (func(), error) {
	key := project + "\x00" + service
	if _, busy := composeRecreatesInProgress.LoadOrStore(key, struct{}{}); busy {
		return nil, fmt.Errorf("a compose recreate operation is already in progress for %s/%s", project, service)
	}
	return func() {
		composeRecreatesInProgress.Delete(key)
	}, nil
}

// ComposeRecreate recreates a single Compose-managed container from its verified
// com.docker.compose.* labels. Config paths are never taken from callers,
// preflight config validation runs before any lock/mutation, and sibling
// services are untouched via --no-deps.
func (dc *DockerController) ComposeRecreate(ctx context.Context, containerRef string) (*dto.ComposeRecreateResult, error) {
	if err := lib.ValidateContainerRef(containerRef); err != nil {
		return nil, fmt.Errorf("invalid container reference: %w", err)
	}

	if err := dc.initClient(); err != nil {
		return nil, err
	}

	opCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	inspected, err := dc.inspectComposeTarget(opCtx, containerRef)
	if err != nil {
		return nil, err
	}
	containerName := strings.TrimPrefix(inspected.Container.Name, "/")

	meta, configFiles, workingDir, err := validatedComposeTarget(inspected.Container.Config.Labels)
	if err != nil {
		return nil, err
	}

	env := composeAllowlistedEnv(dc.client.DaemonHost())
	resolveFn := dc.resolveComposeCLI
	binary, basePrefix, err := resolveFn(opCtx, env)
	if err != nil {
		return nil, err
	}

	baseArgs := buildComposeBaseArgs(basePrefix, meta.Project, workingDir, configFiles)
	execFn := dc.composeExec()

	// Non-mutating preflight validation runs before acquiring any mutation lock.
	if err := runComposePreflight(opCtx, execFn, workingDir, env, binary, baseArgs, meta.Project, meta.Service); err != nil {
		return nil, err
	}

	releaseCompose, err := reserveComposeTarget(meta.Project, meta.Service)
	if err != nil {
		return nil, err
	}
	defer releaseCompose()

	releaseUpdate, err := reserveDockerUpdate(inspected.Container.ID, containerName)
	if err != nil {
		return nil, err
	}
	defer releaseUpdate()

	// Re-inspect under lock so container identity and Compose labels cannot drift.
	reinspected, err := dc.inspectComposeTarget(opCtx, inspected.Container.ID)
	if err != nil {
		return nil, err
	}
	reMeta, reFiles, reWorkDir, err := validatedComposeTarget(reinspected.Container.Config.Labels)
	if err != nil {
		return nil, err
	}
	if reMeta.Project != meta.Project || reMeta.Service != meta.Service || reWorkDir != workingDir || !slices.Equal(reFiles, configFiles) {
		return nil, fmt.Errorf("container %q compose metadata changed before recreate", containerName)
	}

	wasRunning := reinspected.Container.State != nil && reinspected.Container.State.Running
	upArgs := append(slices.Clone(baseArgs), "up", "--force-recreate", "--no-deps")
	if wasRunning {
		upArgs = append(upArgs, "-d")
	} else {
		upArgs = append(upArgs, "--no-start")
	}
	upArgs = append(upArgs, "--", meta.Service)

	logger.Info("Recreating compose service %s/%s (container=%s, running=%v)", meta.Project, meta.Service, containerName, wasRunning)

	out, err := execFn(opCtx, workingDir, env, binary, upArgs...)
	if err != nil {
		msg := strings.TrimSpace(out)
		if msg != "" {
			return nil, fmt.Errorf("docker compose recreate failed for %s/%s: %s: %w", meta.Project, meta.Service, msg, err)
		}
		return nil, fmt.Errorf("docker compose recreate failed for %s/%s: %w", meta.Project, meta.Service, err)
	}

	containerNumber := strings.TrimSpace(inspected.Container.Config.Labels["com.docker.compose.container-number"])
	newContainerID := dc.resolveRecreatedComposeContainerID(opCtx, meta.Project, meta.Service, containerNumber, inspected.Container.ID, containerName)

	return &dto.ComposeRecreateResult{
		ContainerID:    shortID(inspected.Container.ID),
		ContainerName:  containerName,
		NewContainerID: newContainerID,
		Project:        meta.Project,
		Service:        meta.Service,
		WorkingDir:     workingDir,
		ConfigFiles:    configFiles,
		Recreated:      true,
		Message:        fmt.Sprintf("Recreated compose service %q in project %q", meta.Service, meta.Project),
		Timestamp:      time.Now(),
	}, nil
}

func (dc *DockerController) resolveRecreatedComposeContainerID(ctx context.Context, project, service, containerNumber, oldID, oldName string) string {
	// Prefer a verified lookup by the original container name so scaled services do not pick a sibling replica.
	if oldName != "" {
		if updatedInspect, inspectErr := dc.client.ContainerInspect(ctx, oldName, client.ContainerInspectOptions{}); inspectErr == nil &&
			updatedInspect.Container.ID != "" && updatedInspect.Container.ID != oldID && updatedInspect.Container.Config != nil {
			m := lib.ExtractComposeMetadata(updatedInspect.Container.Config.Labels)
			if m != nil && m.Project == project && m.Service == service {
				gotNum := strings.TrimSpace(updatedInspect.Container.Config.Labels["com.docker.compose.container-number"])
				if containerNumber == "" || gotNum == "" || gotNum == containerNumber {
					return shortID(updatedInspect.Container.ID)
				}
			}
		}
	}

	listRes, err := dc.client.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return ""
	}

	var exactNumMatches []string
	var serviceMatches []string
	for _, item := range listRes.Items {
		if item.ID == "" || item.ID == oldID {
			continue
		}
		m := lib.ExtractComposeMetadata(item.Labels)
		if m == nil || m.Project != project || m.Service != service {
			continue
		}
		serviceMatches = append(serviceMatches, shortID(item.ID))
		if containerNumber != "" && strings.TrimSpace(item.Labels["com.docker.compose.container-number"]) == containerNumber {
			exactNumMatches = append(exactNumMatches, shortID(item.ID))
		}
	}

	if len(exactNumMatches) == 1 {
		return exactNumMatches[0]
	}
	if containerNumber == "" && len(serviceMatches) == 1 {
		return serviceMatches[0]
	}
	return ""
}

func (dc *DockerController) inspectComposeTarget(ctx context.Context, containerRef string) (client.ContainerInspectResult, error) {
	res, err := dc.client.ContainerInspect(ctx, containerRef, client.ContainerInspectOptions{})
	if err != nil {
		if errdefs.IsNotFound(err) {
			return client.ContainerInspectResult{}, fmt.Errorf("container %q not found: %w", containerRef, err)
		}
		return client.ContainerInspectResult{}, fmt.Errorf("failed to inspect container %q: %w", containerRef, err)
	}
	if res.Container.ID == "" || res.Container.Config == nil {
		return client.ContainerInspectResult{}, fmt.Errorf("incomplete container inspection data for %q", containerRef)
	}
	return res, nil
}

func validatedComposeTarget(labels map[string]string) (*dto.ComposeMetadata, []string, string, error) {
	meta := lib.ExtractComposeMetadata(labels)
	if meta == nil {
		return nil, nil, "", fmt.Errorf("container is not managed by Docker Compose (missing %s label)", lib.ComposeLabelProject)
	}
	if meta.Service == "" {
		return nil, nil, "", fmt.Errorf("container is missing required %s label", lib.ComposeLabelService)
	}
	if len(meta.ConfigFiles) == 0 {
		return nil, nil, "", fmt.Errorf("container is missing required %s label", lib.ComposeLabelConfigFiles)
	}

	cleanFiles := make([]string, 0, len(meta.ConfigFiles))
	for _, rawPath := range meta.ConfigFiles {
		cleaned, err := validateAbsoluteRegularFile(rawPath)
		if err != nil {
			return nil, nil, "", fmt.Errorf("invalid compose config file %q from label: %w", rawPath, err)
		}
		cleanFiles = append(cleanFiles, cleaned)
	}

	var cleanWorkDir string
	if meta.WorkingDir != "" {
		var err error
		cleanWorkDir, err = validateAbsoluteDirectory(meta.WorkingDir)
		if err != nil {
			return nil, nil, "", fmt.Errorf("invalid compose working_dir %q from label: %w", meta.WorkingDir, err)
		}
	}

	return meta, cleanFiles, cleanWorkDir, nil
}

func validateAbsolutePathBase(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("path cannot be empty")
	}
	if strings.ContainsRune(raw, '\x00') {
		return "", fmt.Errorf("path contains null byte")
	}
	if !filepath.IsAbs(raw) {
		return "", fmt.Errorf("path must be absolute")
	}
	for _, seg := range strings.Split(raw, string(filepath.Separator)) {
		if seg == ".." {
			return "", fmt.Errorf("path cannot contain parent traversal")
		}
	}
	return filepath.Clean(raw), nil
}

func validateAbsoluteRegularFile(raw string) (string, error) {
	cleaned, err := validateAbsolutePathBase(raw)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(cleaned)
	if err != nil {
		return "", fmt.Errorf("cannot stat file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("expected regular file, got mode %s", info.Mode().Type())
	}
	return cleaned, nil
}

func validateAbsoluteDirectory(raw string) (string, error) {
	cleaned, err := validateAbsolutePathBase(raw)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(cleaned)
	if err != nil {
		return "", fmt.Errorf("cannot stat directory: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("expected directory, got file")
	}
	return cleaned, nil
}

func composeAllowlistedEnv(daemonHost string) []string {
	if daemonHost == "" {
		daemonHost = "unix:///var/run/docker.sock"
	}
	home := os.Getenv("HOME")
	if home == "" {
		home = os.TempDir()
	}
	env := []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=" + home,
		"DOCKER_HOST=" + daemonHost,
	}
	if v := os.Getenv("DOCKER_TLS_VERIFY"); v != "" {
		env = append(env, "DOCKER_TLS_VERIFY="+v)
	}
	if v := os.Getenv("DOCKER_CERT_PATH"); v != "" {
		env = append(env, "DOCKER_CERT_PATH="+v)
	}
	return env
}

func buildComposeBaseArgs(prefix []string, project, workingDir string, configFiles []string) []string {
	args := make([]string, 0, len(prefix)+4+len(configFiles)*2)
	args = append(args, prefix...)
	args = append(args, "--project-name", project)
	if workingDir != "" {
		args = append(args, "--project-directory", workingDir)
	}
	for _, f := range configFiles {
		args = append(args, "-f", f)
	}
	return args
}

func runComposePreflight(
	ctx context.Context,
	execFn composeExecFunc,
	workingDir string,
	env []string,
	binary string,
	baseArgs []string,
	project string,
	service string,
) error {
	configArgs := append(slices.Clone(baseArgs), "config", "-q")
	if out, err := execFn(ctx, workingDir, env, binary, configArgs...); err != nil {
		msg := strings.TrimSpace(out)
		if msg != "" {
			return fmt.Errorf("compose config validation failed for project %q: %s: %w", project, msg, err)
		}
		return fmt.Errorf("compose config validation failed for project %q: %w", project, err)
	}

	servicesArgs := append(slices.Clone(baseArgs), "config", "--services")
	servicesOut, err := execFn(ctx, workingDir, env, binary, servicesArgs...)
	if err != nil {
		msg := strings.TrimSpace(servicesOut)
		if msg != "" {
			return fmt.Errorf("failed to list compose services for project %q: %s: %w", project, msg, err)
		}
		return fmt.Errorf("failed to list compose services for project %q: %w", project, err)
	}

	foundService := false
	for _, line := range strings.Split(servicesOut, "\n") {
		if strings.TrimSpace(line) == service {
			foundService = true
			break
		}
	}
	if !foundService {
		return fmt.Errorf("service %q not found in compose configuration for project %q", service, project)
	}

	return nil
}

func (dc *DockerController) composeExec() composeExecFunc {
	if dc.composeExecFn != nil {
		return dc.composeExecFn
	}
	return lib.ExecCommandWithEnvAndDir
}

func (dc *DockerController) resolveComposeCLI(ctx context.Context, env []string) (string, []string, error) {
	if dc.composeResolveFn != nil {
		return dc.composeResolveFn(ctx, env)
	}
	if lib.CommandExists("docker") {
		if _, err := dc.composeExec()(ctx, "", env, "docker", "compose", "version"); err == nil {
			return "docker", []string{"compose"}, nil
		}
	}
	if lib.CommandExists("docker-compose") {
		return "docker-compose", nil, nil
	}
	return "", nil, fmt.Errorf("docker compose CLI is not available on this host")
}
