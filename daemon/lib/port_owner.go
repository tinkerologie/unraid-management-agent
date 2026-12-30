package lib

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// PortHeldByOther reports whether a process not named owner listens on the TCP
// port. procRoot is normally /proc; socket tables that cannot be read are skipped.
func PortHeldByOther(procRoot string, port int, owner string) bool {
	listeners := make(map[string]bool) // "socket:[inode]" -> held by owner
	for _, table := range []string{"net/tcp", "net/tcp6"} {
		data, err := os.ReadFile(filepath.Join(procRoot, table)) // #nosec G304 -- fixed names below the proc root
		if err != nil {
			continue
		}
		for line := range strings.Lines(string(data)) {
			// "sl local_address rem_address st tx:rx tr:tm retrnsmt uid timeout inode ..."
			if fields := strings.Fields(line); len(fields) > 9 && TCPPortListening(port, []byte(line)) {
				listeners["socket:["+fields[9]+"]"] = false
			}
		}
	}
	if len(listeners) == 0 {
		return false
	}

	processes, _ := os.ReadDir(procRoot)
	for _, process := range processes {
		if _, err := strconv.Atoi(process.Name()); err != nil {
			continue
		}
		dir := filepath.Join(procRoot, process.Name())
		comm, err := os.ReadFile(filepath.Join(dir, "comm")) // #nosec G304 -- numeric entry of the proc root
		if err != nil || strings.TrimSpace(string(comm)) != owner {
			continue
		}
		fds, _ := os.ReadDir(filepath.Join(dir, "fd"))
		for _, fd := range fds {
			target, err := os.Readlink(filepath.Join(dir, "fd", fd.Name()))
			if _, listening := listeners[target]; err == nil && listening {
				listeners[target] = true
			}
		}
	}
	for _, held := range listeners {
		if !held {
			return true
		}
	}
	return false
}
