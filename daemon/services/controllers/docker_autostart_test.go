package controllers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
)

// modifyAutostartFile delegates to modifyAutostartFileWithWait for existing
// docker_test.go unit tests.
func modifyAutostartFile(path, containerName string, enabled bool) error {
	return modifyAutostartFileWithWait(path, containerName, enabled, nil)
}

type fakeAutostartDockerEngine struct {
	containers map[string]struct {
		id   string
		name string
	}
}

func newFakeAutostartDockerEngine() *fakeAutostartDockerEngine {
	e := &fakeAutostartDockerEngine{
		containers: make(map[string]struct {
			id   string
			name string
		}),
	}
	add := func(id, name string) {
		entry := struct {
			id   string
			name string
		}{id: id, name: name}
		e.containers[name] = entry
		e.containers[id] = entry
		if len(id) >= 12 {
			e.containers[id[:12]] = entry
		}
	}
	add("1111111111111111111111111111111111111111111111111111111111111111", "plex")
	add("2222222222222222222222222222222222222222222222222222222222222222", "sonarr")
	add("3333333333333333333333333333333333333333333333333333333333333333", "radarr")
	return e
}

func (e *fakeAutostartDockerEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if strings.HasSuffix(r.URL.Path, "/_ping") {
		w.Header().Set("API-Version", "1.48")
		_, _ = w.Write([]byte(`"OK"`))
		return
	}
	if strings.HasSuffix(r.URL.Path, "/json") && strings.Contains(r.URL.Path, "/containers/") {
		idx := strings.Index(r.URL.Path, "/containers/")
		ref := strings.TrimSuffix(r.URL.Path[idx+len("/containers/"):], "/json")
		if c, ok := e.containers[ref]; ok {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":   c.id,
				"Name": "/" + c.name,
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "No such container: " + ref})
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

func useFakeAutostartEnv(t *testing.T) (string, *DockerController) {
	t.Helper()
	srv := httptest.NewServer(newFakeAutostartDockerEngine())
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", srv.URL)

	dir := t.TempDir()
	path := filepath.Join(dir, "unraid-autostart")
	restoreCtrl := SetDockerAutostartFile(path)
	t.Cleanup(restoreCtrl)
	restoreCol := collectors.SetDockerAutostartFile(path)
	t.Cleanup(restoreCol)

	ctrl := NewDockerController()
	t.Cleanup(func() { _ = ctrl.Close() })
	return path, ctrl
}

func TestSetAutostartWithWait_SingleContainer(t *testing.T) {
	t.Run("matches and removes waited entry without duplicates", func(t *testing.T) {
		path, ctrl := useFakeAutostartEnv(t)
		if err := os.WriteFile(path, []byte("sonarr 10\nplex 30\nradarr\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		if err := ctrl.SetAutostartWithWait(t.Context(), "111111111111", false, nil); err != nil {
			t.Fatalf("disable plex failed: %v", err)
		}

		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want := "sonarr 10\nradarr\n"
		if string(got) != want {
			t.Fatalf("file content = %q, want %q", string(got), want)
		}
	})

	t.Run("preserves existing wait delay when enabled=true and wait_seconds omitted", func(t *testing.T) {
		path, ctrl := useFakeAutostartEnv(t)
		if err := os.WriteFile(path, []byte("sonarr\nplex 30\nradarr 5\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		if err := ctrl.SetAutostartWithWait(t.Context(), "plex", true, nil); err != nil {
			t.Fatalf("enable plex failed: %v", err)
		}

		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want := "sonarr\nplex 30\nradarr 5\n"
		if string(got) != want {
			t.Fatalf("file content = %q, want %q", string(got), want)
		}
	})

	t.Run("updates wait delay and clears wait delay when wait_seconds=0", func(t *testing.T) {
		path, ctrl := useFakeAutostartEnv(t)
		if err := os.WriteFile(path, []byte("plex 30\nsonarr\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		wait45 := 45
		if err := ctrl.SetAutostartWithWait(t.Context(), "plex", true, &wait45); err != nil {
			t.Fatalf("update wait failed: %v", err)
		}
		got, _ := os.ReadFile(path)
		if string(got) != "plex 45\nsonarr\n" {
			t.Fatalf("after wait=45: got %q", string(got))
		}

		waitZero := 0
		if err := ctrl.SetAutostartWithWait(t.Context(), "plex", true, &waitZero); err != nil {
			t.Fatalf("clear wait failed: %v", err)
		}
		got, _ = os.ReadFile(path)
		if string(got) != "plex\nsonarr\n" {
			t.Fatalf("after wait=0: got %q, want %q", string(got), "plex\nsonarr\n")
		}
	})

	t.Run("appends new container with boundary wait=3600 and preserves file mode", func(t *testing.T) {
		path, ctrl := useFakeAutostartEnv(t)
		if err := os.WriteFile(path, []byte("sonarr\n"), 0o640); err != nil {
			t.Fatal(err)
		}

		waitMax := 3600
		if err := ctrl.SetAutostartWithWait(t.Context(), "plex", true, &waitMax); err != nil {
			t.Fatalf("enable with wait=3600 failed: %v", err)
		}
		got, _ := os.ReadFile(path)
		if string(got) != "sonarr\nplex 3600\n" {
			t.Fatalf("got %q", string(got))
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o640 {
			t.Fatalf("mode = %o, want 0640", info.Mode().Perm())
		}
	})

	t.Run("creates new file with 0644 permissions", func(t *testing.T) {
		path, ctrl := useFakeAutostartEnv(t)
		wait15 := 15
		if err := ctrl.SetAutostartWithWait(t.Context(), "plex", true, &wait15); err != nil {
			t.Fatalf("enable on missing file failed: %v", err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o644 {
			t.Fatalf("mode = %o, want 0644", info.Mode().Perm())
		}
	})

	t.Run("removes file cleanly when last entry disabled", func(t *testing.T) {
		path, ctrl := useFakeAutostartEnv(t)
		if err := os.WriteFile(path, []byte("plex 20\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := ctrl.SetAutostartWithWait(t.Context(), "plex", false, nil); err != nil {
			t.Fatalf("disable last failed: %v", err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("expected autostart file removed, stat err = %v", err)
		}
	})

	t.Run("rejects out-of-range wait_seconds with 400 and unknown container with 404", func(t *testing.T) {
		path, ctrl := useFakeAutostartEnv(t)
		if err := os.WriteFile(path, []byte("plex 10\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		for _, bad := range []int{-1, 3601} {
			w := bad
			err := ctrl.SetAutostartWithWait(t.Context(), "plex", true, &w)
			if err == nil || HTTPStatusCode(err) != http.StatusBadRequest {
				t.Fatalf("wait=%d: got err=%v status=%d, want 400", bad, err, HTTPStatusCode(err))
			}
		}

		err := ctrl.SetAutostartWithWait(t.Context(), "missing-container", true, nil)
		if err == nil || HTTPStatusCode(err) != http.StatusNotFound {
			t.Fatalf("unknown container: got err=%v status=%d, want 404", err, HTTPStatusCode(err))
		}

		// File must remain untouched after failed calls
		got, _ := os.ReadFile(path)
		if string(got) != "plex 10\n" {
			t.Fatalf("file was modified on error: %q", string(got))
		}
	})

	t.Run("respects cancelled context", func(t *testing.T) {
		path, ctrl := useFakeAutostartEnv(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		if err := ctrl.SetAutostartWithWait(ctx, "plex", true, nil); err == nil {
			t.Fatal("expected error for cancelled context, got nil")
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("autostart file must not be created on cancelled context, stat err = %v", err)
		}
	})

	t.Run("rejects symlink target and masks overly permissive mode", func(t *testing.T) {
		path, ctrl := useFakeAutostartEnv(t)
		outside := filepath.Join(t.TempDir(), "outside-target")
		if err := os.WriteFile(outside, []byte("secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, path); err != nil {
			t.Fatal(err)
		}

		// Both write and removal must refuse symlinks.
		if _, err := ctrl.SetAutostartOrder(t.Context(), []dto.DockerAutostartEntry{
			{ID: "plex", AutoStart: true},
		}); err == nil {
			t.Fatal("expected SetAutostartOrder write to reject symlink target")
		}
		if _, err := ctrl.SetAutostartOrder(t.Context(), []dto.DockerAutostartEntry{}); err == nil {
			t.Fatal("expected SetAutostartOrder remove to reject symlink target")
		}
		if err := ctrl.SetAutostartWithWait(t.Context(), "plex", true, nil); err == nil {
			t.Fatal("expected SetAutostartWithWait to reject symlink target")
		}
		gotOutside, _ := os.ReadFile(outside)
		if string(gotOutside) != "secret\n" {
			t.Fatalf("symlink target was modified: %q", string(gotOutside))
		}

		// Replace symlink with an overly permissive 0777 regular file; write must mask to 0644.
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("sonarr\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o777); err != nil {
			t.Fatal(err)
		}
		if err := ctrl.SetAutostartWithWait(t.Context(), "plex", true, nil); err != nil {
			t.Fatalf("SetAutostartWithWait failed: %v", err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o644 {
			t.Fatalf("masked mode = %o, want 0644", info.Mode().Perm())
		}
	})
}

func TestSetAutostartOrder_BatchAtomic(t *testing.T) {
	t.Run("writes exact order with waits and skips disabled entries", func(t *testing.T) {
		path, ctrl := useFakeAutostartEnv(t)
		wait20 := 20
		waitZero := 0

		res, err := ctrl.SetAutostartOrder(context.Background(), []dto.DockerAutostartEntry{
			{ID: "333333333333", AutoStart: true, WaitSeconds: &wait20},
			{ID: "sonarr", AutoStart: false},
			{ID: "plex", AutoStart: true, WaitSeconds: &waitZero},
		})
		if err != nil {
			t.Fatalf("SetAutostartOrder failed: %v", err)
		}
		if res.EnabledCount != 2 || res.FileRemoved || len(res.Containers) != 3 {
			t.Fatalf("unexpected result: %+v", res)
		}
		if res.Containers[0].ContainerName != "radarr" || res.Containers[0].AutoStartOrder != 1 || res.Containers[0].AutoStartWait != 20 {
			t.Fatalf("unexpected entry[0]: %+v", res.Containers[0])
		}
		if res.Containers[1].ContainerName != "sonarr" || res.Containers[1].AutoStart || res.Containers[1].AutoStartOrder != 0 {
			t.Fatalf("unexpected entry[1]: %+v", res.Containers[1])
		}
		if res.Containers[2].ContainerName != "plex" || res.Containers[2].AutoStartOrder != 2 || res.Containers[2].AutoStartWait != 0 {
			t.Fatalf("unexpected entry[2]: %+v", res.Containers[2])
		}

		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want := "radarr 20\nplex\n"
		if string(got) != want {
			t.Fatalf("file content = %q, want %q", string(got), want)
		}

		// Must never create or touch userprefs.cfg
		if _, err := os.Stat(filepath.Join(filepath.Dir(path), "userprefs.cfg")); !os.IsNotExist(err) {
			t.Fatalf("userprefs.cfg should not exist")
		}
	})

	t.Run("preserves omitted waits and reports removed unlisted containers", func(t *testing.T) {
		path, ctrl := useFakeAutostartEnv(t)
		if err := os.WriteFile(path, []byte("sonarr 30\nplex 60\nradarr 5\nstale\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		waitZero := 0

		res, err := ctrl.SetAutostartOrder(context.Background(), []dto.DockerAutostartEntry{
			{ID: "plex", AutoStart: true},
			{ID: "radarr", AutoStart: true, WaitSeconds: &waitZero},
		})
		if err != nil {
			t.Fatalf("SetAutostartOrder failed: %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != "plex 60\nradarr\n" {
			t.Fatalf("file content = %q (err=%v), want omitted wait kept and explicit 0 cleared", got, err)
		}
		if res.Containers[0].AutoStartWait != 60 || res.Containers[1].AutoStartWait != 0 {
			t.Errorf("applied waits = %+v, want 60 and 0", res.Containers)
		}
		if !slices.Equal(res.Removed, []string{"sonarr", "stale"}) {
			t.Errorf("Removed = %v, want [sonarr stale]", res.Removed)
		}

		// A listed auto_start=false entry is reported in Containers, not Removed.
		res, err = ctrl.SetAutostartOrder(context.Background(), []dto.DockerAutostartEntry{{ID: "plex", AutoStart: false}})
		if err != nil || !res.FileRemoved || !slices.Equal(res.Removed, []string{"radarr"}) {
			t.Fatalf("disable result = %+v (err=%v), want file removed and Removed=[radarr]", res, err)
		}
	})

	t.Run("removes autostart file when zero entries enabled", func(t *testing.T) {
		path, ctrl := useFakeAutostartEnv(t)
		if err := os.WriteFile(path, []byte("plex 10\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		res, err := ctrl.SetAutostartOrder(context.Background(), []dto.DockerAutostartEntry{
			{ID: "plex", AutoStart: false},
		})
		if err != nil {
			t.Fatalf("SetAutostartOrder disable all failed: %v", err)
		}
		if res.EnabledCount != 0 || !res.FileRemoved {
			t.Fatalf("expected EnabledCount=0 and FileRemoved=true, got %+v", res)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("expected autostart file removed, stat err = %v", err)
		}

		// Explicit empty slice also removes file cleanly without error.
		if err := os.WriteFile(path, []byte("plex 10\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		resEmpty, err := ctrl.SetAutostartOrder(context.Background(), []dto.DockerAutostartEntry{})
		if err != nil {
			t.Fatalf("SetAutostartOrder empty slice failed: %v", err)
		}
		if resEmpty.EnabledCount != 0 || !resEmpty.FileRemoved {
			t.Fatalf("expected EnabledCount=0 and FileRemoved=true for empty slice, got %+v", resEmpty)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("expected autostart file removed on empty slice, stat err = %v", err)
		}
	})

	t.Run("validates atomically and leaves file untouched on errors", func(t *testing.T) {
		path, ctrl := useFakeAutostartEnv(t)
		initial := "plex 15\n"
		if err := os.WriteFile(path, []byte(initial), 0o644); err != nil {
			t.Fatal(err)
		}

		neg := -1
		tooHigh := 3601
		cases := []struct {
			name       string
			entries    []dto.DockerAutostartEntry
			wantStatus int
		}{
			{"nil list", nil, http.StatusBadRequest},
			{"empty ref", []dto.DockerAutostartEntry{{ID: "", AutoStart: true}}, http.StatusBadRequest},
			{"path traversal ref", []dto.DockerAutostartEntry{{ID: "../etc/passwd", AutoStart: true}}, http.StatusBadRequest},
			{"duplicate raw ref", []dto.DockerAutostartEntry{{ID: "plex", AutoStart: true}, {ID: "plex", AutoStart: false}}, http.StatusBadRequest},
			{"duplicate resolved ref (ID and name)", []dto.DockerAutostartEntry{{ID: "111111111111", AutoStart: true}, {ID: "plex", AutoStart: true}}, http.StatusBadRequest},
			{"negative wait", []dto.DockerAutostartEntry{{ID: "plex", AutoStart: true, WaitSeconds: &neg}}, http.StatusBadRequest},
			{"wait above 3600 even when disabled", []dto.DockerAutostartEntry{{ID: "plex", AutoStart: false, WaitSeconds: &tooHigh}}, http.StatusBadRequest},
			{"unknown container", []dto.DockerAutostartEntry{{ID: "plex", AutoStart: true}, {ID: "ghost", AutoStart: true}}, http.StatusNotFound},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := ctrl.SetAutostartOrder(context.Background(), tc.entries)
				if err == nil || HTTPStatusCode(err) != tc.wantStatus {
					t.Fatalf("got err=%v status=%d, want status=%d", err, HTTPStatusCode(err), tc.wantStatus)
				}
				got, readErr := os.ReadFile(path)
				if readErr != nil || string(got) != initial {
					t.Fatalf("autostart file mutated on error: err=%v content=%q", readErr, string(got))
				}
			})
		}
	})

	t.Run("concurrent reads and writes are race-safe", func(t *testing.T) {
		path, _ := useFakeAutostartEnv(t)
		wait5 := 5
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				c := NewDockerController()
				defer func() { _ = c.Close() }()
				_ = c.SetAutostartWithWait(context.Background(), "plex", true, &wait5)
			})
			wg.Go(func() {
				c := NewDockerController()
				defer func() { _ = c.Close() }()
				_, _ = c.SetAutostartOrder(context.Background(), []dto.DockerAutostartEntry{
					{ID: "plex", AutoStart: true, WaitSeconds: &wait5},
					{ID: "sonarr", AutoStart: true},
				})
			})
			wg.Go(func() {
				_, _ = collectors.ReadAutostartEntries(path)
			})
		}
		wg.Wait()
	})
}

func TestDockerAutostartErrorBranches(t *testing.T) {
	t.Run("SetAutostartWithWait rejects invalid ref and nil ctx works", func(t *testing.T) {
		path, ctrl := useFakeAutostartEnv(t)
		if err := ctrl.SetAutostartWithWait(t.Context(), "../bad", true, nil); err == nil || HTTPStatusCode(err) != http.StatusBadRequest {
			t.Fatalf("invalid ref: err=%v status=%d, want 400", err, HTTPStatusCode(err))
		}
		//nolint:staticcheck // intentionally testing nil context fallback
		if err := ctrl.SetAutostartWithWait(nil, "plex", true, nil); err != nil {
			t.Fatalf("nil ctx failed: %v", err)
		}
		// Disabling a container not in the list is a no-op.
		if err := ctrl.SetAutostartWithWait(t.Context(), "sonarr", false, nil); err != nil {
			t.Fatalf("disable absent container failed: %v", err)
		}
		got, _ := os.ReadFile(path)
		if string(got) != "plex\n" {
			t.Fatalf("unexpected file after no-op disable: %q", string(got))
		}
	})

	t.Run("SetAutostartOrder rejects >1000 entries", func(t *testing.T) {
		_, ctrl := useFakeAutostartEnv(t)
		tooMany := make([]dto.DockerAutostartEntry, maxAutostartBatchEntries+1)
		for i := range tooMany {
			tooMany[i] = dto.DockerAutostartEntry{ID: "plex", AutoStart: true}
		}
		if _, err := ctrl.SetAutostartOrder(t.Context(), tooMany); err == nil || HTTPStatusCode(err) != http.StatusBadRequest {
			t.Fatalf("too many entries: err=%v status=%d, want 400", err, HTTPStatusCode(err))
		}
	})

	t.Run("resolveContainerIdentity handles init failure, 500, and invalid Docker name", func(t *testing.T) {
		t.Setenv("DOCKER_HOST", "invalid")
		badCtrl := NewDockerController()
		t.Cleanup(func() { _ = badCtrl.Close() })
		if err := badCtrl.SetAutostartWithWait(t.Context(), "plex", true, nil); err == nil || HTTPStatusCode(err) != http.StatusInternalServerError {
			t.Fatalf("init failure: err=%v status=%d, want 500", err, HTTPStatusCode(err))
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(r.URL.Path, "/_ping"):
				w.Header().Set("API-Version", "1.48")
			case strings.Contains(r.URL.Path, "/containers/badname/json"):
				_, _ = w.Write([]byte(`{"Id":"111111111111","Name":"/has space"}`))
			case strings.Contains(r.URL.Path, "/containers/dup1/json"):
				_, _ = w.Write([]byte(`{"Id":"sameid111111","Name":"/alpha"}`))
			case strings.Contains(r.URL.Path, "/containers/dup2/json"):
				_, _ = w.Write([]byte(`{"Id":"sameid111111","Name":"/beta"}`))
			default:
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"message":"daemon boom"}`))
			}
		}))
		t.Cleanup(srv.Close)
		t.Setenv("DOCKER_HOST", srv.URL)

		ctrl := NewDockerController()
		t.Cleanup(func() { _ = ctrl.Close() })

		if err := ctrl.SetAutostartWithWait(t.Context(), "badname", true, nil); err == nil || HTTPStatusCode(err) != http.StatusInternalServerError {
			t.Fatalf("bad docker name: err=%v status=%d, want 500", err, HTTPStatusCode(err))
		}
		if err := ctrl.SetAutostartWithWait(t.Context(), "boom", true, nil); err == nil || HTTPStatusCode(err) != http.StatusInternalServerError {
			t.Fatalf("500 inspect: err=%v status=%d, want 500", err, HTTPStatusCode(err))
		}
		if _, err := ctrl.SetAutostartOrder(t.Context(), []dto.DockerAutostartEntry{
			{ID: "dup1", AutoStart: true},
			{ID: "dup2", AutoStart: true},
		}); err == nil || HTTPStatusCode(err) != http.StatusBadRequest {
			t.Fatalf("duplicate resolved ID: err=%v status=%d, want 400", err, HTTPStatusCode(err))
		}
	})

	t.Run("modifyAutostartFileWithWait validation and write failures", func(t *testing.T) {
		badWait := -1
		if err := modifyAutostartFileWithWait(filepath.Join(t.TempDir(), "a"), "plex", true, &badWait); err == nil {
			t.Fatal("expected error for invalid wait")
		}
		if err := modifyAutostartFileWithWait(filepath.Join(t.TempDir(), "a"), "bad name", true, nil); err == nil {
			t.Fatal("expected error for whitespace container name")
		}
		// Write failure in non-existent parent directory.
		missingDirPath := filepath.Join(t.TempDir(), "no-such-dir", "unraid-autostart")
		if err := modifyAutostartFileWithWait(missingDirPath, "plex", true, nil); err == nil || HTTPStatusCode(err) != http.StatusInternalServerError {
			t.Fatalf("missing parent dir write: err=%v status=%d, want 500", err, HTTPStatusCode(err))
		}
		// SetAutostartOrder write failure in non-existent parent directory.
		_, ctrl := useFakeAutostartEnv(t)
		restore := SetDockerAutostartFile(missingDirPath)
		t.Cleanup(restore)
		if _, err := ctrl.SetAutostartOrder(t.Context(), []dto.DockerAutostartEntry{
			{ID: "plex", AutoStart: true},
		}); err == nil || HTTPStatusCode(err) != http.StatusInternalServerError {
			t.Fatalf("SetAutostartOrder write failure: err=%v status=%d, want 500", err, HTTPStatusCode(err))
		}

		// Lstat failure (ENOTDIR) when parent component is a regular file.
		regularFile := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(regularFile, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := writeAutostartFileLocked(filepath.Join(regularFile, "autostart"), nil); err == nil {
			t.Fatal("expected Lstat ENOTDIR error, got nil")
		}
	})

	t.Run("remove failure in read-only directory", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory write permissions")
		}
		roDir := filepath.Join(t.TempDir(), "ro-dir")
		if err := os.Mkdir(roDir, 0o700); err != nil {
			t.Fatal(err)
		}
		roFile := filepath.Join(roDir, "unraid-autostart")
		if err := os.WriteFile(roFile, []byte("plex\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(roDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })
		if _, err := writeAutostartFileLocked(roFile, nil); err == nil {
			t.Fatal("expected remove failure in read-only directory, got nil")
		}
	})
}
