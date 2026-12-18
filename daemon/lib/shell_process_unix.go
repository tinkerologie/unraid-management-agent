//go:build darwin || linux

package lib

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

func cancelProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}

// cancelProcessGroupWithHook stops the process group, lets inspect examine the
// frozen group, then kills it. SIGKILL also terminates stopped processes.
func cancelProcessGroupWithHook(cmd *exec.Cmd, inspect func(pgid int)) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		pgid := cmd.Process.Pid
		hostGroupFreezer.freeze(pgid, func() error { return syscall.Kill(-pgid, syscall.SIGSTOP) }, inspect)
		err := syscall.Kill(-pgid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}

// groupFreezer stops a process group and waits, within limit, until procRoot
// shows every member stopped or exited.
type groupFreezer struct {
	procRoot string
	limit    time.Duration
	poll     time.Duration
}

var hostGroupFreezer = groupFreezer{procRoot: "/proc", limit: 500 * time.Millisecond, poll: 5 * time.Millisecond}

// freeze sends stop and, once it succeeds, calls inspect after every member of
// pgid has stopped or exited, re-sending stop on each poll so children forked
// meanwhile stop too. When the limit expires, the signal fails or procRoot
// cannot be read (as on macOS), inspect runs without further waiting.
func (f groupFreezer) freeze(pgid int, stop func() error, inspect func(pgid int)) {
	if stop() != nil {
		return
	}
	deadline := time.Now().Add(f.limit)
	for !f.stopped(pgid) && time.Now().Before(deadline) {
		time.Sleep(f.poll)
		if stop() != nil {
			break
		}
	}
	inspect(pgid)
}

// stopped reports whether every member of pgid is stopped, a zombie or gone.
// An unreadable procRoot reports true, as it cannot be observed.
func (f groupFreezer) stopped(pgid int) bool {
	entries, err := os.ReadDir(f.procRoot)
	if err != nil {
		return true
	}
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		state, group, ok := procState(filepath.Join(f.procRoot, entry.Name(), "stat"))
		if ok && group == pgid && !bytes.ContainsAny(state, "TtZX") {
			return false
		}
	}
	return true
}

// procState returns the state and process group of a /proc/<pid>/stat file.
func procState(statPath string) (state []byte, pgid int, ok bool) {
	data, err := os.ReadFile(statPath) // #nosec G304 -- path built from the proc root and a numeric pid
	if err != nil {
		return nil, 0, false
	}
	// comm (field 2) is parenthesised and may itself contain ')' or spaces.
	end := bytes.LastIndexByte(data, ')')
	if end < 0 {
		return nil, 0, false
	}
	fields := bytes.Fields(data[end+1:])
	if len(fields) < 3 {
		return nil, 0, false
	}
	pgid, err = strconv.Atoi(string(fields[2]))
	return fields[0], pgid, err == nil
}
