package usertemplate_test

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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

func TestReadDecodesDockerManMetadataFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "my-plex.xml")
	content := `<Container version="2">
		<Name>plex</Name>
		<WebUI>http://[IP]:[PORT:32400]/web</WebUI>
		<Support>https://forums.unraid.net/topic/12345-plex/</Support>
		<Project>https://www.plex.tv/</Project>
		<Registry>https://hub.docker.com/r/plexinc/pms-docker</Registry>
		<Shell>bash</Shell>
		<Icon>https://example.com/plex.png</Icon>
		<TemplateURL>https://example.com/plex.xml</TemplateURL>
	</Container>`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	tpl, err := usertemplate.Read(path)
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	name, ok := tpl.SingleName()
	if !ok || name != "plex" {
		t.Fatalf("SingleName() = (%q, %v), want (%q, true)", name, ok, "plex")
	}
	if len(tpl.WebUIs) != 1 || tpl.WebUIs[0] != "http://[IP]:[PORT:32400]/web" {
		t.Errorf("WebUIs = %#v", tpl.WebUIs)
	}
	if len(tpl.Supports) != 1 || tpl.Supports[0] != "https://forums.unraid.net/topic/12345-plex/" {
		t.Errorf("Supports = %#v", tpl.Supports)
	}
	if len(tpl.Projects) != 1 || tpl.Projects[0] != "https://www.plex.tv/" {
		t.Errorf("Projects = %#v", tpl.Projects)
	}
	if len(tpl.Registries) != 1 || tpl.Registries[0] != "https://hub.docker.com/r/plexinc/pms-docker" {
		t.Errorf("Registries = %#v", tpl.Registries)
	}
	if len(tpl.Shells) != 1 || tpl.Shells[0] != "bash" {
		t.Errorf("Shells = %#v", tpl.Shells)
	}
}

func TestIndexAndFindWithPathRespectSecurityAndAmbiguity(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, content string, mode os.FileMode) string {
		t.Helper()
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(full, mode); err != nil {
			t.Fatal(err)
		}
		return full
	}

	plexPath := write("my-plex.xml", `<Container><Name>plex</Name><WebUI>http://[IP]:[PORT:32400]/web</WebUI></Container>`, 0o600)
	nestedPath := write("nested/my-radarr.xml", `<Container><Name>radarr</Name><Shell>sh</Shell></Container>`, 0o600)
	// An ambiguous duplicate container name keeps an empty entry without hiding other templates.
	write("dup-a.xml", `<Container><Name>sonarr</Name></Container>`, 0o600)
	write("dup-b.xml", `<Container><Name>sonarr</Name></Container>`, 0o600)
	// Hidden directory, hidden file, group-writable file, directive XML, and symlink must be skipped.
	write(".hidden/my-secret.xml", `<Container><Name>secret</Name></Container>`, 0o600)
	write(".dotfile.xml", `<Container><Name>dot</Name></Container>`, 0o600)
	write("writable.xml", `<Container><Name>writable</Name></Container>`, 0o620)
	write("doctype.xml", `<!DOCTYPE Container SYSTEM "file:///etc/passwd"><Container><Name>doctype</Name></Container>`, 0o600)
	outside := filepath.Join(t.TempDir(), "outside.xml")
	if err := os.WriteFile(outside, []byte(`<Container><Name>linked</Name></Container>`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "my-linked.xml")); err != nil {
		t.Fatal(err)
	}

	index, err := usertemplate.Index(context.Background(), dir, nil)
	if err != nil || len(index) != 3 {
		t.Fatalf("Index() returned %d entries (%+v, err=%v), want 3", len(index), index, err)
	}
	if got, ok := index["sonarr"]; !ok || got.Path != "" || len(got.Template.Names) != 0 {
		t.Errorf("index[sonarr] = (%+v, %v), want an empty entry", got, ok)
	}
	if got, ok := index["plex"]; !ok || got.Path != plexPath {
		t.Errorf("index[plex] = (%+v, %v), want path %q", got, ok, plexPath)
	}
	if got, ok := index["radarr"]; !ok || got.Path != nestedPath {
		t.Errorf("index[radarr] = (%+v, %v), want path %q", got, ok, nestedPath)
	}
	for _, excluded := range []string{"secret", "dot", "writable", "doctype", "linked"} {
		if _, ok := index[excluded]; ok {
			t.Errorf("index unexpectedly included %q", excluded)
		}
	}

	entry, ok, err := usertemplate.FindWithPath(context.Background(), dir, "plex", nil)
	if err != nil || !ok || entry.Path != plexPath {
		t.Fatalf("FindWithPath(plex) = (%+v, %v, %v), want path %q", entry, ok, err, plexPath)
	}
	if entry, ok, err := usertemplate.FindWithPath(context.Background(), dir, "sonarr", nil); err != nil || !ok || entry.Path != "" {
		t.Errorf("FindWithPath(sonarr) = (%+v, %v, %v), want an empty match", entry, ok, err)
	}
	if _, ok, err := usertemplate.FindWithPath(context.Background(), dir, "does-not-exist", nil); err != nil || ok {
		t.Errorf("FindWithPath(does-not-exist) = (%v, %v), want no match and no error", ok, err)
	}

	// Missing directory and cancelled context report a failure, not an empty tree.
	if got, err := usertemplate.Index(context.Background(), filepath.Join(dir, "missing"), nil); err == nil || len(got) != 0 {
		t.Errorf("Index(missing) = (%+v, %v), want empty and an error", got, err)
	}
	if _, ok, err := usertemplate.FindWithPath(context.Background(), filepath.Join(dir, "missing"), "plex", nil); err == nil || ok {
		t.Errorf("FindWithPath(missing) = (%v, %v), want an error", ok, err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if got, err := usertemplate.Index(cancelled, dir, nil); err == nil || len(got) != 0 {
		t.Errorf("Index(cancelled) = (%+v, %v), want empty and an error", got, err)
	}

	// Empty dir path reports a failure.
	if got, err := usertemplate.Index(context.Background(), "", nil); err == nil || got != nil {
		t.Errorf("Index(empty) = (%+v, %v), want nil and an error", got, err)
	}

	// Find returns template on exact match and false on miss or ambiguous duplicate.
	if tpl, ok := usertemplate.Find(context.Background(), dir, "plex", nil); !ok || !tpl.Named("plex") {
		t.Errorf("Find(plex) = (%+v, %v), want match", tpl, ok)
	}
	if _, ok := usertemplate.Find(context.Background(), dir, "does-not-exist", nil); ok {
		t.Errorf("Find(does-not-exist) unexpectedly matched")
	}
	if _, ok := usertemplate.Find(context.Background(), dir, "sonarr", nil); ok {
		t.Errorf("Find(sonarr) unexpectedly matched duplicate")
	}
}

func TestDecodeAndSingleNameEdgeCases(t *testing.T) {
	// SingleName returns false on missing, empty, multiple, or namespaced Name elements.
	for name, raw := range map[string]string{
		"no name":         `<Container></Container>`,
		"empty name":      `<Container><Name></Name></Container>`,
		"duplicate names": `<Container><Name>a</Name><Name>b</Name></Container>`,
		"namespaced name": `<Container xmlns:x="urn:x"><x:Name>a</x:Name></Container>`,
	} {
		tpl, err := usertemplate.Decode(strings.NewReader(raw))
		if err != nil {
			t.Fatalf("Decode(%s) unexpected error: %v", name, err)
		}
		if got, ok := tpl.SingleName(); ok || got != "" {
			t.Errorf("SingleName(%s) = (%q, %v), want empty, false", name, got, ok)
		}
	}

	// Decode rejects malformed XML, directives, namespaced roots, multiple roots, and stray text.
	for name, raw := range map[string]string{
		"syntax error":    `<Container><Name>x`,
		"directive":       `<!DOCTYPE Container><Container><Name>x</Name></Container>`,
		"namespaced root": `<x:Container xmlns:x="urn:x"><Name>x</Name></x:Container>`,
		"multiple roots":  `<Container><Name>a</Name></Container><Container><Name>b</Name></Container>`,
		"text outside":    `junk<Container><Name>a</Name></Container>`,
	} {
		if _, err := usertemplate.Decode(strings.NewReader(raw)); err == nil {
			t.Errorf("Decode(%s) succeeded, want error", name)
		}
	}
}

func TestUnreadableTemplateIsReportedWithoutLosingOthers(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"plex", "sonarr", "broken"} {
		if err := os.WriteFile(filepath.Join(dir, name+".xml"), []byte("<Container><Name>"+name+"</Name></Container>"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	failWith := func(err error) usertemplate.ReadFunc {
		return func(path string, _ fs.DirEntry) (usertemplate.Template, error) {
			if filepath.Base(path) == "sonarr.xml" {
				return usertemplate.Template{}, err
			}
			return usertemplate.Read(path)
		}
	}
	ioErr := failWith(&fs.PathError{Op: "read", Path: "sonarr.xml", Err: syscall.EIO})

	index, err := usertemplate.Index(t.Context(), dir, ioErr)
	if err == nil || len(index) != 2 || index["plex"].Path == "" {
		t.Errorf("Index = %d entries, %v; want the 2 readable templates and an error", len(index), err)
	}
	if entry, ok, err := usertemplate.FindWithPath(t.Context(), dir, "plex", ioErr); err == nil || !ok || entry.Path == "" {
		t.Errorf("FindWithPath(plex) = %+v, %v, %v; want the template and an error", entry, ok, err)
	}
	if _, ok, err := usertemplate.FindWithPath(t.Context(), dir, "sonarr", ioErr); err == nil || ok {
		t.Errorf("FindWithPath(sonarr) = %v, %v; want no match and an error", ok, err)
	}
	if _, ok := usertemplate.Find(t.Context(), dir, "plex", ioErr); !ok {
		t.Error("Find(plex) found nothing because another template was unreadable")
	}

	for name, skipped := range map[string]error{
		"rejected": fs.ErrInvalid,
		"deleted":  &fs.PathError{Op: "open", Path: "sonarr.xml", Err: syscall.ENOENT},
		"symlink":  &fs.PathError{Op: "open", Path: "sonarr.xml", Err: syscall.ELOOP},
	} {
		if index, err := usertemplate.Index(t.Context(), dir, failWith(skipped)); err != nil || len(index) != 2 {
			t.Errorf("%s: Index = %d entries, %v; want 2 entries and no error", name, len(index), err)
		}
	}
}
