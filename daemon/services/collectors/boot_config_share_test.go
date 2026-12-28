package collectors

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

func TestUpdateShareConfigPreservesFormattingUnrelatedKeysAndExportNFS(t *testing.T) {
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
			sharesDir := filepath.Join(dir, "shares")
			if err := os.Mkdir(sharesDir, 0o700); err != nil {
				t.Fatalf("mkdir shares: %v", err)
			}

			cfgPath := filepath.Join(sharesDir, "media.cfg")
			orig := "# Generated share settings:" + tt.eol +
				`shareComment="Old media comment"` + tt.eol +
				`shareInclude="disk1,disk2"` + tt.eol +
				`shareExclude=""` + tt.eol +
				"" + tt.eol +
				"# Unraid pool and SMB/NFS extras" + tt.eol +
				`shareUseCache="yes"` + tt.eol +
				`shareCachePool="cache_nvme"` + tt.eol +
				`shareCachePool2="array"` + tt.eol +
				`shareAllocator="highwater"` + tt.eol +
				`shareSplitLevel="2"` + tt.eol +
				`shareFloor="50GB"` + tt.eol +
				`shareExport="e"` + tt.eol +
				`shareFruit="no"` + tt.eol +
				`shareSecurity="public"` + tt.eol +
				`shareReadList=""` + tt.eol +
				`shareWriteList="alice"` + tt.eol +
				`shareVolsizelimit=""` + tt.eol +
				`shareExportNFS="-"` + tt.eol +
				`shareExportNFSFsid="101"` + tt.eol +
				`shareSecurityNFS="public"` + tt.eol +
				`shareHostListNFS="*(sec=sys,rw)"` + tt.eol

			if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
				t.Fatalf("write media.cfg fixture: %v", err)
			}

			c := NewConfigCollectorWithDir(dir)
			err := c.UpdateShareConfig(&dto.ShareConfig{
				Name:      "media",
				Comment:   "Updated media library",
				ExportNFS: "e",
			})
			if err != nil {
				t.Fatalf("UpdateShareConfig() unexpected error: %v", err)
			}

			gotBytes, err := os.ReadFile(cfgPath) // #nosec G304 -- test temp dir
			if err != nil {
				t.Fatalf("read patched media.cfg: %v", err)
			}

			want := "# Generated share settings:" + tt.eol +
				`shareComment="Updated media library"` + tt.eol +
				`shareInclude="disk1,disk2"` + tt.eol +
				`shareExclude=""` + tt.eol +
				"" + tt.eol +
				"# Unraid pool and SMB/NFS extras" + tt.eol +
				`shareUseCache="yes"` + tt.eol +
				`shareCachePool="cache_nvme"` + tt.eol +
				`shareCachePool2="array"` + tt.eol +
				`shareAllocator="highwater"` + tt.eol +
				`shareSplitLevel="2"` + tt.eol +
				`shareFloor="50GB"` + tt.eol +
				`shareExport="e"` + tt.eol +
				`shareFruit="no"` + tt.eol +
				`shareSecurity="public"` + tt.eol +
				`shareReadList=""` + tt.eol +
				`shareWriteList="alice"` + tt.eol +
				`shareVolsizelimit=""` + tt.eol +
				`shareExportNFS="e"` + tt.eol +
				`shareExportNFSFsid="101"` + tt.eol +
				`shareSecurityNFS="public"` + tt.eol +
				`shareHostListNFS="*(sec=sys,rw)"` + tt.eol

			if string(gotBytes) != want {
				t.Errorf("patched media.cfg mismatch:\ngot:\n%q\nwant:\n%q", string(gotBytes), want)
			}

			bakBytes, err := os.ReadFile(cfgPath + ".bak") // #nosec G304 -- test temp dir
			if err != nil {
				t.Fatalf("read media.cfg.bak: %v", err)
			}
			if string(bakBytes) != orig {
				t.Errorf("backup mismatch:\ngot:\n%q\nwant:\n%q", string(bakBytes), orig)
			}

			// Verify full read/write symmetry via GetShareConfig.
			gotCfg, err := c.GetShareConfig("media")
			if err != nil {
				t.Fatalf("GetShareConfig() unexpected error: %v", err)
			}
			if gotCfg.Comment != "Updated media library" || gotCfg.ExportNFS != "e" || gotCfg.Allocator != "highwater" {
				t.Errorf("GetShareConfig() unexpected values: %+v", gotCfg)
			}
		})
	}
}

func TestUpdateShareConfigCreateMissingAndEmptyPatch(t *testing.T) {
	t.Run("creates new share cfg inside existing shares directory with all supported fields", func(t *testing.T) {
		dir := t.TempDir()
		sharesDir := filepath.Join(dir, "shares")
		if err := os.Mkdir(sharesDir, 0o700); err != nil {
			t.Fatalf("mkdir shares: %v", err)
		}

		c := NewConfigCollectorWithDir(dir)
		input := &dto.ShareConfig{
			Name:         "projects",
			Comment:      "Project archive",
			Allocator:    "mostfree",
			Floor:        "100GB",
			SplitLevel:   "3",
			IncludeDisks: []string{"disk1", "disk2"},
			ExcludeDisks: []string{"disk3"},
			UseCache:     "prefer",
			Export:       "e",
			ExportNFS:    "e",
			Security:     "private",
		}
		if err := c.UpdateShareConfig(input); err != nil {
			t.Fatalf("UpdateShareConfig() create unexpected error: %v", err)
		}

		cfgPath := filepath.Join(sharesDir, "projects.cfg")
		if _, err := os.Stat(cfgPath + ".bak"); !os.IsNotExist(err) {
			t.Errorf("newly created share cfg must not have .bak, stat err = %v", err)
		}

		got, err := c.GetShareConfig("projects")
		if err != nil {
			t.Fatalf("GetShareConfig() unexpected error: %v", err)
		}
		if got.Comment != input.Comment ||
			got.Allocator != input.Allocator ||
			got.Floor != input.Floor ||
			got.SplitLevel != input.SplitLevel ||
			!reflect.DeepEqual(got.IncludeDisks, input.IncludeDisks) ||
			!reflect.DeepEqual(got.ExcludeDisks, input.ExcludeDisks) ||
			got.UseCache != input.UseCache ||
			got.Export != input.Export ||
			got.ExportNFS != input.ExportNFS ||
			got.Security != input.Security {
			t.Errorf("round-trip mismatch:\ngot:  %+v\nwant: %+v", got, input)
		}
	})

	t.Run("fails cleanly when shares directory does not exist", func(t *testing.T) {
		dir := t.TempDir()
		c := NewConfigCollectorWithDir(dir)

		err := c.UpdateShareConfig(&dto.ShareConfig{
			Name:    "media",
			Comment: "Should fail",
		})
		if err == nil {
			t.Fatal("expected error when shares directory is missing, got nil")
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected os.ErrNotExist wrapped error, got %v", err)
		}
		if _, statErr := os.Stat(filepath.Join(dir, "shares")); !os.IsNotExist(statErr) {
			t.Errorf("shares directory must not be created, stat err = %v", statErr)
		}
	})

	t.Run("empty patch against existing share cfg is a clean no-op without modifying file or backup", func(t *testing.T) {
		dir := t.TempDir()
		sharesDir := filepath.Join(dir, "shares")
		if err := os.Mkdir(sharesDir, 0o700); err != nil {
			t.Fatalf("mkdir shares: %v", err)
		}
		cfgPath := filepath.Join(sharesDir, "media.cfg")
		orig := "shareComment=\"Media\"\nshareExport=\"e\"\n"
		if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
			t.Fatalf("write media.cfg: %v", err)
		}
		past := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
		if err := os.Chtimes(cfgPath, past, past); err != nil {
			t.Fatalf("chtimes: %v", err)
		}

		c := NewConfigCollectorWithDir(dir)
		if err := c.UpdateShareConfig(&dto.ShareConfig{Name: "media"}); err != nil {
			t.Fatalf("empty patch unexpected error: %v", err)
		}

		info, err := os.Stat(cfgPath)
		if err != nil {
			t.Fatalf("stat media.cfg: %v", err)
		}
		if !info.ModTime().Equal(past) {
			t.Errorf("empty patch modified file mtime: got %v, want %v", info.ModTime(), past)
		}
		if _, err := os.Stat(cfgPath + ".bak"); !os.IsNotExist(err) {
			t.Errorf("empty patch must not create .bak, stat err = %v", err)
		}
	})

	t.Run("empty patch against missing share cfg inside existing shares dir does not fabricate file", func(t *testing.T) {
		dir := t.TempDir()
		sharesDir := filepath.Join(dir, "shares")
		if err := os.Mkdir(sharesDir, 0o700); err != nil {
			t.Fatalf("mkdir shares: %v", err)
		}

		c := NewConfigCollectorWithDir(dir)
		if err := c.UpdateShareConfig(&dto.ShareConfig{Name: "unconfigured"}); err != nil {
			t.Fatalf("empty patch against missing share cfg unexpected error: %v", err)
		}
		if _, statErr := os.Stat(filepath.Join(sharesDir, "unconfigured.cfg")); !os.IsNotExist(statErr) {
			t.Errorf("empty patch should not fabricate share cfg, stat err = %v", statErr)
		}
	})
}

func TestUpdateShareConfigDeduplicationAndAppend(t *testing.T) {
	t.Run("deduplicates patched keys only and preserves untouched duplicates", func(t *testing.T) {
		dir := t.TempDir()
		sharesDir := filepath.Join(dir, "shares")
		if err := os.Mkdir(sharesDir, 0o700); err != nil {
			t.Fatalf("mkdir shares: %v", err)
		}
		cfgPath := filepath.Join(sharesDir, "media.cfg")
		orig := strings.Join([]string{
			"# Unraid share cfg",
			`shareComment="First"`,
			`shareCachePool="cache_nvme"`,
			`shareComment="DuplicateSecond"`,
			`shareCachePool="cache_nvme"`,
			`shareExport="e"`,
			`shareComment="DuplicateThird"`,
		}, "\n")
		if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
			t.Fatalf("write media.cfg: %v", err)
		}

		c := NewConfigCollectorWithDir(dir)
		err := c.UpdateShareConfig(&dto.ShareConfig{
			Name:      "media",
			Comment:   "Patched",
			ExportNFS: "e",
		})
		if err != nil {
			t.Fatalf("UpdateShareConfig() error: %v", err)
		}

		gotBytes, err := os.ReadFile(cfgPath) // #nosec G304 -- test temp dir
		if err != nil {
			t.Fatalf("read media.cfg: %v", err)
		}

		want := strings.Join([]string{
			"# Unraid share cfg",
			`shareComment="Patched"`,
			`shareCachePool="cache_nvme"`,
			`shareCachePool="cache_nvme"`,
			`shareExport="e"`,
			`shareExportNFS="e"`,
			"",
		}, "\n")
		if string(gotBytes) != want {
			t.Errorf("deduplicated share cfg mismatch:\ngot:\n%q\nwant:\n%q", string(gotBytes), want)
		}
	})
}

func TestUpdateShareConfigValidationSecurity(t *testing.T) {
	tests := []struct {
		name    string
		config  *dto.ShareConfig
		wantErr bool
	}{
		{
			name:    "nil config rejected",
			config:  nil,
			wantErr: true,
		},
		{
			name: "valid printable ASCII, UTF-8, and disk lists",
			config: &dto.ShareConfig{
				Name:         "media",
				Comment:      "Movies & Café Archive",
				IncludeDisks: []string{"disk1", "disk2"},
				ExcludeDisks: []string{"disk3"},
				ExportNFS:    "e",
			},
			wantErr: false,
		},
		{
			name:    "LF newline injection in Comment",
			config:  &dto.ShareConfig{Name: "media", Comment: "ok\nshareSecurity=\"public\""},
			wantErr: true,
		},
		{
			name:    "CR carriage return injection in Floor",
			config:  &dto.ShareConfig{Name: "media", Floor: "10GB\r20GB"},
			wantErr: true,
		},
		{
			name:    "CRLF injection in ExportNFS",
			config:  &dto.ShareConfig{Name: "media", ExportNFS: "e\r\nshareExport=\"-\""},
			wantErr: true,
		},
		{
			name:    "NUL byte in Allocator",
			config:  &dto.ShareConfig{Name: "media", Allocator: "highwater\x00"},
			wantErr: true,
		},
		{
			name:    "tab control char (0x09) in SplitLevel",
			config:  &dto.ShareConfig{Name: "media", SplitLevel: "1\t2"},
			wantErr: true,
		},
		{
			name:    "ESC control char (0x1b) in UseCache",
			config:  &dto.ShareConfig{Name: "media", UseCache: "yes\x1b[31m"},
			wantErr: true,
		},
		{
			name:    "DEL control char (0x7f) in Security",
			config:  &dto.ShareConfig{Name: "media", Security: "private\x7f"},
			wantErr: true,
		},
		{
			name:    "double quote breakout in Comment",
			config:  &dto.ShareConfig{Name: "media", Comment: `hello"world`},
			wantErr: true,
		},
		{
			name:    "backslash escape in Export",
			config:  &dto.ShareConfig{Name: "media", Export: `e\x`},
			wantErr: true,
		},
		{
			name:    "oversized single field value",
			config:  &dto.ShareConfig{Name: "media", Comment: strings.Repeat("a", maxBootConfigValueLength+1)},
			wantErr: true,
		},
		{
			name:    "newline injection in IncludeDisks element",
			config:  &dto.ShareConfig{Name: "media", IncludeDisks: []string{"disk1", "disk2\nshareExport=\"e\""}},
			wantErr: true,
		},
		{
			name:    "double quote in IncludeDisks element",
			config:  &dto.ShareConfig{Name: "media", IncludeDisks: []string{`disk1"evil`}},
			wantErr: true,
		},
		{
			name:    "backslash in ExcludeDisks element",
			config:  &dto.ShareConfig{Name: "media", ExcludeDisks: []string{`disk2\evil`}},
			wantErr: true,
		},
		{
			name:    "null byte in ExcludeDisks element",
			config:  &dto.ShareConfig{Name: "media", ExcludeDisks: []string{"disk1", "disk2\x00"}},
			wantErr: true,
		},
		{
			name:    "comma delimiter smuggling in IncludeDisks element",
			config:  &dto.ShareConfig{Name: "media", IncludeDisks: []string{"disk1,disk2"}},
			wantErr: true,
		},
		{
			name:    "empty string element in IncludeDisks",
			config:  &dto.ShareConfig{Name: "media", IncludeDisks: []string{"disk1", ""}},
			wantErr: true,
		},
		{
			name:    "comma delimiter smuggling in ExcludeDisks element",
			config:  &dto.ShareConfig{Name: "media", ExcludeDisks: []string{"disk3,disk4"}},
			wantErr: true,
		},
		{
			name:    "empty string element in ExcludeDisks",
			config:  &dto.ShareConfig{Name: "media", ExcludeDisks: []string{""}},
			wantErr: true,
		},
		{
			name: "oversized joined IncludeDisks exceeding maxBootConfigValueLength",
			config: &dto.ShareConfig{
				Name:         "media",
				IncludeDisks: strings.Split(strings.TrimSuffix(strings.Repeat("disk1,", 800), ","), ","),
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			sharesDir := filepath.Join(dir, "shares")
			if err := os.Mkdir(sharesDir, 0o700); err != nil {
				t.Fatalf("mkdir shares: %v", err)
			}
			cfgPath := filepath.Join(sharesDir, "media.cfg")
			orig := "shareComment=\"Clean\"\nshareExport=\"e\"\n"
			if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
				t.Fatalf("write media.cfg: %v", err)
			}

			c := NewConfigCollectorWithDir(dir)
			err := c.UpdateShareConfig(tt.config)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected validation error, got nil")
				}
				if !errors.Is(err, ErrInvalidBootConfigValue) {
					t.Errorf("expected ErrInvalidBootConfigValue, got %v", err)
				}
				gotBytes, readErr := os.ReadFile(cfgPath) // #nosec G304 -- test temp dir
				if readErr != nil {
					t.Fatalf("read media.cfg: %v", readErr)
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

func TestUpdateShareConfigAtomicSafetyAndConcurrency(t *testing.T) {
	t.Run("tolerates FAT32 chmod EPERM without failing write", func(t *testing.T) {
		dir := t.TempDir()
		sharesDir := filepath.Join(dir, "shares")
		if err := os.Mkdir(sharesDir, 0o700); err != nil {
			t.Fatalf("mkdir shares: %v", err)
		}
		cfgPath := filepath.Join(sharesDir, "media.cfg")
		if err := os.WriteFile(cfgPath, []byte("shareComment=\"Old\"\n"), 0o600); err != nil {
			t.Fatalf("write media.cfg: %v", err)
		}

		c := NewConfigCollectorWithDir(dir)
		c.chmodFn = func(*os.File, os.FileMode) error {
			return syscall.EPERM
		}

		if err := c.UpdateShareConfig(&dto.ShareConfig{Name: "media", Comment: "FAT32Safe"}); err != nil {
			t.Fatalf("expected write to succeed despite chmod EPERM, got: %v", err)
		}
		gotBytes, err := os.ReadFile(cfgPath) // #nosec G304 -- test temp dir
		if err != nil {
			t.Fatalf("read media.cfg: %v", err)
		}
		if string(gotBytes) != "shareComment=\"FAT32Safe\"\n" {
			t.Errorf("got %q, want shareComment=\"FAT32Safe\"\\n", string(gotBytes))
		}
	})

	t.Run("rejects symlink share cfg without modifying target", func(t *testing.T) {
		dir := t.TempDir()
		sharesDir := filepath.Join(dir, "shares")
		if err := os.Mkdir(sharesDir, 0o700); err != nil {
			t.Fatalf("mkdir shares: %v", err)
		}
		outsidePath := filepath.Join(dir, "outside.txt")
		if err := os.WriteFile(outsidePath, []byte("SECRET=\"keep\"\n"), 0o600); err != nil {
			t.Fatalf("write outside file: %v", err)
		}
		cfgPath := filepath.Join(sharesDir, "media.cfg")
		if err := os.Symlink(outsidePath, cfgPath); err != nil {
			t.Fatalf("create symlink: %v", err)
		}

		c := NewConfigCollectorWithDir(dir)
		if err := c.UpdateShareConfig(&dto.ShareConfig{Name: "media", Comment: "Evil"}); err == nil {
			t.Fatal("expected error when patching symlink share cfg, got nil")
		}
		gotOutside, err := os.ReadFile(outsidePath) // #nosec G304 -- test temp dir
		if err != nil {
			t.Fatalf("read outside file: %v", err)
		}
		if string(gotOutside) != "SECRET=\"keep\"\n" {
			t.Errorf("symlink destination was modified: %q", string(gotOutside))
		}
	})

	t.Run("concurrent writes serialize cleanly with no lost updates or temp files", func(t *testing.T) {
		dir := t.TempDir()
		sharesDir := filepath.Join(dir, "shares")
		if err := os.Mkdir(sharesDir, 0o700); err != nil {
			t.Fatalf("mkdir shares: %v", err)
		}
		cfgPath := filepath.Join(sharesDir, "media.cfg")
		orig := strings.Join([]string{
			`shareComment="Init"`,
			`shareAllocator="highwater"`,
			`shareFloor="0"`,
			`shareSplitLevel="1"`,
			`shareUseCache="no"`,
			`shareExport="-"`,
			`shareExportNFS="-"`,
			`shareSecurity="public"`,
			`shareCachePool="cache_nvme"`,
			"",
		}, "\n")
		if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
			t.Fatalf("write media.cfg: %v", err)
		}

		c1 := NewConfigCollectorWithDir(dir)
		c2 := NewConfigCollectorWithDir(dir)

		updates := []struct {
			collector *ConfigCollector
			cfg       *dto.ShareConfig
		}{
			{c1, &dto.ShareConfig{Name: "media", Comment: "ConcurrentComment"}},
			{c2, &dto.ShareConfig{Name: "media", Allocator: "mostfree"}},
			{c1, &dto.ShareConfig{Name: "media", Floor: "100GB"}},
			{c2, &dto.ShareConfig{Name: "media", SplitLevel: "2"}},
			{c1, &dto.ShareConfig{Name: "media", IncludeDisks: []string{"disk1", "disk2"}}},
			{c2, &dto.ShareConfig{Name: "media", ExcludeDisks: []string{"disk3"}}},
			{c1, &dto.ShareConfig{Name: "media", UseCache: "prefer"}},
			{c2, &dto.ShareConfig{Name: "media", Export: "e"}},
			{c1, &dto.ShareConfig{Name: "media", ExportNFS: "e"}},
			{c2, &dto.ShareConfig{Name: "media", Security: "private"}},
		}

		var wg sync.WaitGroup
		errCh := make(chan error, len(updates))
		for _, u := range updates {
			wg.Add(1)
			go func(col *ConfigCollector, cfg *dto.ShareConfig) {
				defer wg.Done()
				if err := col.UpdateShareConfig(cfg); err != nil {
					errCh <- err
				}
			}(u.collector, u.cfg)
		}
		wg.Wait()
		close(errCh)

		for err := range errCh {
			t.Fatalf("concurrent UpdateShareConfig failed: %v", err)
		}

		got, err := c1.GetShareConfig("media")
		if err != nil {
			t.Fatalf("GetShareConfig() after concurrent writes: %v", err)
		}
		if got.Comment != "ConcurrentComment" ||
			got.Allocator != "mostfree" ||
			got.Floor != "100GB" ||
			got.SplitLevel != "2" ||
			!reflect.DeepEqual(got.IncludeDisks, []string{"disk1", "disk2"}) ||
			!reflect.DeepEqual(got.ExcludeDisks, []string{"disk3"}) ||
			got.UseCache != "prefer" ||
			got.Export != "e" ||
			got.ExportNFS != "e" ||
			got.Security != "private" {
			t.Errorf("lost concurrent update: %+v", got)
		}

		raw, err := os.ReadFile(cfgPath) // #nosec G304 -- test temp dir
		if err != nil {
			t.Fatalf("read final media.cfg: %v", err)
		}
		if !strings.Contains(string(raw), `shareCachePool="cache_nvme"`) {
			t.Errorf("unrelated shareCachePool key lost during concurrent writes:\n%s", string(raw))
		}

		entries, err := os.ReadDir(sharesDir)
		if err != nil {
			t.Fatalf("read shares dir: %v", err)
		}
		for _, e := range entries {
			if strings.Contains(e.Name(), ".tmp-") {
				t.Errorf("leftover temp file found: %s", fmt.Sprintf("%s/%s", sharesDir, e.Name()))
			}
		}
	})

	t.Run("long 250-character share name saves atomically without ENAMETOOLONG", func(t *testing.T) {
		dir := t.TempDir()
		sharesDir := filepath.Join(dir, "shares")
		if err := os.MkdirAll(sharesDir, 0o750); err != nil {
			t.Fatalf("mkdir shares: %v", err)
		}

		longName := strings.Repeat("a", 250) // 254-byte "<name>.cfg" filename
		c := NewConfigCollectorWithDir(dir)

		if err := c.UpdateShareConfig(&dto.ShareConfig{
			Name:      longName,
			Comment:   "Initial long share",
			ExportNFS: "e",
		}); err != nil {
			t.Fatalf("create 250-char share config: %v", err)
		}

		if err := c.UpdateShareConfig(&dto.ShareConfig{
			Name:    longName,
			Comment: "Updated long share",
		}); err != nil {
			t.Fatalf("update 250-char share config: %v", err)
		}

		got, err := c.GetShareConfig(longName)
		if err != nil {
			t.Fatalf("GetShareConfig(longName): %v", err)
		}
		if got.Comment != "Updated long share" || got.ExportNFS != "e" {
			t.Errorf("unexpected long share config: %+v", got)
		}

		entries, err := os.ReadDir(sharesDir)
		if err != nil {
			t.Fatalf("read shares dir: %v", err)
		}
		for _, e := range entries {
			if strings.Contains(e.Name(), ".tmp-") {
				t.Errorf("leftover temp file found: %s", e.Name())
			}
		}
	})
}
