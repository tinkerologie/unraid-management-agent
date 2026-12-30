package collectors

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
)

func TestUpdateSystemSettingsPreservesFormattingAndUnrelatedKeys(t *testing.T) {
	tests := []struct {
		name string
		eol  string
	}{
		{name: "LF line endings", eol: "\n"},
		{name: "CRLF line endings", eol: "\r\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "ident.cfg")
			orig := "# Generated settings:" + tt.eol +
				"NAME=\"Tower\"" + tt.eol +
				"timeZone=\"America/Los_Angeles\"" + tt.eol +
				"COMMENT=\"Old media server\"" + tt.eol +
				"" + tt.eol +
				"# Remote access and time" + tt.eol +
				"USE_SSH=\"yes\"" + tt.eol +
				"PORTSSH=\"22\"" + tt.eol +
				"USE_NTP=\"yes\"" + tt.eol +
				"NTP_SERVER1=\"time1.google.com\"" + tt.eol +
				"USE_SSL=\"auto\"" + tt.eol +
				"TIMEZONE=\"UTC\"" + tt.eol +
				"SECURITY=\"user\"" + tt.eol

			if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
				t.Fatalf("write ident.cfg fixture: %v", err)
			}

			c := NewConfigCollectorWithDir(dir)
			err := c.UpdateSystemSettings(&dto.SystemSettings{
				ServerName:  "Vault",
				Description: "Updated NAS",
			})
			if err != nil {
				t.Fatalf("UpdateSystemSettings() unexpected error: %v", err)
			}

			gotBytes, err := os.ReadFile(cfgPath) // #nosec G304 -- test temp dir
			if err != nil {
				t.Fatalf("read patched ident.cfg: %v", err)
			}

			want := "# Generated settings:" + tt.eol +
				"NAME=\"Vault\"" + tt.eol +
				"timeZone=\"America/Los_Angeles\"" + tt.eol +
				"COMMENT=\"Updated NAS\"" + tt.eol +
				"" + tt.eol +
				"# Remote access and time" + tt.eol +
				"USE_SSH=\"yes\"" + tt.eol +
				"PORTSSH=\"22\"" + tt.eol +
				"USE_NTP=\"yes\"" + tt.eol +
				"NTP_SERVER1=\"time1.google.com\"" + tt.eol +
				"USE_SSL=\"auto\"" + tt.eol +
				"TIMEZONE=\"UTC\"" + tt.eol +
				"SECURITY=\"user\"" + tt.eol

			if string(gotBytes) != want {
				t.Errorf("patched ident.cfg mismatch:\ngot:\n%q\nwant:\n%q", string(gotBytes), want)
			}

			bakBytes, err := os.ReadFile(cfgPath + ".bak") // #nosec G304 -- test temp dir
			if err != nil {
				t.Fatalf("read ident.cfg.bak: %v", err)
			}
			if string(bakBytes) != orig {
				t.Errorf("backup mismatch:\ngot:\n%q\nwant:\n%q", string(bakBytes), orig)
			}
		})
	}
}

func TestUpdateSystemSettingsMissingFileAndEmptyPatch(t *testing.T) {
	t.Run("missing ident.cfg returns error and does not fabricate file", func(t *testing.T) {
		dir := t.TempDir()
		c := NewConfigCollectorWithDir(dir)

		err := c.UpdateSystemSettings(&dto.SystemSettings{ServerName: "Vault"})
		if err == nil {
			t.Fatal("expected error when ident.cfg is missing, got nil")
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected os.ErrNotExist wrapped error, got %v", err)
		}
		if _, statErr := os.Stat(filepath.Join(dir, "ident.cfg")); !os.IsNotExist(statErr) {
			t.Errorf("ident.cfg should not have been created, stat err = %v", statErr)
		}
	})

	t.Run("empty patch against missing ident.cfg returns error and does not fabricate file", func(t *testing.T) {
		dir := t.TempDir()
		c := NewConfigCollectorWithDir(dir)

		err := c.UpdateSystemSettings(&dto.SystemSettings{})
		if err == nil {
			t.Fatal("expected error for empty patch when ident.cfg is missing, got nil")
		}
		if _, statErr := os.Stat(filepath.Join(dir, "ident.cfg")); !os.IsNotExist(statErr) {
			t.Errorf("ident.cfg should not have been created, stat err = %v", statErr)
		}
	})

	t.Run("empty patch against existing ident.cfg is a clean no-op without modifying file or backup", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "ident.cfg")
		orig := "NAME=\"Tower\"\nUSE_SSH=\"yes\"\n"
		if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
			t.Fatalf("write ident.cfg: %v", err)
		}
		past := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
		if err := os.Chtimes(cfgPath, past, past); err != nil {
			t.Fatalf("chtimes: %v", err)
		}

		c := NewConfigCollectorWithDir(dir)
		if err := c.UpdateSystemSettings(&dto.SystemSettings{}); err != nil {
			t.Fatalf("empty patch unexpected error: %v", err)
		}

		info, err := os.Stat(cfgPath)
		if err != nil {
			t.Fatalf("stat ident.cfg: %v", err)
		}
		if !info.ModTime().Equal(past) {
			t.Errorf("empty patch modified file mtime: got %v, want %v", info.ModTime(), past)
		}
		if _, err := os.Stat(cfgPath + ".bak"); !os.IsNotExist(err) {
			t.Errorf("empty patch should not create .bak, stat err = %v", err)
		}
	})
}

func TestSystemSettingsModelKeyAlignment(t *testing.T) {
	tests := []struct {
		name          string
		initial       string
		wantReadModel string
		updateModel   string
		wantFile      string
		wantReadAfter string
	}{
		{
			name:          "canonical SYS_MODEL present",
			initial:       "NAME=\"Tower\"\nSYS_MODEL=\"Custom\"\n",
			wantReadModel: "Custom",
			updateModel:   "Proliant",
			wantFile:      "NAME=\"Tower\"\nSYS_MODEL=\"Proliant\"\n",
			wantReadAfter: "Proliant",
		},
		{
			name:          "both SYS_MODEL and legacy MODEL present (SYS_MODEL before MODEL)",
			initial:       "NAME=\"Tower\"\nSYS_MODEL=\"Canonical\"\nMODEL=\"Legacy\"\n",
			wantReadModel: "Canonical",
			updateModel:   "UpdatedCanonical",
			wantFile:      "NAME=\"Tower\"\nSYS_MODEL=\"UpdatedCanonical\"\nMODEL=\"Legacy\"\n",
			wantReadAfter: "UpdatedCanonical",
		},
		{
			name:          "both SYS_MODEL and legacy MODEL present (MODEL before SYS_MODEL)",
			initial:       "NAME=\"Tower\"\nMODEL=\"Legacy\"\nSYS_MODEL=\"Canonical\"\n",
			wantReadModel: "Canonical",
			updateModel:   "UpdatedCanonical",
			wantFile:      "NAME=\"Tower\"\nMODEL=\"Legacy\"\nSYS_MODEL=\"UpdatedCanonical\"\n",
			wantReadAfter: "UpdatedCanonical",
		},
		{
			name:          "only legacy MODEL present",
			initial:       "NAME=\"Tower\"\nMODEL=\"Legacy\"\n",
			wantReadModel: "Legacy",
			updateModel:   "UpdatedLegacy",
			wantFile:      "NAME=\"Tower\"\nMODEL=\"UpdatedLegacy\"\n",
			wantReadAfter: "UpdatedLegacy",
		},
		{
			name:          "neither SYS_MODEL nor MODEL present appends SYS_MODEL",
			initial:       "NAME=\"Tower\"\nUSE_SSH=\"yes\"\n",
			wantReadModel: "",
			updateModel:   "NewModel",
			wantFile:      "NAME=\"Tower\"\nUSE_SSH=\"yes\"\nSYS_MODEL=\"NewModel\"\n",
			wantReadAfter: "NewModel",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "ident.cfg")
			if err := os.WriteFile(cfgPath, []byte(tt.initial), 0o600); err != nil {
				t.Fatalf("write ident.cfg: %v", err)
			}

			c := NewConfigCollectorWithDir(dir)
			got, err := c.GetSystemSettings()
			if err != nil {
				t.Fatalf("GetSystemSettings() before update: %v", err)
			}
			if got.Model != tt.wantReadModel {
				t.Errorf("GetSystemSettings().Model before update = %q, want %q", got.Model, tt.wantReadModel)
			}

			if err := c.UpdateSystemSettings(&dto.SystemSettings{Model: tt.updateModel}); err != nil {
				t.Fatalf("UpdateSystemSettings() error: %v", err)
			}

			gotBytes, err := os.ReadFile(cfgPath) // #nosec G304 -- test temp dir
			if err != nil {
				t.Fatalf("read ident.cfg: %v", err)
			}
			if string(gotBytes) != tt.wantFile {
				t.Errorf("patched file mismatch:\ngot:\n%q\nwant:\n%q", string(gotBytes), tt.wantFile)
			}

			after, err := c.GetSystemSettings()
			if err != nil {
				t.Fatalf("GetSystemSettings() after update: %v", err)
			}
			if after.Model != tt.wantReadAfter {
				t.Errorf("GetSystemSettings().Model after update = %q, want %q", after.Model, tt.wantReadAfter)
			}
		})
	}
}

func TestSystemSettingsTimezoneKey(t *testing.T) {
	tests := []struct {
		name     string
		initial  string
		wantRead string
		wantFile string
	}{
		{"timeZone only", "timeZone=\"UTC\"\n", "UTC", "timeZone=\"Europe/London\"\n"},
		{"stray TIMEZONE after timeZone is ignored", "timeZone=\"UTC\"\nTIMEZONE=\"Asia/Tokyo\"\n", "UTC", "timeZone=\"Europe/London\"\nTIMEZONE=\"Asia/Tokyo\"\n"},
		{"stray TIMEZONE before timeZone is ignored", "TIMEZONE=\"Asia/Tokyo\"\ntimeZone=\"UTC\"\n", "UTC", "TIMEZONE=\"Asia/Tokyo\"\ntimeZone=\"Europe/London\"\n"},
		{"TIMEZONE only is read, timeZone is written", "TIMEZONE=\"Asia/Tokyo\"\n", "Asia/Tokyo", "TIMEZONE=\"Asia/Tokyo\"\ntimeZone=\"Europe/London\"\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "ident.cfg")
			if err := os.WriteFile(cfgPath, []byte(tt.initial), 0o600); err != nil {
				t.Fatalf("write ident.cfg: %v", err)
			}
			c := NewConfigCollectorWithDir(dir)
			got, err := c.GetSystemSettings()
			if err != nil {
				t.Fatalf("GetSystemSettings() before update: %v", err)
			}
			if got.Timezone != tt.wantRead {
				t.Errorf("Timezone before update = %q, want %q", got.Timezone, tt.wantRead)
			}

			if err := c.UpdateSystemSettings(&dto.SystemSettings{Timezone: "Europe/London"}); err != nil {
				t.Fatalf("UpdateSystemSettings() error: %v", err)
			}
			raw, err := os.ReadFile(cfgPath) // #nosec G304 -- test temp dir
			if err != nil {
				t.Fatalf("read ident.cfg: %v", err)
			}
			if string(raw) != tt.wantFile {
				t.Errorf("ident.cfg = %q, want %q", raw, tt.wantFile)
			}
			after, err := c.GetSystemSettings()
			if err != nil {
				t.Fatalf("GetSystemSettings() after update: %v", err)
			}
			if after.Timezone != "Europe/London" {
				t.Errorf("Timezone after update = %q, want Europe/London", after.Timezone)
			}
		})
	}
}

func TestUpdateSystemSettingsDeduplicationAndAppend(t *testing.T) {
	t.Run("deduplicates patched keys only and preserves untouched duplicates", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "ident.cfg")
		orig := strings.Join([]string{
			"# Unraid ident.cfg",
			`NAME="First"`,
			`USE_SSH="yes"`,
			`NAME="SecondDuplicate"`,
			`USE_SSH="yes"`,
			`COMMENT="Old"`,
			`NAME="ThirdDuplicate"`,
			"",
		}, "\n")
		if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
			t.Fatalf("write ident.cfg: %v", err)
		}

		c := NewConfigCollectorWithDir(dir)
		err := c.UpdateSystemSettings(&dto.SystemSettings{
			ServerName: "Patched",
			Timezone:   "Europe/Amsterdam",
			DateFormat: "%Y-%m-%d",
		})
		if err != nil {
			t.Fatalf("UpdateSystemSettings() error: %v", err)
		}

		gotBytes, err := os.ReadFile(cfgPath) // #nosec G304 -- test temp dir
		if err != nil {
			t.Fatalf("read ident.cfg: %v", err)
		}

		want := strings.Join([]string{
			"# Unraid ident.cfg",
			`NAME="Patched"`,
			`USE_SSH="yes"`,
			`USE_SSH="yes"`,
			`COMMENT="Old"`,
			`timeZone="Europe/Amsterdam"`,
			`DATE_FORMAT="%Y-%m-%d"`,
			"",
		}, "\n")
		if string(gotBytes) != want {
			t.Errorf("deduplicated file mismatch:\ngot:\n%q\nwant:\n%q", string(gotBytes), want)
		}
	})

	t.Run("appends cleanly when file lacks trailing newline", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "ident.cfg")
		orig := `NAME="Tower"` + "\n" + `USE_SSH="yes"`
		if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
			t.Fatalf("write ident.cfg: %v", err)
		}

		c := NewConfigCollectorWithDir(dir)
		if err := c.UpdateSystemSettings(&dto.SystemSettings{Timezone: "UTC"}); err != nil {
			t.Fatalf("UpdateSystemSettings() error: %v", err)
		}

		gotBytes, err := os.ReadFile(cfgPath) // #nosec G304 -- test temp dir
		if err != nil {
			t.Fatalf("read ident.cfg: %v", err)
		}
		want := "NAME=\"Tower\"\nUSE_SSH=\"yes\"\ntimeZone=\"UTC\"\n"
		if string(gotBytes) != want {
			t.Errorf("got:\n%q\nwant:\n%q", string(gotBytes), want)
		}
	})
}

func TestUpdateSystemSettingsValidationSecurity(t *testing.T) {
	tests := []struct {
		name     string
		settings *dto.SystemSettings
		wantErr  bool
	}{
		{
			name:     "nil settings rejected",
			settings: nil,
			wantErr:  true,
		},
		{
			name:     "valid printable ASCII and UTF-8",
			settings: &dto.SystemSettings{ServerName: "Tower-01", Description: "Müller NAS — Media & Backup", DateFormat: "%Y-%m-%d"},
			wantErr:  false,
		},
		{
			name:     "LF newline injection",
			settings: &dto.SystemSettings{ServerName: "Tower\nUSE_SSH=\"no\""},
			wantErr:  true,
		},
		{
			name:     "CR carriage return injection",
			settings: &dto.SystemSettings{Description: "line1\rline2"},
			wantErr:  true,
		},
		{
			name:     "CRLF injection",
			settings: &dto.SystemSettings{Timezone: "UTC\r\nPORTSSH=\"2222\""},
			wantErr:  true,
		},
		{
			name:     "NUL byte",
			settings: &dto.SystemSettings{ServerName: "Tower\x00evil"},
			wantErr:  true,
		},
		{
			name:     "tab control character (0x09)",
			settings: &dto.SystemSettings{Description: "col1\tcol2"},
			wantErr:  true,
		},
		{
			name:     "ESC control character (0x1b)",
			settings: &dto.SystemSettings{Description: "ansi\x1b[31mred"},
			wantErr:  true,
		},
		{
			name:     "DEL control character (0x7f)",
			settings: &dto.SystemSettings{Model: "Custom\x7fModel"},
			wantErr:  true,
		},
		{
			name:     "Unicode C1 control character NEL (U+0085)",
			settings: &dto.SystemSettings{Description: "line1\u0085line2"},
			wantErr:  true,
		},
		{
			name:     "Unicode C1 control character PAD (U+0080)",
			settings: &dto.SystemSettings{Description: "ctrl\u0080pad"},
			wantErr:  true,
		},
		{
			name:     "Unicode C1 control character CSI (U+009B)",
			settings: &dto.SystemSettings{Description: "ansi\u009b31mred"},
			wantErr:  true,
		},
		{
			name:     "invalid UTF-8 single byte",
			settings: &dto.SystemSettings{ServerName: "Tower\xffbad"},
			wantErr:  true,
		},
		{
			name:     "invalid UTF-8 continuation byte",
			settings: &dto.SystemSettings{Description: "bad\x80utf8"},
			wantErr:  true,
		},
		{
			name:     "invalid UTF-8 truncated sequence",
			settings: &dto.SystemSettings{Model: "model\xc3\x28"},
			wantErr:  true,
		},
		{
			name:     "double quote breakout",
			settings: &dto.SystemSettings{Description: `hello"world`},
			wantErr:  true,
		},
		{
			name:     "backslash escape",
			settings: &dto.SystemSettings{Description: `path\to\thing`},
			wantErr:  true,
		},
		{
			name:     "excessively long value",
			settings: &dto.SystemSettings{Description: strings.Repeat("a", maxBootConfigValueLength+1)},
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "ident.cfg")
			orig := "NAME=\"Tower\"\nUSE_SSH=\"yes\"\n"
			if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
				t.Fatalf("write ident.cfg: %v", err)
			}

			c := NewConfigCollectorWithDir(dir)
			err := c.UpdateSystemSettings(tt.settings)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected validation error, got nil")
				}
				if !errors.Is(err, ErrInvalidBootConfigValue) {
					t.Errorf("expected ErrInvalidBootConfigValue, got %v", err)
				}
				gotBytes, readErr := os.ReadFile(cfgPath) // #nosec G304 -- test temp dir
				if readErr != nil {
					t.Fatalf("read ident.cfg: %v", readErr)
				}
				if string(gotBytes) != orig {
					t.Errorf("file should remain untouched on validation failure:\ngot:\n%q\nwant:\n%q", string(gotBytes), orig)
				}
				if _, bakErr := os.Stat(cfgPath + ".bak"); !os.IsNotExist(bakErr) {
					t.Errorf("validation failure must not create .bak, stat err = %v", bakErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestPatchBootConfigFileSafetyEdgeCases(t *testing.T) {
	t.Run("tolerates FAT32 chmod EPERM without failing write", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "ident.cfg")
		if err := os.WriteFile(cfgPath, []byte("NAME=\"Old\"\n"), 0o600); err != nil {
			t.Fatalf("write ident.cfg: %v", err)
		}

		c := NewConfigCollectorWithDir(dir)
		c.chmodFn = func(*os.File, os.FileMode) error {
			return syscall.EPERM
		}

		if err := c.UpdateSystemSettings(&dto.SystemSettings{ServerName: "FAT32Safe"}); err != nil {
			t.Fatalf("expected write to succeed despite chmod EPERM, got: %v", err)
		}

		gotBytes, err := os.ReadFile(cfgPath) // #nosec G304 -- test temp dir
		if err != nil {
			t.Fatalf("read ident.cfg: %v", err)
		}
		if string(gotBytes) != "NAME=\"FAT32Safe\"\n" {
			t.Errorf("got %q, want NAME=\"FAT32Safe\"\\n", string(gotBytes))
		}
	})

	t.Run("rejects symlink target without modifying symlink destination", func(t *testing.T) {
		dir := t.TempDir()
		outsidePath := filepath.Join(dir, "outside.txt")
		if err := os.WriteFile(outsidePath, []byte("SECRET=\"keep\"\n"), 0o600); err != nil {
			t.Fatalf("write outside file: %v", err)
		}
		cfgPath := filepath.Join(dir, "ident.cfg")
		if err := os.Symlink(outsidePath, cfgPath); err != nil {
			t.Fatalf("create symlink: %v", err)
		}

		c := NewConfigCollectorWithDir(dir)
		if err := c.UpdateSystemSettings(&dto.SystemSettings{ServerName: "Evil"}); err == nil {
			t.Fatal("expected error when patching symlink target, got nil")
		}

		gotOutside, err := os.ReadFile(outsidePath) // #nosec G304 -- test temp dir
		if err != nil {
			t.Fatalf("read outside file: %v", err)
		}
		if string(gotOutside) != "SECRET=\"keep\"\n" {
			t.Errorf("symlink destination was modified: %q", string(gotOutside))
		}
	})

	t.Run("skips symlink backup path while still updating live file", func(t *testing.T) {
		dir := t.TempDir()
		outsidePath := filepath.Join(dir, "outside.txt")
		if err := os.WriteFile(outsidePath, []byte("ORIGINAL"), 0o600); err != nil {
			t.Fatalf("write outside file: %v", err)
		}
		cfgPath := filepath.Join(dir, "ident.cfg")
		if err := os.WriteFile(cfgPath, []byte("NAME=\"Old\"\n"), 0o600); err != nil {
			t.Fatalf("write ident.cfg: %v", err)
		}
		if err := os.Symlink(outsidePath, cfgPath+".bak"); err != nil {
			t.Fatalf("create .bak symlink: %v", err)
		}

		c := NewConfigCollectorWithDir(dir)
		if err := c.UpdateSystemSettings(&dto.SystemSettings{ServerName: "Safe"}); err != nil {
			t.Fatalf("expected live update to succeed when .bak is symlink, got: %v", err)
		}

		gotOutside, err := os.ReadFile(outsidePath) // #nosec G304 -- test temp dir
		if err != nil {
			t.Fatalf("read outside file: %v", err)
		}
		if string(gotOutside) != "ORIGINAL" {
			t.Errorf("symlink .bak destination was overwritten: %q", string(gotOutside))
		}
		gotLive, err := os.ReadFile(cfgPath) // #nosec G304 -- test temp dir
		if err != nil {
			t.Fatalf("read ident.cfg: %v", err)
		}
		if string(gotLive) != "NAME=\"Safe\"\n" {
			t.Errorf("live file not updated: %q", string(gotLive))
		}
	})

	t.Run("oversized boot config file rejected cleanly", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "ident.cfg")
		oversized := strings.Repeat("#", maxBootConfigFileSize+10)
		if err := os.WriteFile(cfgPath, []byte(oversized), 0o600); err != nil {
			t.Fatalf("write oversized ident.cfg: %v", err)
		}

		c := NewConfigCollectorWithDir(dir)
		if err := c.UpdateSystemSettings(&dto.SystemSettings{ServerName: "Vault"}); err == nil {
			t.Fatal("expected error for oversized boot config file, got nil")
		}
	})

	t.Run("allowCreate creates file only when parent directory exists", func(t *testing.T) {
		dir := t.TempDir()
		c := NewConfigCollectorWithDir(dir)

		// Missing parent directory fails cleanly without creating it.
		missingParent := filepath.Join(dir, "shares", "media.cfg")
		err := c.patchBootConfigFile(missingParent, []bootConfigUpdate{{key: "shareComment", value: "Media"}}, bootConfigPatchOptions{allowCreate: true})
		if err == nil {
			t.Fatal("expected error when parent directory does not exist")
		}

		// Create parent directory: empty patch must not fabricate an empty file.
		sharesDir := filepath.Join(dir, "shares")
		if err := os.Mkdir(sharesDir, 0o700); err != nil {
			t.Fatalf("mkdir shares: %v", err)
		}
		if err := c.patchBootConfigFile(missingParent, nil, bootConfigPatchOptions{allowCreate: true}); err != nil {
			t.Fatalf("empty patch with allowCreate unexpected error: %v", err)
		}
		if _, statErr := os.Stat(missingParent); !os.IsNotExist(statErr) {
			t.Errorf("empty patch should not fabricate new file, stat err = %v", statErr)
		}

		// Non-empty patch creates the file cleanly with no .bak (since it did not previously exist).
		if err := c.patchBootConfigFile(missingParent, []bootConfigUpdate{{key: "shareComment", value: "Media"}}, bootConfigPatchOptions{allowCreate: true}); err != nil {
			t.Fatalf("allowCreate patch unexpected error: %v", err)
		}
		got, err := os.ReadFile(missingParent) // #nosec G304 -- test temp dir
		if err != nil {
			t.Fatalf("read created share cfg: %v", err)
		}
		if string(got) != "shareComment=\"Media\"\n" {
			t.Errorf("created file = %q, want shareComment=\"Media\"\\n", string(got))
		}
		if _, bakErr := os.Stat(missingParent + ".bak"); !os.IsNotExist(bakErr) {
			t.Errorf("newly created file should not have a .bak, stat err = %v", bakErr)
		}
	})

	t.Run("read-only directory failure leaves live file intact", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("skipping read-only directory permission test as root")
		}
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "ident.cfg")
		orig := "NAME=\"LiveIntact\"\nUSE_SSH=\"yes\"\n"
		if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
			t.Fatalf("write ident.cfg: %v", err)
		}
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatalf("chmod dir read-only: %v", err)
		}
		t.Cleanup(func() {
			_ = os.Chmod(dir, 0o700)
		})

		c := NewConfigCollectorWithDir(dir)
		if err := c.UpdateSystemSettings(&dto.SystemSettings{ServerName: "ShouldFail"}); err == nil {
			t.Fatal("expected error writing into read-only directory, got nil")
		}

		// Live file must still exist with exact original content (never renamed away).
		gotBytes, err := os.ReadFile(cfgPath) // #nosec G304 -- test temp dir
		if err != nil {
			t.Fatalf("live ident.cfg missing or unreadable after failed write: %v", err)
		}
		if string(gotBytes) != orig {
			t.Errorf("live ident.cfg altered after failed write:\ngot:\n%q\nwant:\n%q", string(gotBytes), orig)
		}
	})

	t.Run("rejects directory target cleanly in patch and bounded read", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "ident.cfg")
		if err := os.Mkdir(cfgPath, 0o700); err != nil {
			t.Fatalf("mkdir ident.cfg: %v", err)
		}

		c := NewConfigCollectorWithDir(dir)
		if err := c.UpdateSystemSettings(&dto.SystemSettings{ServerName: "DirTarget"}); err == nil {
			t.Fatal("expected error when patching directory target, got nil")
		}
		if _, err := readBootConfigFileBounded(cfgPath, maxBootConfigFileSize); err == nil {
			t.Fatal("expected readBootConfigFileBounded to reject directory target, got nil")
		}
		if _, bakErr := os.Stat(cfgPath + ".bak"); !os.IsNotExist(bakErr) {
			t.Errorf("directory rejection must not create .bak, stat err = %v", bakErr)
		}
	})

	t.Run("rejects FIFO non-regular file without hanging or modifying disk", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "ident.cfg")
		if err := syscall.Mkfifo(cfgPath, 0o600); err != nil {
			t.Fatalf("mkfifo ident.cfg: %v", err)
		}

		c := NewConfigCollectorWithDir(dir)
		errCh := make(chan error, 1)
		go func() {
			errCh <- c.UpdateSystemSettings(&dto.SystemSettings{ServerName: "FifoTarget"})
		}()

		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("expected error when patching FIFO target, got nil")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("patching FIFO target hung instead of rejecting non-regular file")
		}

		info, err := os.Lstat(cfgPath)
		if err != nil {
			t.Fatalf("lstat FIFO: %v", err)
		}
		if info.Mode()&os.ModeNamedPipe == 0 {
			t.Errorf("FIFO was modified or replaced: mode=%v", info.Mode())
		}
		if _, bakErr := os.Stat(cfgPath + ".bak"); !os.IsNotExist(bakErr) {
			t.Errorf("FIFO rejection must not create .bak, stat err = %v", bakErr)
		}
	})

	t.Run("atomic write calls chmod before file sync and tolerates parent dir sync errors", func(t *testing.T) {
		dir := t.TempDir()
		cfgPath := filepath.Join(dir, "ident.cfg")

		var events []string
		c := NewConfigCollectorWithDir(dir)
		c.chmodFn = func(f *os.File, mode os.FileMode) error {
			events = append(events, "chmod")
			return f.Chmod(mode)
		}
		c.syncFileFn = func(f *os.File) error {
			events = append(events, "file_sync")
			return f.Sync()
		}
		c.syncDirFn = func(d string) error {
			events = append(events, "dir_sync")
			if d != dir {
				t.Errorf("syncDir called with %q, want %q", d, dir)
			}
			// Verify the target file is already renamed into place when dir sync runs.
			got, err := os.ReadFile(cfgPath) // #nosec G304 -- test temp dir
			if err != nil {
				t.Errorf("expected renamed file to exist before dir sync: %v", err)
			} else if string(got) != "NAME=\"Ordered\"\n" {
				t.Errorf("renamed file content before dir sync = %q, want NAME=\"Ordered\"\\n", string(got))
			}
			return syscall.EINVAL
		}

		if err := c.writeBootConfigFileAtomic(cfgPath, []byte("NAME=\"Ordered\"\n"), 0o600); err != nil {
			t.Fatalf("writeBootConfigFileAtomic unexpected error despite dir sync EINVAL: %v", err)
		}

		wantEvents := []string{"chmod", "file_sync", "dir_sync"}
		if strings.Join(events, ",") != strings.Join(wantEvents, ",") {
			t.Errorf("atomic write event order = %v, want %v", events, wantEvents)
		}

		// Also exercise the real syncParentDir implementation against the temp dir.
		if err := syncParentDir(dir); err != nil {
			t.Errorf("syncParentDir(%q) unexpected error: %v", dir, err)
		}
	})

	t.Run("case-equivalent paths share one lock key", func(t *testing.T) {
		dir := t.TempDir()
		upper := filepath.Join(dir, "shares", "Media.cfg")
		lower := filepath.Join(dir, "shares", "media.cfg")

		if lib.ConfigFileLockKey(upper) != lib.ConfigFileLockKey(lower) {
			t.Fatalf("case-equivalent lock keys differ: %q vs %q", lib.ConfigFileLockKey(upper), lib.ConfigFileLockKey(lower))
		}

		unlockUpper := lockBootConfigPath(upper)
		acquiredLower := make(chan struct{})
		doneLower := make(chan struct{})
		go func() {
			defer close(doneLower)
			unlockLower := lockBootConfigPath(lower)
			close(acquiredLower)
			unlockLower()
		}()

		select {
		case <-acquiredLower:
			t.Fatal("lower-case path acquired lock while upper-case path still held it")
		case <-time.After(25 * time.Millisecond):
		}

		unlockUpper()

		select {
		case <-doneLower:
		case <-time.After(2 * time.Second):
			t.Fatal("lower-case path did not acquire lock after upper-case path released it")
		}
	})
}

func TestUpdateSystemSettingsConcurrentWrites(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "ident.cfg")
	orig := strings.Join([]string{
		`NAME="Initial"`,
		`COMMENT="InitialComment"`,
		`SYS_MODEL="InitialModel"`,
		`TIMEZONE="UTC"`,
		`DATE_FORMAT="%Y-%m-%d"`,
		`TIME_FORMAT="%H:%M"`,
		`SECURITY="user"`,
		`USE_SSH="yes"`,
		"",
	}, "\n")
	if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
		t.Fatalf("write ident.cfg: %v", err)
	}

	c1 := NewConfigCollectorWithDir(dir)
	c2 := NewConfigCollectorWithDir(dir)

	updates := []struct {
		collector *ConfigCollector
		settings  *dto.SystemSettings
	}{
		{c1, &dto.SystemSettings{ServerName: "ConcurrentServer"}},
		{c2, &dto.SystemSettings{Description: "ConcurrentDescription"}},
		{c1, &dto.SystemSettings{Model: "ConcurrentModel"}},
		{c2, &dto.SystemSettings{Timezone: "America/New_York"}},
		{c1, &dto.SystemSettings{DateFormat: "%d/%m/%Y"}},
		{c2, &dto.SystemSettings{TimeFormat: "%I:%M %p"}},
		{c1, &dto.SystemSettings{SecurityMode: "private"}},
	}

	var wg sync.WaitGroup
	errCh := make(chan error, len(updates))
	for _, u := range updates {
		wg.Add(1)
		go func(col *ConfigCollector, s *dto.SystemSettings) {
			defer wg.Done()
			if err := col.UpdateSystemSettings(s); err != nil {
				errCh <- err
			}
		}(u.collector, u.settings)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent UpdateSystemSettings failed: %v", err)
	}

	got, err := c1.GetSystemSettings()
	if err != nil {
		t.Fatalf("GetSystemSettings() after concurrent writes: %v", err)
	}

	checks := []struct {
		field, got, want string
	}{
		{"ServerName", got.ServerName, "ConcurrentServer"},
		{"Description", got.Description, "ConcurrentDescription"},
		{"Model", got.Model, "ConcurrentModel"},
		{"Timezone", got.Timezone, "America/New_York"},
		{"DateFormat", got.DateFormat, "%d/%m/%Y"},
		{"TimeFormat", got.TimeFormat, "%I:%M %p"},
		{"SecurityMode", got.SecurityMode, "private"},
	}
	for _, chk := range checks {
		if chk.got != chk.want {
			t.Errorf("lost concurrent update for %s: got %q, want %q", chk.field, chk.got, chk.want)
		}
	}

	raw, err := os.ReadFile(cfgPath) // #nosec G304 -- test temp dir
	if err != nil {
		t.Fatalf("read final ident.cfg: %v", err)
	}
	if !strings.Contains(string(raw), `USE_SSH="yes"`) {
		t.Errorf("unrelated USE_SSH key lost during concurrent writes:\n%s", string(raw))
	}

	// Ensure no leftover temp files remain in the directory.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("leftover temp file found: %s", fmt.Sprintf("%s/%s", dir, e.Name()))
		}
	}
}

func TestPatchBootConfigKeepsInlineComments(t *testing.T) {
	orig := "NAME=\"old\" # my server\r\nCOMMENT=\"a # b\"\nMODEL=plain # text\n"
	got := string(patchBootConfigContent([]byte(orig), []bootConfigUpdate{
		{key: "NAME", value: "new"}, {key: "COMMENT", value: "c"}, {key: "MODEL", value: "m"},
	}))
	if want := "NAME=\"new\" # my server\r\nCOMMENT=\"c\"\nMODEL=\"m\"\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	settings, err := parseSystemSettings(strings.NewReader(got))
	if err != nil || settings.ServerName != "new" || settings.Description != "c" {
		t.Errorf("settings = %+v, err = %v", settings, err)
	}
}
