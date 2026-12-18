package usertemplate_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/unraid-management-agent/daemon/services/internal/usertemplate"
)

func TestReadRejectsUnsafeTemplateFiles(t *testing.T) {
	const valid = "<Container><Name>example</Name><Icon>https://example.com/a.png</Icon></Container>"
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	if template, err := usertemplate.Read(write("valid.xml", valid, 0o600)); err != nil || !template.Named("example") {
		t.Fatalf("Read(valid) = %+v, %v", template, err)
	}
	link := filepath.Join(dir, "link.xml")
	if err := os.Symlink(filepath.Join(dir, "valid.xml"), link); err != nil {
		t.Fatal(err)
	}
	padded := "<Container><Name>example</Name></Container>" + strings.Repeat(" ", 1<<20)
	for name, path := range map[string]string{
		"symlink":        link,
		"group writable": write("writable.xml", valid, 0o620),
		"oversized":      write("large.xml", padded, 0o600),
		"missing":        filepath.Join(dir, "missing.xml"),
		"directory":      dir,
	} {
		if _, err := usertemplate.Read(path); err == nil {
			t.Errorf("Read(%s) succeeded", name)
		}
	}
}
