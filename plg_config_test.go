package main

import (
	"os"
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
