package communityapps

import (
	"context"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/tinkerologie/unraid-management-agent/daemon/services/internal/usertemplate"
)

const (
	dockerManagedLabel = "net.unraid.docker.managed"
	dockerManagedValue = "dockerman"
)

// UserTemplatesDir returns the host path to Docker Manager's native user templates directory.
func (s *Service) UserTemplatesDir() string {
	if s == nil {
		return ""
	}
	return filepath.Join(s.hostRoot, userTemplatesDir)
}

// InstalledCatalogLink reads only the standard link from the native user
// template of a Docker Manager container. An empty result means unknown origin.
func (s *Service) InstalledCatalogLink(ctx context.Context, name string, labels map[string]string) string {
	if labels[dockerManagedLabel] != dockerManagedValue {
		return ""
	}

	template, ok := usertemplate.Find(ctx, filepath.Join(s.hostRoot, userTemplatesDir), name, nil)
	if !ok || len(template.TemplateURLs) != 1 {
		return ""
	}
	return publicCatalogLink(strings.TrimSpace(template.TemplateURLs[0]))
}

func publicCatalogLink(value string) string {
	if safeNativeURL(value) == "" || strings.ContainsAny(value, "?#") {
		return ""
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Hostname() == "" || strings.ContainsAny(parsed.Host, "[]") {
		return ""
	}
	return value
}
