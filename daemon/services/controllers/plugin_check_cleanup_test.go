package controllers

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

type fakeProc struct {
	pid, pgid int
	comm      string
	cmdline   []string
	fds       []string
}

func writeFakeProc(t *testing.T, root string, procs ...fakeProc) {
	t.Helper()
	for _, p := range procs {
		dir := filepath.Join(root, strconv.Itoa(p.pid))
		if err := os.MkdirAll(filepath.Join(dir, "fd"), 0o750); err != nil {
			t.Fatal(err)
		}
		// Field 5 of stat is the process group; comm may contain spaces and ')'.
		stat := strconv.Itoa(p.pid) + " (" + p.comm + ") S 1 " + strconv.Itoa(p.pgid) + " 0 0 -1\n"
		if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o600); err != nil {
			t.Fatal(err)
		}
		cmdline := strings.Join(p.cmdline, "\x00") + "\x00"
		if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte(cmdline), 0o600); err != nil {
			t.Fatal(err)
		}
		for i, target := range p.fds {
			if err := os.Symlink(target, filepath.Join(dir, "fd", strconv.Itoa(i))); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func newTestTempScanner(t *testing.T) (pluginTempScanner, string, string) {
	t.Helper()
	base := t.TempDir()
	tmpDir := filepath.Join(base, "tmp")
	plugins := filepath.Join(tmpDir, "plugins")
	if err := os.MkdirAll(plugins, 0o750); err != nil {
		t.Fatal(err)
	}
	return pluginTempScanner{
		procRoot: filepath.Join(base, "proc"),
		allowed: []pluginTempDir{
			{dir: tmpDir, prefix: "validate-plugin-"},
			{dir: plugins, prefix: "plugin-manifest-"},
		},
	}, tmpDir, plugins
}

func TestPluginTempScannerCollectsOnlyOwnedAllowlistedFiles(t *testing.T) {
	s, tmpDir, plugins := newTestTempScanner(t)
	validate := filepath.Join(tmpDir, "validate-plugin-AbC123")
	manifest := filepath.Join(plugins, "plugin-manifest-xyz")
	quoted := filepath.Join(tmpDir, "validate-plugin-shell")
	optionValue := filepath.Join(plugins, "plugin-manifest-opt")
	foreign := filepath.Join(tmpDir, "validate-plugin-foreign")
	writeFakeProc(t, s.procRoot,
		// Leader holds the validation archive open.
		fakeProc{pid: 100, pgid: 100, comm: "php) weird (", cmdline: []string{"/usr/bin/php", "plugin", "check", "x.plg"},
			fds: []string{"/dev/null", validate, validate + " (deleted)"}},
		// The popen shell references files inside one script argument.
		fakeProc{pid: 101, pgid: 100, comm: "sh", cmdline: []string{"sh", "-c", "wget -O " + quoted + " https://example.invalid/x.txz 2>&1"}},
		// wget references the manifest as a separate argument and via --option=value.
		fakeProc{pid: 102, pgid: 100, comm: "wget", cmdline: []string{"wget", "-O", manifest, "--output-document=" + optionValue},
			fds: []string{manifest}},
		// Rejected: wrong prefix, nested dir, traversal, relative, .plg/.invalid metadata, symlink.
		fakeProc{pid: 103, pgid: 100, comm: "sh", cmdline: []string{
			filepath.Join(tmpDir, "other-validate-plugin-1"),
			filepath.Join(tmpDir, "nested", "validate-plugin-1"),
			tmpDir + "/plugins/../validate-plugin-trav",
			"validate-plugin-relative",
			filepath.Join(tmpDir, "validate-plugin-"),
			filepath.Join(plugins, "x.plg"),
			filepath.Join(plugins, "x.plg.invalid"),
			filepath.Join(plugins, "validate-plugin-wrongdir"),
		}},
		// Another process group (e.g. a native plugincheck) is never inspected.
		fakeProc{pid: 200, pgid: 200, comm: "php", cmdline: []string{"wget", "-O", foreign}, fds: []string{foreign}},
	)
	// Non-process entries are ignored.
	touch(t, filepath.Join(s.procRoot, "uptime"))

	got := s.ownedFiles(100)
	slices.Sort(got)
	want := []string{manifest, optionValue, validate, quoted}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("ownedFiles = %v, want %v", got, want)
	}
}

func TestPluginTempScannerRemoveKeepsSymlinksAndMissingFiles(t *testing.T) {
	s, tmpDir, plugins := newTestTempScanner(t)
	owned := filepath.Join(tmpDir, "validate-plugin-owned")
	manifest := filepath.Join(plugins, "plugin-manifest-owned")
	sibling := filepath.Join(tmpDir, "validate-plugin-sibling")
	link := filepath.Join(tmpDir, "validate-plugin-link")
	dirEntry := filepath.Join(tmpDir, "validate-plugin-dir")
	for _, path := range []string{owned, manifest, sibling} {
		touch(t, path)
	}
	if err := os.Symlink(sibling, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dirEntry, 0o750); err != nil {
		t.Fatal(err)
	}

	s.remove([]string{owned, manifest, link, dirEntry, filepath.Join(tmpDir, "validate-plugin-gone"), sibling + "/../x"})

	if exists(owned) || exists(manifest) {
		t.Fatal("owned temp files were not removed")
	}
	for _, path := range []string{sibling, link, dirEntry} {
		if !exists(path) {
			t.Fatalf("%s must not be removed", path)
		}
	}
}

func TestPluginTempScannerMissingProcRoot(t *testing.T) {
	s := pluginTempScanner{procRoot: filepath.Join(t.TempDir(), "missing")}
	if got := s.ownedFiles(1); len(got) != 0 {
		t.Fatalf("expected no files, got %v", got)
	}
}

func TestProcessGroupParsesStat(t *testing.T) {
	tests := []struct {
		name, stat string
		want       int
	}{
		{"plain", "42 (php) S 1 42 0", 42},
		{"comm with parens and spaces", "42 (a) b (c) S 1 7 0", 7},
		{"missing comm", "42 php S 1 42", -1},
		{"truncated", "42 (php) S 1", -1},
		{"non-numeric", "42 (php) S 1 x 0", -1},
	}
	dir := t.TempDir()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(dir, "stat")
			if err := os.WriteFile(path, []byte(tt.stat), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := processGroup(path); got != tt.want {
				t.Fatalf("processGroup(%q) = %d, want %d", tt.stat, got, tt.want)
			}
		})
	}
	if got := processGroup(filepath.Join(dir, "missing")); got != -1 {
		t.Fatalf("missing stat = %d", got)
	}
}

func TestPluginTempScannerRemoveKeepsGoingAfterUnlinkFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	s, tmpDir, plugins := newTestTempScanner(t)
	locked := filepath.Join(tmpDir, "validate-plugin-locked")
	manifest := filepath.Join(plugins, "plugin-manifest-owned")
	touch(t, locked)
	touch(t, manifest)
	if err := os.Chmod(tmpDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(tmpDir, 0o750) })

	s.remove([]string{locked, manifest})

	if !exists(locked) {
		t.Fatal("expected unlink to fail in a read-only directory")
	}
	if exists(manifest) {
		t.Fatal("a failed unlink must not stop removal of other owned files")
	}
}

func TestPluginTempScannerUnquotesShellArguments(t *testing.T) {
	s, tmpDir, plugins := newTestTempScanner(t)
	single := filepath.Join(tmpDir, "validate-plugin-single")
	double := filepath.Join(tmpDir, "validate-plugin-double")
	attached := filepath.Join(tmpDir, "validate-plugin-attached")
	attachedQuoted := filepath.Join(tmpDir, "validate-plugin-attachedq")
	option := filepath.Join(plugins, "plugin-manifest-option")
	writeFakeProc(t, s.procRoot,
		fakeProc{pid: 100, pgid: 100, comm: "sh", cmdline: []string{"sh", "-c",
			"wget -O '" + single + "' -O \"" + double + "\" -O" + attached + " -O'" + attachedQuoted + "' --output-document='" + option + "' 2>&1"}},
		// Quotes do not widen the allowlist.
		fakeProc{pid: 101, pgid: 100, comm: "sh", cmdline: []string{"sh", "-c",
			"wget -O '" + filepath.Join(tmpDir, "other-1") + "' -O'" + filepath.Join(tmpDir, "nested", "validate-plugin-1") + "' -O'relative' ''"}},
	)
	got := s.ownedFiles(100)
	slices.Sort(got)
	want := []string{single, double, attached, attachedQuoted, option}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("ownedFiles = %v, want %v", got, want)
	}
}
