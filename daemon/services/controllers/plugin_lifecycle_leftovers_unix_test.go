//go:build darwin || linux

package controllers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
)

// TestPluginLifecycleRemovesInterruptedPackageFiles runs a stand-in for the
// plugin CLI that writes packages straight to their final path on /boot.
func TestPluginLifecycleRemovesInterruptedPackageFiles(t *testing.T) {
	const (
		partial    = `printf PARTIAL > "$DIR/new.txz"; : > "$READY"; `
		registered = `printf COMPLETE > "$DIR/new.txz"; echo "plugin: foo.plg $VERB"; : > "$READY"; `
	)
	tests := []struct {
		name       string
		script     string
		cancel     bool
		wantStatus string
		wantNew    bool
	}{
		{"cancelled", partial + "sleep 30", true, dto.PluginOperationStatusCancelled, false},
		{"timed out", partial + "sleep 30", false, dto.PluginOperationStatusFailed, false},
		{"killed", partial + "kill -9 $$", false, dto.PluginOperationStatusFailed, false},
		{"cancelled in a post hook after registration", registered + "sleep 30", true, dto.PluginOperationStatusCancelled, true},
		{"CLI reported its own failure", partial + "exit 1", false, dto.PluginOperationStatusFailed, true},
	}
	for _, action := range []string{"install", "update", "update_all"} {
		for _, tt := range tests {
			t.Run(action+" "+tt.name, func(t *testing.T) {
				f := newPluginLifecycleFixture(t)
				dir := filepath.Join(f.bootDir, "foo")
				elsewhere := filepath.Join(f.root, "elsewhere")
				for _, d := range []string{dir, elsewhere, filepath.Join(f.bootDir, "other")} {
					if err := os.MkdirAll(d, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				write := func(path, content string) {
					t.Helper()
					if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				write(filepath.Join(dir, "old.txz"), "OLD")
				if err := os.Symlink(elsewhere, filepath.Join(dir, "linkdir")); err != nil {
					t.Fatal(err)
				}

				// Everything below except new.txz must survive.
				manifest := `<!DOCTYPE PLUGIN [<!ENTITY name "foo"><!ENTITY dir "` + f.bootDir + `/&name;">]>
<PLUGIN name="&name;" version="2026.02.01" pluginURL="https://example.com/foo.plg">
<FILE Name="&dir;/new.txz"><URL>https://example.com/new.txz</URL></FILE>
<FILE Name="&dir;/old.txz"><URL>https://example.com/old.txz</URL></FILE>
<FILE Name="&dir;/link.txz"><URL>https://example.com/link.txz</URL></FILE>
<FILE Name="&dir;/linkdir/via.txz"><URL>https://example.com/via.txz</URL></FILE>
<FILE Name="&dir;/../other/other.txz"><URL>https://example.com/other.txz</URL></FILE>
<FILE Name="` + f.root + `/outside.txz"><URL>https://example.com/outside.txz</URL></FILE>
<FILE Run="/bin/bash"><INLINE>true</INLINE></FILE>
</PLUGIN>`
				verb := "installed"
				if action != "install" {
					verb = "updated"
					f.addInstalled(t, "foo.plg", "foo", "2026.01.01", "https://example.com/foo.plg")
					write(filepath.Join(f.candidateDir, "foo.plg"), manifest)
				}

				ready := filepath.Join(f.root, "ready")
				t.Setenv("DIR", dir)
				t.Setenv("ROOT", f.root)
				t.Setenv("BOOT", f.bootDir)
				t.Setenv("READY", ready)
				t.Setenv("VERB", verb)
				common := `printf X > "$DIR/unnamed.txz"; printf X > "$DIR/linkdir/via.txz"; printf X > "$BOOT/other/other.txz"; ` +
					`printf X > "$ROOT/outside.txz"; ln -s "$ROOT/outside.txz" "$DIR/link.txz"; `
				timeout := 5 * time.Second
				if tt.name == "timed out" {
					timeout = 400 * time.Millisecond
				}
				svc := NewPluginLifecycleService(PluginLifecycleOptions{
					Resolver:       &f.resolver,
					Slot:           make(chan struct{}, 1),
					LookupIP:       publicLookup,
					BootDir:        f.bootDir,
					CommandTimeout: timeout,
					DownloadManifest: func(_ context.Context, _, filename string) (string, func(), error) {
						path := filepath.Join(f.root, "download-"+filename)
						return path, nil, os.WriteFile(path, []byte(manifest), 0o600)
					},
					Runner: func(ctx context.Context, onLine func(string, bool), _ string, _ ...string) error {
						return lib.ExecCommandStreamWithCancelHook(ctx, 4096, nil, onLine, "sh", "-c", common+tt.script)
					},
				})
				t.Cleanup(svc.Close)

				var op dto.PluginOperation
				var err error
				switch action {
				case "install":
					op, err = svc.InstallPlugin(t.Context(), "https://example.com/foo.plg", false)
				case "update":
					op, err = svc.UpdatePlugin(t.Context(), "foo", false)
				default:
					var res PluginUpdateAllResult
					res, err = svc.UpdateAllPlugins(t.Context())
					op = res.Operation
				}
				if err != nil {
					t.Fatal(err)
				}
				if tt.cancel {
					for deadline := time.Now().Add(3 * time.Second); !exists(ready); time.Sleep(5 * time.Millisecond) {
						if time.Now().After(deadline) {
							t.Fatal("command did not start")
						}
					}
					time.Sleep(20 * time.Millisecond) // let the output reader drain
					if _, err := svc.CancelOperation(op.ID); err != nil {
						t.Fatal(err)
					}
				}
				if done := waitForOperationDone(t, svc, op.ID); done.Status != tt.wantStatus {
					t.Fatalf("status = %q (err=%q), want %q", done.Status, done.Error, tt.wantStatus)
				}

				if got := exists(filepath.Join(dir, "new.txz")); got != tt.wantNew {
					t.Errorf("new.txz exists = %v, want %v", got, tt.wantNew)
				}
				for _, keep := range []string{
					filepath.Join(dir, "old.txz"), filepath.Join(dir, "unnamed.txz"), filepath.Join(elsewhere, "via.txz"),
					filepath.Join(f.bootDir, "other", "other.txz"), filepath.Join(f.root, "outside.txz"),
				} {
					if !exists(keep) {
						t.Errorf("%s was deleted", strings.TrimPrefix(keep, f.root))
					}
				}
				if _, err := os.Lstat(filepath.Join(dir, "link.txz")); errors.Is(err, os.ErrNotExist) {
					t.Error("symlink link.txz was deleted")
				}
			})
		}
	}
}
