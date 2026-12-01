package lib

import (
	"cmp"
	"slices"
	"strings"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

// Standard Docker Compose container label keys.
const (
	ComposeLabelProject     = "com.docker.compose.project"
	ComposeLabelService     = "com.docker.compose.service"
	ComposeLabelWorkingDir  = "com.docker.compose.project.working_dir"
	ComposeLabelConfigFiles = "com.docker.compose.project.config_files"
)

// ExtractComposeMetadata parses Docker Compose metadata strictly from
// com.docker.compose.* container labels. Returns nil when the container does
// not carry a non-empty com.docker.compose.project label so non-Compose
// containers degrade honestly rather than guessing from container names.
func ExtractComposeMetadata(labels map[string]string) *dto.ComposeMetadata {
	if len(labels) == 0 {
		return nil
	}

	project := strings.TrimSpace(labels[ComposeLabelProject])
	if project == "" {
		return nil
	}

	meta := &dto.ComposeMetadata{
		Project:    project,
		Service:    strings.TrimSpace(labels[ComposeLabelService]),
		WorkingDir: strings.TrimSpace(labels[ComposeLabelWorkingDir]),
	}

	if rawFiles := strings.TrimSpace(labels[ComposeLabelConfigFiles]); rawFiles != "" {
		parts := strings.Split(rawFiles, ",")
		configFiles := make([]string, 0, len(parts))
		for _, part := range parts {
			if cleaned := strings.TrimSpace(part); cleaned != "" {
				configFiles = append(configFiles, cleaned)
			}
		}
		if len(configFiles) > 0 {
			meta.ConfigFiles = configFiles
		}
	}

	return meta
}

// ApplyComposeMetadata populates or clears Compose metadata fields on info
// using ExtractComposeMetadata so all construction and overlay paths stay consistent.
func ApplyComposeMetadata(info *dto.ContainerInfo, labels map[string]string) {
	if info == nil {
		return
	}

	meta := ExtractComposeMetadata(labels)
	if meta == nil {
		info.ComposeProject = ""
		info.ComposeService = ""
		info.ComposeWorkingDir = ""
		info.ComposeConfigFiles = nil
		return
	}

	info.ComposeProject = meta.Project
	info.ComposeService = meta.Service
	info.ComposeWorkingDir = meta.WorkingDir
	info.ComposeConfigFiles = meta.ConfigFiles
}

// GroupContainersByCompose groups containers deterministically by their
// label-derived Compose project. Non-Compose containers are placed in
// Standalone and are never grouped by container name heuristics.
func GroupContainersByCompose(containers []dto.ContainerInfo) dto.ComposeProjectListResponse {
	sorted := slices.Clone(containers)
	slices.SortFunc(sorted, func(a, b dto.ContainerInfo) int {
		if c := cmp.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})

	type projectAcc struct {
		summary  dto.ComposeProjectSummary
		services map[string]struct{}
	}

	byProject := make(map[string]*projectAcc)
	standalone := make([]dto.ContainerInfo, 0)

	for _, c := range sorted {
		if c.ComposeProject == "" {
			standalone = append(standalone, c)
			continue
		}

		acc, ok := byProject[c.ComposeProject]
		if !ok {
			acc = &projectAcc{
				summary: dto.ComposeProjectSummary{
					Project:     c.ComposeProject,
					WorkingDir:  c.ComposeWorkingDir,
					ConfigFiles: slices.Clone(c.ComposeConfigFiles),
					Services:    []string{},
					Containers:  []dto.ContainerInfo{},
				},
				services: make(map[string]struct{}),
			}
			byProject[c.ComposeProject] = acc
		}
		if acc.summary.WorkingDir == "" && c.ComposeWorkingDir != "" {
			acc.summary.WorkingDir = c.ComposeWorkingDir
		}
		if len(acc.summary.ConfigFiles) == 0 && len(c.ComposeConfigFiles) > 0 {
			acc.summary.ConfigFiles = slices.Clone(c.ComposeConfigFiles)
		}
		if c.ComposeService != "" {
			acc.services[c.ComposeService] = struct{}{}
		}
		if c.State == "running" {
			acc.summary.RunningCount++
		}
		acc.summary.TotalCount++
		acc.summary.Containers = append(acc.summary.Containers, c)
	}

	projects := make([]dto.ComposeProjectSummary, 0, len(byProject))
	for _, acc := range byProject {
		for svc := range acc.services {
			acc.summary.Services = append(acc.summary.Services, svc)
		}
		slices.Sort(acc.summary.Services)
		projects = append(projects, acc.summary)
	}
	slices.SortFunc(projects, func(a, b dto.ComposeProjectSummary) int {
		return cmp.Compare(a.Project, b.Project)
	})

	return dto.ComposeProjectListResponse{
		Projects:   projects,
		Standalone: standalone,
	}
}
