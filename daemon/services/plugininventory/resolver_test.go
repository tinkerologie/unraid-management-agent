package plugininventory

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestUnraidVersionBoundsMatchPHP(t *testing.T) {
	// Expected signs recorded from PHP 8 version_compare.
	for _, tc := range []struct {
		left, right string
		sign        int
	}{
		{"7.10", "7.9", 1}, {"7.4.0-rc.1", "7.4.0", -1}, {"7.4", "7.4.0", -1},
		{"7.4.0+pl1", "7.4.0", 1}, {"7.4.0_beta2", "7.4.0RC1", -1},
		{"7.4.0", "7.4.0.0", -1}, {"7.4.0dev", "7.4.0beta1", -1},
		{"7.4.0", "7.4.0", 0},
	} {
		if got := compareOSVersions(tc.left, tc.right); got != tc.sign {
			t.Errorf("compare %s and %s = %d, want %d", tc.left, tc.right, got, tc.sign)
		}
	}
}

func TestManifestRejectsUnsafeEntityExpansion(t *testing.T) {
	for _, tc := range []struct {
		name, manifest string
	}{
		{"external reference", `<!DOCTYPE PLUGIN [<!ENTITY ext SYSTEM "file:///fixture.xml">]><PLUGIN author="&ext;"/>`},
		{"entity cycle", `<!DOCTYPE PLUGIN [<!ENTITY a "&b;"><!ENTITY b "&a;">]><PLUGIN author="&a;"/>`},
		{"document expansion", `<!DOCTYPE PLUGIN [<!ENTITY a "` + strings.Repeat("x", 4096) + `">]><PLUGIN author="` + strings.Repeat("&a;", 260) + `"/>`},
		{"malformed", `<PLUGIN name="bad"><FILE></PLUGIN>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sample.plg")
			if err := os.WriteFile(path, []byte(tc.manifest), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, _, err := parseManifest(path); err == nil {
				t.Fatal("invalid manifest was accepted")
			}
		})
	}
}

func TestResolverUsesNativePluginInventoryAndUpdateRules(t *testing.T) {
	root := t.TempDir()
	runtimeDir, bootDir, updates := filepath.Join(root, "runtime"), filepath.Join(root, "boot"), filepath.Join(root, "updates")
	for _, dir := range []string{runtimeDir, bootDir, updates} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(file, contents string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := func(file, target string) {
		t.Helper()
		if err := os.Symlink(target, file); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"available", "incompatible", "invalid", "stale", "fresh", "malformed", "absent", "unRAIDServer", "boot-only"} {
		manifest := filepath.Join(bootDir, name+".plg")
		write(manifest, fmt.Sprintf(`<!DOCTYPE PLUGIN [<!ENTITY ver '2026.10.01'><!ENTITY key '%s'><!ENTITY base 'https://example.test'>]>
<PLUGIN name="&key;" version="&ver;" pluginURL="&base;/candidate-%s.plg"><CHANGES><![CDATA[a > b]]></CHANGES></PLUGIN>`, name, name))
		if name != "boot-only" {
			link(filepath.Join(runtimeDir, name+".plg"), manifest)
		}
		switch name {
		case "available", "incompatible", "invalid":
			minimum := "7.4.0"
			if name == "incompatible" {
				minimum = "7.5.0"
			}
			write(filepath.Join(updates, "candidate-"+name+".plg"), fmt.Sprintf(`<PLUGIN version="2026.11.01" min="%s"/>`, minimum))
		case "malformed":
			write(filepath.Join(updates, "candidate-malformed.plg"), `<PLUGIN broken`)
		case "stale", "fresh":
			write(filepath.Join(updates, "candidate-"+name+".plg"), `<PLUGIN version="2026.09.01"/>`)
		}
	}
	link(filepath.Join(runtimeDir, "dangling.plg"), filepath.Join(bootDir, "missing.plg"))
	write(filepath.Join(runtimeDir, "regular.plg"), `<PLUGIN version="2026.10.01"/>`)
	write(filepath.Join(updates, "invalid.plg.invalid"), `{"version":"2026.11.02","summary":"Integrity check failed"}`)
	versionPath := filepath.Join(root, "unraid-version")
	write(versionPath, "version=\"7.4.0\"\n")

	now := time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)
	resolver := Resolver{
		RuntimeDir: runtimeDir, CandidateDir: updates, OSVersionPath: versionPath,
		Now: func() time.Time { return now },
		changeTime: func(info os.FileInfo) time.Time {
			if info.Name() == "candidate-stale.plg" {
				return now.Add(-25 * time.Hour)
			}
			return now.Add(-time.Hour)
		},
	}
	targets, err := resolver.CheckTargets(t.Context())
	wantTargets := []CheckTarget{
		{Link: "absent.plg", Version: "2026.10.01", UpdateStatus: "not_available"},
		{Link: "available.plg", Version: "2026.10.01", UpdateStatus: "update_available"},
		{Link: "fresh.plg", Version: "2026.10.01", UpdateStatus: "up_to_date"},
		{Link: "incompatible.plg", Version: "2026.10.01", UpdateStatus: "update_incompatible"},
		{Link: "invalid.plg", Version: "2026.10.01", UpdateStatus: "validation_failed"},
		{Link: "malformed.plg", Version: "2026.10.01", UpdateStatus: "need_check"},
		{Link: "stale.plg", Version: "2026.10.01", UpdateStatus: "need_check"},
	}
	if err != nil || !slices.Equal(targets, wantTargets) {
		t.Fatalf("unexpected registered refresh targets %+v: %v", targets, err)
	}
	got, err := resolver.Resolve(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"available": "update_available", "incompatible": "update_incompatible", "invalid": "validation_failed",
		"stale": "need_check", "fresh": "up_to_date", "malformed": "need_check", "absent": "not_available",
	}
	if got.TotalCount != len(want) || got.UpdatesAvailable != 1 || !got.Timestamp.Equal(now) {
		t.Fatalf("unexpected plugin totals: %+v", got)
	}
	for _, item := range got.Plugins {
		if item.UpdateStatus != want[item.Name] || item.UpdateAvailable != (item.Name == "available") {
			t.Fatalf("unexpected status: %+v", item)
		}
		if item.Name == "invalid" && (item.LatestVersion != "2026.11.02" || item.ValidationMessage != "Integrity check failed") {
			t.Fatalf("validation details missing: %+v", item)
		}
		delete(want, item.Name)
	}
	if len(want) != 0 {
		t.Fatalf("missing plugins: %v", want)
	}
}

func TestManifestDecodesNestedXMLReferences(t *testing.T) {
	path := writePluginFixture(t, `<!DOCTYPE PLUGIN [
		<!ENTITY prefix "Name &amp; &lt;sample&gt;">
		<!ENTITY author "&prefix; &apos;quoted&apos; &quot;value&quot; &#65;&#x42;">
		<!ENTITY label "&prefix; test">
	]><PLUGIN name="&label;" author="&author;"/>`)
	got, _, err := parseManifest(path)
	if err != nil || got.Name != "Name & <sample> test" || got.Author != "Name & <sample> 'quoted' \"value\" AB" {
		t.Fatalf("manifest text did not decode: %+v, %v", got, err)
	}
	if _, ok := xmlEntityLiteral("#0"); ok {
		t.Fatal("accepted an XML control character")
	}
}

func TestManifestRejectsInvalidRootAndOversizedFiles(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"wrong-root", "<OTHER/>", "one PLUGIN root"},
		{"trailing-text", "<PLUGIN/>text", "unexpected text"},
		{"empty", "<!-- fixture -->", "missing PLUGIN root"},
		{"oversized", strings.Repeat("x", manifestLimit+1), "exceeds size limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := parseManifest(writePluginFixture(t, tc.input)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
		})
	}
	if _, _, err := parseManifest(t.TempDir()); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("manifest must be a file: %v", err)
	}
}

func writePluginFixture(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sample.plg")
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestResolverHandlesMissingUnreadableAndCanceledInventory(t *testing.T) {
	resolver := NewResolver()
	resolver.RuntimeDir = filepath.Join(t.TempDir(), "missing")
	resolver.OSVersionPath = filepath.Join(t.TempDir(), "missing")
	list, err := resolver.Resolve(t.Context())
	if err != nil || list.TotalCount != 0 {
		t.Fatalf("unregistered system inventory: %+v, %v", list, err)
	}

	resolver.RuntimeDir = writePluginFixture(t, "<PLUGIN/>")
	if _, err := resolver.Resolve(t.Context()); err == nil || !strings.Contains(err.Error(), "read runtime plugin inventory") {
		t.Fatal("expected inventory directory error:", err)
	}
	if _, err := resolver.CheckTargets(t.Context()); err == nil {
		t.Fatal("refresh targets hid an inventory directory error")
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := resolver.Resolve(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled resolver did not return context cancellation:", err)
	}
}

func TestResolverUsesDeclaredNamesAndRejectsInvalidVersionSources(t *testing.T) {
	resolver := NewResolver()
	resolver.RuntimeDir = t.TempDir()
	resolver.CandidateDir = t.TempDir()
	for name, contents := range map[string]string{
		"fallback.plg": `<PLUGIN version="1"/>`,
		"alpha.plg":    `<PLUGIN name="duplicate" version="1"/>`,
		"beta.plg":     `<PLUGIN name="duplicate" version="2"/>`,
		"builtin.plg":  `<PLUGIN name="unRAIDServer"/>`,
	} {
		target := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(target, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(resolver.RuntimeDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	builtIn := filepath.Join(t.TempDir(), "unRAIDServer.plg")
	if err := os.Symlink(builtIn, filepath.Join(resolver.RuntimeDir, "alias.plg")); err != nil {
		t.Fatal(err)
	}
	for _, contents := range []string{"other=7.4.0\n", strings.Repeat("x", 1025)} {
		resolver.OSVersionPath = writePluginFixture(t, contents)
		if got := resolver.osVersion(); got != "" {
			t.Fatalf("invalid OS version source returned %q", got)
		}
	}
	if !compatible(manifest{}, "7.4.0") {
		t.Fatal("unbounded manifest should support current Unraid")
	}
	if marker := readInvalidMarker(writePluginFixture(t, "{")); marker != (invalidMarker{}) {
		t.Fatalf("malformed marker classified as a failed update: %+v", marker)
	}
	got, err := resolver.Resolve(t.Context())
	if err != nil || len(got.Plugins) != 2 || got.Plugins[0].Name != "duplicate" ||
		got.Plugins[0].Version != "1" || got.Plugins[1].Name != "fallback" {
		t.Fatalf("unexpected registered inventory %+v: %v", got, err)
	}
}

func TestCheckTargetsSkipsPluginsWithoutUpdateURL(t *testing.T) {
	runtimeDir := t.TempDir()
	for name, contents := range map[string]string{
		"local.plg":  `<PLUGIN name="local" version="1"/>`,
		"remote.plg": `<PLUGIN name="remote" version="2" pluginURL="https://example.test/remote.plg"/>`,
	} {
		if err := os.Symlink(writePluginFixture(t, contents), filepath.Join(runtimeDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	resolver := NewResolver()
	resolver.RuntimeDir = runtimeDir
	resolver.CandidateDir = t.TempDir()
	targets, err := resolver.CheckTargets(t.Context())
	want := []CheckTarget{{Link: "remote.plg", Version: "2", UpdateStatus: "not_available"}}
	if err != nil || !slices.Equal(targets, want) {
		t.Fatalf("CheckTargets = %+v, %v; want %+v", targets, err, want)
	}
}

func TestCheckTargetPending(t *testing.T) {
	for status, want := range map[string]bool{
		"update_available": true, "update_incompatible": true, "validation_failed": true,
		"up_to_date": false, "need_check": false, "not_available": false, "": false,
	} {
		if got := (CheckTarget{UpdateStatus: status}).Pending(); got != want {
			t.Errorf("Pending() for %q = %v, want %v", status, got, want)
		}
	}
}

func TestResolveInstalledAndLookupInstalled(t *testing.T) {
	root := t.TempDir()
	runtimeDir := filepath.Join(root, "runtime")
	bootDir := filepath.Join(root, "boot")
	candidateDir := filepath.Join(root, "candidates")
	for _, dir := range []string{runtimeDir, bootDir, candidateDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	manifestPath := filepath.Join(bootDir, "fix.common.problems.plg")
	if err := os.WriteFile(manifestPath, []byte(`<PLUGIN name="Fix Common Problems" author="Squid" version="2026.01.01" pluginURL="https://example.test/fix.common.problems.plg"/>`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(manifestPath, filepath.Join(runtimeDir, "fix.common.problems.plg")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(candidateDir, "fix.common.problems.plg"), []byte(`<PLUGIN version="2026.02.01" min="7.0.0"/>`), 0o600); err != nil {
		t.Fatal(err)
	}
	versionPath := filepath.Join(root, "unraid-version")
	if err := os.WriteFile(versionPath, []byte("version=\"7.4.0\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	resolver := NewResolver()
	resolver.RuntimeDir = runtimeDir
	resolver.CandidateDir = candidateDir
	resolver.OSVersionPath = versionPath

	installed, err := resolver.ResolveInstalled(t.Context())
	if err != nil {
		t.Fatalf("ResolveInstalled failed: %v", err)
	}
	if len(installed) != 1 {
		t.Fatalf("ResolveInstalled len = %d, want 1", len(installed))
	}
	got := installed[0]
	if got.Link != "fix.common.problems.plg" || got.Target != "fix.common.problems.plg" {
		t.Fatalf("unexpected link/target: %+v", got)
	}
	if got.Info.Name != "Fix Common Problems" || !got.Info.UpdateAvailable || got.Info.LatestVersion != "2026.02.01" {
		t.Fatalf("unexpected resolved info: %+v", got.Info)
	}

	for _, query := range []string{
		"Fix Common Problems",
		"fix common problems",
		"fix.common.problems.plg",
		"FIX.COMMON.PROBLEMS.PLG",
		"fix.common.problems",
		"FIX.COMMON.PROBLEMS",
	} {
		found, ok, err := resolver.LookupInstalled(t.Context(), query)
		if err != nil || !ok {
			t.Fatalf("LookupInstalled(%q) = (%+v, %v, %v), want found", query, found, ok, err)
		}
		if found.Link != "fix.common.problems.plg" {
			t.Fatalf("LookupInstalled(%q) link = %q, want fix.common.problems.plg", query, found.Link)
		}
	}

	if _, ok, err := resolver.LookupInstalled(t.Context(), "does-not-exist"); err != nil || ok {
		t.Fatalf("LookupInstalled(unknown) = (ok=%v, err=%v), want (false, nil)", ok, err)
	}

	// LookupInstalledByLink matches only the exact runtime symlink filename.
	if _, ok, err := resolver.LookupInstalledByLink(t.Context(), ""); err != nil || ok {
		t.Fatalf("LookupInstalledByLink(empty) = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
	if _, ok, err := resolver.LookupInstalledByLink(t.Context(), "Fix Common Problems"); err != nil || ok {
		t.Fatalf("LookupInstalledByLink(manifest name) = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
	byLink, ok, err := resolver.LookupInstalledByLink(t.Context(), "fix.common.problems.plg")
	if err != nil || !ok || byLink.Link != "fix.common.problems.plg" {
		t.Fatalf("LookupInstalledByLink(exact) = (%+v, %v, %v), want exact match", byLink, ok, err)
	}
}
