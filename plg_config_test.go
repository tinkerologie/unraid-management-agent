package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alecthomas/kong"
)

// PHP's parse_ini_file rejects the whole file when a line without "=" (such
// as a # comment) holds one of these characters. The settings page then reads
// every key, the API token included, as unset.
func TestPlgDefaultConfigParsesAsPHPIni(t *testing.T) {
	data, err := os.ReadFile("unraid-management-agent.plg")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(data), `<FILE Name="/boot/config/plugins/&name;/config.cfg">`)
	if !ok {
		t.Fatal("default config.cfg block not found in the plg")
	}
	block, _, ok := strings.Cut(rest, "]]>")
	if !ok {
		t.Fatal("default config.cfg block is not closed")
	}
	_, block, _ = strings.Cut(block, "<![CDATA[")
	for line := range strings.SplitSeq(block, "\n") {
		if !strings.Contains(line, "=") && strings.ContainsAny(line, `?{}|&~!()^"`) {
			t.Errorf("line breaks PHP's ini parser: %q", line)
		}
	}
}

func TestCORSOriginDisabledByDefault(t *testing.T) {
	t.Setenv("CORS_ORIGIN", "")
	if err := os.Unsetenv("CORS_ORIGIN"); err != nil {
		t.Fatal(err)
	}
	c := cli
	parser, err := kong.New(&c, kong.Exit(func(int) { t.Fatal("kong exited") }))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parser.Parse([]string{"boot"}); err != nil {
		t.Fatal(err)
	}
	if c.CORSOrigin != "" {
		t.Errorf("default CORS_ORIGIN = %q, want empty (no Access-Control-Allow-Origin header)", c.CORSOrigin)
	}
}

// The installer must repair every default comment that shipped with
// parentheses, and leave the rest of the user's config.cfg alone.
func TestPlgInstallerRepairsConfigComments(t *testing.T) {
	plg, err := os.ReadFile("unraid-management-agent.plg")
	if err != nil {
		t.Fatal(err)
	}
	var repair string
	for line := range strings.SplitSeq(string(plg), "\n") {
		if strings.HasPrefix(line, "sed -i ") && strings.Contains(line, "/config.cfg") {
			repair = strings.Replace(line, "sed -i ", "sed ", 1)
		}
	}
	if repair == "" {
		t.Fatal("config.cfg repair command not found in the plg")
	}

	dir := t.TempDir()
	in := "# Collection Intervals (seconds)\n# Collection intervals (seconds) - Power-optimized defaults\nAPI_TOKEN='a (b) c'\n"
	want := "# Collection intervals in seconds\n# Collection intervals in seconds - Power-optimized defaults\nAPI_TOKEN='a (b) c'\n"
	if err := os.WriteFile(filepath.Join(dir, "config.cfg"), []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "-c", repair) // #nosec G204 -- command comes from the repository's own plg
	cmd.Env = append(os.Environ(), "CONFIG_DIR="+dir)
	got, err := cmd.Output()
	if err != nil {
		t.Fatalf("repair command failed: %v", err)
	}
	if string(got) != want {
		t.Errorf("repaired config = %q, want %q", got, want)
	}
}
