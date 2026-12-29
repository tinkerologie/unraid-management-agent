package collectors

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

func TestDockerCollectorPopulatesAutostartMetadata(t *testing.T) {
	autostartPath := filepath.Join(t.TempDir(), "unraid-autostart")
	content := strings.Join([]string{
		"",
		"  plex   30  ",
		"sonarr\r",
		"radarr 0",
		"plex 99",         // duplicate: first entry must win
		"bazarr notanint", // malformed wait: autostart still true, wait 0
		"lidarr -5",       // negative wait: autostart still true, wait 0
		"",
	}, "\n")
	if err := os.WriteFile(autostartPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write autostart file: %v", err)
	}
	restore := SetDockerAutostartFile(autostartPath)
	t.Cleanup(restore)

	const containerList = `[
	  {"Id":"1111111111111111111111111111111111111111111111111111111111111111","Names":["/plex"],"State":"running","Image":"plexinc/pms-docker:latest"},
	  {"Id":"2222222222222222222222222222222222222222222222222222222222222222","Names":["/sonarr"],"State":"exited","Image":"lscr.io/linuxserver/sonarr:latest"},
	  {"Id":"3333333333333333333333333333333333333333333333333333333333333333","Names":["/radarr"],"State":"exited","Image":"lscr.io/linuxserver/radarr:latest"},
	  {"Id":"4444444444444444444444444444444444444444444444444444444444444444","Names":["/bazarr"],"State":"exited","Image":"lscr.io/linuxserver/bazarr:latest"},
	  {"Id":"5555555555555555555555555555555555555555555555555555555555555555","Names":["/lidarr"],"State":"exited","Image":"lscr.io/linuxserver/lidarr:latest"},
	  {"Id":"6666666666666666666666666666666666666666666666666666666666666666","Names":["/manual"],"State":"exited","Image":"alpine:latest"}
	]`

	hub := domain.NewEventBus(10)
	sub := hub.Sub(constants.TopicContainerListUpdate.Name)
	t.Cleanup(func() { hub.Unsub(sub) })

	dockerHost := startUnixDockerCollectorServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("API-Version", "1.48")
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = fmt.Fprint(w, containerList)
		case strings.HasSuffix(r.URL.Path, "/json"):
			_, _ = fmt.Fprint(w, `{"HostConfig":{"Memory":0}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Setenv("DOCKER_HOST", dockerHost)

	collector := NewDockerCollector(&domain.Context{Hub: hub}, nil)
	t.Cleanup(collector.Close)

	if err := collector.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh failed: %v", err)
	}

	var published []*dto.ContainerInfo
	select {
	case ev := <-sub:
		published = ev.([]*dto.ContainerInfo)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for container_list_update event")
	}

	raw, err := json.Marshal(published)
	if err != nil {
		t.Fatalf("marshal published: %v", err)
	}
	var wire []map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("unmarshal wire: %v", err)
	}

	byName := make(map[string]map[string]any, len(wire))
	for _, item := range wire {
		byName[item["name"].(string)] = item
	}

	// plex: running, order 1, wait 30 (duplicate line "plex 99" ignored)
	plex := byName["plex"]
	if plex["auto_start"] != true || plex["auto_start_order"] != float64(1) || plex["auto_start_wait"] != float64(30) {
		t.Fatalf("unexpected plex autostart wire payload: %v", plex)
	}

	// sonarr: stopped, order 2, no wait (omitted)
	sonarr := byName["sonarr"]
	if sonarr["auto_start"] != true || sonarr["auto_start_order"] != float64(2) {
		t.Fatalf("unexpected sonarr autostart wire payload: %v", sonarr)
	}
	if _, hasWait := sonarr["auto_start_wait"]; hasWait {
		t.Fatalf("expected auto_start_wait omitted for sonarr, got %v", sonarr["auto_start_wait"])
	}

	// radarr: order 3, explicit 0 wait omitted
	radarr := byName["radarr"]
	if radarr["auto_start"] != true || radarr["auto_start_order"] != float64(3) {
		t.Fatalf("unexpected radarr autostart wire payload: %v", radarr)
	}
	if _, hasWait := radarr["auto_start_wait"]; hasWait {
		t.Fatalf("expected auto_start_wait omitted for radarr (wait=0), got %v", radarr["auto_start_wait"])
	}

	// bazarr: order 4 (dense after ignored duplicate plex), malformed wait -> 0 omitted
	bazarr := byName["bazarr"]
	if bazarr["auto_start"] != true || bazarr["auto_start_order"] != float64(4) {
		t.Fatalf("unexpected bazarr autostart wire payload: %v", bazarr)
	}
	if _, hasWait := bazarr["auto_start_wait"]; hasWait {
		t.Fatalf("expected auto_start_wait omitted for bazarr, got %v", bazarr["auto_start_wait"])
	}

	// lidarr: order 5, negative wait -> 0 omitted
	lidarr := byName["lidarr"]
	if lidarr["auto_start"] != true || lidarr["auto_start_order"] != float64(5) {
		t.Fatalf("unexpected lidarr autostart wire payload: %v", lidarr)
	}
	if _, hasWait := lidarr["auto_start_wait"]; hasWait {
		t.Fatalf("expected auto_start_wait omitted for lidarr, got %v", lidarr["auto_start_wait"])
	}

	// manual: not in file -> auto_start false, order and wait omitted
	manual := byName["manual"]
	if manual["auto_start"] != false {
		t.Fatalf("expected auto_start=false for manual, got %v", manual["auto_start"])
	}
	if _, hasOrder := manual["auto_start_order"]; hasOrder {
		t.Fatalf("expected auto_start_order omitted for manual, got %v", manual["auto_start_order"])
	}
	if _, hasWait := manual["auto_start_wait"]; hasWait {
		t.Fatalf("expected auto_start_wait omitted for manual, got %v", manual["auto_start_wait"])
	}
}

func TestReadAutostartEntries_MissingAndOversized(t *testing.T) {
	t.Run("missing file returns empty slice without error", func(t *testing.T) {
		entries, err := ReadAutostartEntries(filepath.Join(t.TempDir(), "does-not-exist"))
		if err != nil {
			t.Fatalf("unexpected error for missing file: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected 0 entries, got %d", len(entries))
		}
	})

	t.Run("oversized file is rejected by bounded reader", func(t *testing.T) {
		oversized := bytes.Repeat([]byte("a"), MaxAutostartFileBytes+10)
		_, err := ParseAutostartEntries(bytes.NewReader(oversized))
		if err == nil {
			t.Fatal("expected error for oversized autostart file, got nil")
		}
	})

	t.Run("rejects symlink, directory, and FIFO without blocking", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "real-autostart")
		if err := os.WriteFile(target, []byte("plex 10\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "symlink-autostart")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadAutostartEntries(link); err == nil {
			t.Fatal("expected error reading symlinked autostart file, got nil")
		}

		subDir := filepath.Join(dir, "dir-autostart")
		if err := os.Mkdir(subDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadAutostartEntries(subDir); err == nil {
			t.Fatal("expected error reading directory as autostart file, got nil")
		}

		fifoPath := filepath.Join(dir, "fifo-autostart")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		if _, err := ReadAutostartEntries(fifoPath); err == nil {
			t.Fatal("expected error reading FIFO as autostart file, got nil")
		}
	})
}

func TestApplyDockerAutostartInfo(t *testing.T) {
	autostartPath := filepath.Join(t.TempDir(), "unraid-autostart")
	if err := os.WriteFile(autostartPath, []byte("alpha\nbeta 25\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	restore := SetDockerAutostartFile(autostartPath)
	t.Cleanup(restore)

	info := dto.ContainerInfo{Name: "beta"}
	ApplyDockerAutostartInfo(&info)
	if !info.AutoStart || info.AutoStartOrder != 2 || info.AutoStartWait != 25 {
		t.Fatalf("unexpected autostart info: %+v", info)
	}

	other := dto.ContainerInfo{Name: "gamma"}
	ApplyDockerAutostartInfo(&other)
	if other.AutoStart || other.AutoStartOrder != 0 || other.AutoStartWait != 0 {
		t.Fatalf("expected zero autostart info for gamma, got %+v", other)
	}

	// Nil and empty name are no-ops.
	ApplyDockerAutostartInfo(nil)
	empty := dto.ContainerInfo{}
	ApplyDockerAutostartInfo(&empty)
	if empty.AutoStart {
		t.Fatalf("expected AutoStart=false for empty name")
	}

	// LockAutostartFile acquires and releases exclusive lock cleanly.
	unlock := LockAutostartFile()
	entries, err := ReadAutostartEntriesLocked(autostartPath)
	unlock()
	if err != nil || len(entries) != 2 {
		t.Fatalf("ReadAutostartEntriesLocked under LockAutostartFile = (%+v, %v)", entries, err)
	}

	// ParseAutostartEntries propagates reader errors.
	if _, err := ParseAutostartEntries(iotest.ErrReader(errors.New("disk read error"))); err == nil {
		t.Fatal("expected error from failing reader, got nil")
	}

	// Unreadable (oversized or symlink) autostart file logs warning and leaves info untouched.
	dir := t.TempDir()
	oversizedPath := filepath.Join(dir, "oversized-autostart")
	if err := os.WriteFile(oversizedPath, bytes.Repeat([]byte("a"), MaxAutostartFileBytes+5), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadAutostartEntries(oversizedPath); err == nil {
		t.Fatal("expected error reading oversized autostart file")
	}
	restoreErrPath := SetDockerAutostartFile(oversizedPath)
	t.Cleanup(restoreErrPath)

	untouched := dto.ContainerInfo{Name: "beta", AutoStart: true, AutoStartOrder: 9}
	ApplyDockerAutostartInfo(&untouched)
	if !untouched.AutoStart || untouched.AutoStartOrder != 9 {
		t.Fatalf("expected untouched info on read error, got %+v", untouched)
	}

	c := NewDockerCollector(&domain.Context{}, nil)
	c.applyAutostartMetadata(nil)
	c.applyAutostartMetadata([]*dto.ContainerInfo{&untouched})

	// Missing autostart file (0 entries) returns early cleanly.
	restoreMissing := SetDockerAutostartFile(filepath.Join(dir, "missing-autostart"))
	t.Cleanup(restoreMissing)
	c.applyAutostartMetadata([]*dto.ContainerInfo{{Name: "beta"}})
}
