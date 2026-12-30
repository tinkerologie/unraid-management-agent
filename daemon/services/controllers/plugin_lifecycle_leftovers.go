package controllers

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/plugininventory"
)

// runUpdateCommand updates link from the candidate that "plugin check" cached.
func (h *operationHandle) runUpdateCommand(opCtx context.Context, link string) error {
	return h.runPackageCommand(opCtx, filepath.Join(h.svc.resolver.CandidateDir, link), link, "update", link)
}

// runPackageCommand runs an install or update of manifestPath. The plugin CLI
// downloads packages straight to their final path and later reuses any file
// found there that has no checksum, so an interrupted run must not leave a
// partial package behind for the next one.
func (h *operationHandle) runPackageCommand(opCtx context.Context, manifestPath, link string, args ...string) error {
	absent := h.svc.absentPackageFiles(manifestPath, link)
	registered := false
	err := h.runCommand(opCtx, h.svc.commandTimeout, func(line string, truncated bool) {
		// Printed once every file is complete and the plugin is registered.
		if line == "plugin: "+link+" installed" || line == "plugin: "+link+" updated" {
			registered = true
		}
		h.AppendLine(line, truncated)
	}, args...)
	if !registered && wasInterrupted(err) {
		h.svc.removePackageFiles(absent)
	}
	return err
}

// wasInterrupted reports whether a command was cancelled, timed out or killed,
// as opposed to exiting with its own error.
func wasInterrupted(err error) bool {
	var exitErr *exec.ExitError
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		(errors.As(err, &exitErr) && !exitErr.Exited())
}

// absentPackageFiles returns the files, relative to bootDir, that a manifest
// names inside its own plugin directory and that do not exist yet.
func (s *PluginLifecycleService) absentPackageFiles(manifestPath, link string) []string {
	manifest, err := plugininventory.ParseManifestFile(manifestPath)
	if err != nil {
		logger.Debug("PluginLifecycle: cannot list package files of %q: %v", link, err)
		return nil
	}
	var absent []string
	for _, name := range manifest.Files {
		rel, err := filepath.Rel(s.bootDir, name)
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		dir, _, nested := strings.Cut(rel, string(filepath.Separator))
		if !nested || (dir != manifest.Name && dir != trimPluginExt(link)) || lib.IsProtectedPluginName(dir) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(s.bootDir, rel)); errors.Is(err, os.ErrNotExist) {
			absent = append(absent, rel)
		}
	}
	return absent
}

// removePackageFiles deletes regular files relative to bootDir, never following
// a symlink in any path component below it.
func (s *PluginLifecycleService) removePackageFiles(files []string) {
	root, err := filepath.EvalSymlinks(s.bootDir)
	if err != nil {
		return
	}
	for _, rel := range files {
		path := filepath.Join(root, rel)
		if dir, err := filepath.EvalSymlinks(filepath.Dir(path)); err != nil || dir != filepath.Dir(path) {
			continue
		}
		if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
			continue
		}
		if err := os.Remove(path); err != nil {
			logger.Warning("PluginLifecycle: failed to remove interrupted package file %q: %v", path, err)
			continue
		}
		logger.Info("PluginLifecycle: removed interrupted package file %q", path)
	}
}
