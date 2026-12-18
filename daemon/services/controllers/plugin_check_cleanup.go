package controllers

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

// pluginTempDir allows temp files named prefix* directly inside dir.
type pluginTempDir struct {
	dir    string
	prefix string
}

// pluginTempScanner finds temp files owned by a cancelled `plugin check`
// process group. The native validator creates /tmp/validate-plugin-* with a
// hardcoded tempnam('/tmp', ...) and downloads into it with wget; SIGKILL leaves
// those files behind on Unraid's RAM-backed rootfs (issue #397).
type pluginTempScanner struct {
	procRoot string
	allowed  []pluginTempDir
}

var pluginCheckTempScanner = pluginTempScanner{
	procRoot: "/proc",
	allowed: []pluginTempDir{
		{dir: "/tmp", prefix: "validate-plugin-"},
		{dir: constants.PluginsTempDir, prefix: "plugin-manifest-"},
	},
}

// runPluginCheck runs the native check command. On cancellation it collects the
// allowlisted temp files referenced by the frozen process group, kills the group
// and removes only those files once the command has exited.
func runPluginCheck(ctx context.Context, command string, args ...string) (string, error) {
	return lib.ExecCommandOutputWithCancelHook(ctx, func(pgid int) func() {
		owned := pluginCheckTempScanner.ownedFiles(pgid)
		return func() { pluginCheckTempScanner.remove(owned) }
	}, command, args...)
}

// ownedFiles returns allowlisted paths that processes in pgid hold open or name
// on their command line. Processes outside the group are never inspected.
func (s pluginTempScanner) ownedFiles(pgid int) []string {
	entries, err := os.ReadDir(s.procRoot)
	if err != nil {
		return nil
	}
	seen := make(map[string]struct{})
	var owned []string
	add := func(path string) {
		if _, dup := seen[path]; dup || !s.allowedPath(path) {
			return
		}
		seen[path] = struct{}{}
		owned = append(owned, path)
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || processGroup(filepath.Join(s.procRoot, entry.Name(), "stat")) != pgid {
			continue
		}
		procDir := filepath.Join(s.procRoot, strconv.Itoa(pid))
		fds, _ := os.ReadDir(filepath.Join(procDir, "fd"))
		for _, fd := range fds {
			target, err := os.Readlink(filepath.Join(procDir, "fd", fd.Name()))
			if err == nil && !strings.HasSuffix(target, " (deleted)") {
				add(target)
			}
		}
		cmdline, _ := os.ReadFile(filepath.Join(procDir, "cmdline")) // #nosec G304 -- path built from the injected proc root and a numeric pid
		for arg := range bytes.SplitSeq(cmdline, []byte{0}) {
			// Shell wrappers carry whole scripts in one argument, with quoted
			// paths such as -O '/tmp/x', -O'/tmp/x' or --output-document='/tmp/x'.
			for _, field := range strings.Fields(string(arg)) {
				add(unquote(field))
				if _, value, ok := strings.Cut(field, "="); ok {
					add(unquote(value))
				}
				if value, ok := strings.CutPrefix(field, "-O"); ok {
					add(unquote(value))
				}
			}
		}
	}
	return owned
}

// unquote strips the shell quotes surrounding a path.
func unquote(field string) string {
	return strings.Trim(field, `'"`)
}

// processGroup reads field 5 (pgrp) of /proc/<pid>/stat, or -1.
func processGroup(statPath string) int {
	data, err := os.ReadFile(statPath) // #nosec G304 -- path built from the injected proc root and a numeric pid
	if err != nil {
		return -1
	}
	// comm (field 2) is parenthesised and may itself contain ')' or spaces.
	end := bytes.LastIndexByte(data, ')')
	if end < 0 {
		return -1
	}
	fields := strings.Fields(string(data[end+1:]))
	if len(fields) < 3 {
		return -1
	}
	pgid, err := strconv.Atoi(fields[2])
	if err != nil {
		return -1
	}
	return pgid
}

// allowedPath accepts clean absolute paths directly inside an allowed dir whose
// base name carries that dir's prefix plus at least one more character.
func (s pluginTempScanner) allowedPath(path string) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	dir, name := filepath.Split(path)
	dir = filepath.Clean(dir)
	for _, allowed := range s.allowed {
		if dir == allowed.dir && len(name) > len(allowed.prefix) && strings.HasPrefix(name, allowed.prefix) {
			return true
		}
	}
	return false
}

// remove unlinks allowlisted regular files, never following symlinks.
func (s pluginTempScanner) remove(paths []string) {
	for _, path := range paths {
		if !s.allowedPath(path) {
			continue
		}
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if err := os.Remove(path); err != nil {
			logger.Warning("Plugin: failed to remove abandoned check file %q: %v", path, err)
			continue
		}
		logger.Info("Plugin: removed abandoned check file %q", path)
	}
}
