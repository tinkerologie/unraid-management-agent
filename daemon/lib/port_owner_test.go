package lib

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPortHeldByOther(t *testing.T) {
	const header = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	const sshIPv4 = "   0: 00000000:0016 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 100 1 0 100 0 0 10 0\n"
	const sshIPv6 = "   0: 00000000000000000000000000000000:0016 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 200 1 0 100 0 0 10 0\n"
	const session = "   1: 0100007F:0016 0100007F:C000 01 00000000:00000000 00:00000000 00000000     0        0 300 1 0 100 0 0 10 0\n"

	tests := []struct {
		name       string
		tcp, tcp6  string
		sshdSocket []string
		want       bool
	}{
		{"nothing listens", session, "", nil, false},
		{"sshd listens on both families", sshIPv4, sshIPv6, []string{"100", "200"}, false},
		{"another service listens while sshd is stopped", sshIPv4, "", nil, true},
		{"another service listens while sshd only has a session", sshIPv4 + session, "", []string{"300"}, true},
		{"another service holds one family", sshIPv4, sshIPv6, []string{"100"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			write := func(name, content string) {
				t.Helper()
				path := filepath.Join(root, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			link := func(pid, inode string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Join(root, pid, "fd"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("socket:["+inode+"]", filepath.Join(root, pid, "fd", inode)); err != nil {
					t.Fatal(err)
				}
			}
			write("net/tcp", header+tt.tcp)
			write("net/tcp6", header+tt.tcp6)
			write("10/comm", "smbd\n")
			link("10", "100")
			write("20/comm", "sshd\n")
			for _, inode := range tt.sshdSocket {
				link("20", inode)
			}
			if got := PortHeldByOther(root, 22, "sshd"); got != tt.want {
				t.Errorf("PortHeldByOther() = %v, want %v", got, tt.want)
			}
		})
	}
}
