package controllers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestReconcileUnraidUpdateStatus(t *testing.T) {
	t.Run("missing file is a clean no-op", func(t *testing.T) {
		orig := unraidUpdateStatusPath
		unraidUpdateStatusPath = filepath.Join(t.TempDir(), "nonexistent.json")
		t.Cleanup(func() { unraidUpdateStatusPath = orig })

		reconcileUnraidUpdateStatus("ghcr.io/org/app:latest", "sha256:abc")
		if _, err := os.Stat(unraidUpdateStatusPath); !os.IsNotExist(err) {
			t.Fatalf("expected file not to be created, err=%v", err)
		}
	})

	t.Run("updates matching entry atomically and preserves others", func(t *testing.T) {
		dir := t.TempDir()
		statusPath := filepath.Join(dir, "unraid-update-status.json")
		orig := unraidUpdateStatusPath
		unraidUpdateStatusPath = statusPath
		t.Cleanup(func() { unraidUpdateStatusPath = orig })

		initial := map[string]map[string]any{
			"linuxserver/plex:latest": {
				"local":  "sha256:olddigest",
				"remote": "sha256:newdigest",
				"status": "false",
				"extra":  "preserve-me",
			},
			"ghcr.io/other/app:v1": {
				"local":  "sha256:other1",
				"remote": "sha256:other2",
				"status": "false",
			},
		}
		raw, err := json.MarshalIndent(initial, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(statusPath, raw, 0o644); err != nil {
			t.Fatal(err)
		}

		// Match via normalized Docker Hub ref ("docker.io/linuxserver/plex" -> "linuxserver/plex:latest")
		reconcileUnraidUpdateStatus("docker.io/linuxserver/plex", "sha256:newdigest")

		updatedRaw, err := os.ReadFile(statusPath)
		if err != nil {
			t.Fatal(err)
		}
		var updated map[string]map[string]any
		if err := json.Unmarshal(updatedRaw, &updated); err != nil {
			t.Fatal(err)
		}
		plex := updated["linuxserver/plex:latest"]
		if plex["local"] != "sha256:newdigest" || plex["remote"] != "sha256:newdigest" || plex["status"] != "true" {
			t.Fatalf("plex entry not reconciled: %+v", plex)
		}
		if plex["extra"] != "preserve-me" {
			t.Fatalf("plex extra field lost: %+v", plex)
		}
		if updated["ghcr.io/other/app:v1"]["status"] != "false" {
			t.Fatalf("unrelated entry modified: %+v", updated["ghcr.io/other/app:v1"])
		}
	})

	t.Run("malformed JSON is ignored without panic", func(t *testing.T) {
		dir := t.TempDir()
		statusPath := filepath.Join(dir, "unraid-update-status.json")
		orig := unraidUpdateStatusPath
		unraidUpdateStatusPath = statusPath
		t.Cleanup(func() { unraidUpdateStatusPath = orig })

		if err := os.WriteFile(statusPath, []byte("{not-json"), 0o644); err != nil {
			t.Fatal(err)
		}
		reconcileUnraidUpdateStatus("ghcr.io/org/app:latest", "sha256:abc")
		got, err := os.ReadFile(statusPath)
		if err != nil || string(got) != "{not-json" {
			t.Fatalf("malformed file unexpectedly altered: %q, err=%v", got, err)
		}
	})

	t.Run("edge cases: empty args, exact match, already current, nil entry, empty map", func(t *testing.T) {
		dir := t.TempDir()
		statusPath := filepath.Join(dir, "unraid-update-status.json")
		orig := unraidUpdateStatusPath
		unraidUpdateStatusPath = statusPath
		t.Cleanup(func() { unraidUpdateStatusPath = orig })

		reconcileUnraidUpdateStatus("", "sha256:abc")
		reconcileUnraidUpdateStatus("nginx", "")

		// Empty JSON object
		if err := os.WriteFile(statusPath, []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		reconcileUnraidUpdateStatus("nginx", "sha256:abc")

		// Exact match, already current, and nil entry
		initial := map[string]map[string]any{
			"ghcr.io/org/app:v1": {
				"local":  "sha256:d1",
				"remote": "sha256:d2",
				"status": "false",
			},
			"nginx:latest": nil,
		}
		raw, _ := json.Marshal(initial)
		if err := os.WriteFile(statusPath, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		reconcileUnraidUpdateStatus("ghcr.io/org/app:v1", "sha256:d2")
		// Second call when already reconciled is a no-op
		reconcileUnraidUpdateStatus("ghcr.io/org/app:v1", "sha256:d2")
		// Non-matching image leaves file unchanged
		reconcileUnraidUpdateStatus("localhost:5000/other:1", "sha256:d9")
		// Nil entry ignored cleanly
		reconcileUnraidUpdateStatus("nginx", "sha256:d9")
	})

	t.Run("preserves @digest identity and does not overwrite digest-pinned entries", func(t *testing.T) {
		dir := t.TempDir()
		statusPath := filepath.Join(dir, "unraid-update-status.json")
		orig := unraidUpdateStatusPath
		unraidUpdateStatusPath = statusPath
		t.Cleanup(func() { unraidUpdateStatusPath = orig })

		initial := map[string]map[string]any{
			"repo/app@sha256:old": {
				"local":  "sha256:old",
				"remote": "sha256:new",
				"status": "false",
			},
		}
		raw, _ := json.Marshal(initial)
		if err := os.WriteFile(statusPath, raw, 0o644); err != nil {
			t.Fatal(err)
		}

		reconcileUnraidUpdateStatus("repo/app:latest", "sha256:new")

		afterRaw, _ := os.ReadFile(statusPath)
		var after map[string]map[string]any
		if err := json.Unmarshal(afterRaw, &after); err != nil {
			t.Fatal(err)
		}
		if after["repo/app@sha256:old"]["status"] != "false" || after["repo/app@sha256:old"]["local"] != "sha256:old" {
			t.Fatalf("digest-pinned entry was wrongly modified by tag update: %+v", after)
		}
	})

	t.Run("concurrent updates do not clobber each other", func(t *testing.T) {
		dir := t.TempDir()
		statusPath := filepath.Join(dir, "unraid-update-status.json")
		orig := unraidUpdateStatusPath
		unraidUpdateStatusPath = statusPath
		t.Cleanup(func() { unraidUpdateStatusPath = orig })

		initial := map[string]map[string]any{
			"ghcr.io/org/a:latest": {"local": "sha256:a0", "remote": "sha256:a1", "status": "false"},
			"ghcr.io/org/b:latest": {"local": "sha256:b0", "remote": "sha256:b1", "status": "false"},
		}
		raw, _ := json.Marshal(initial)
		if err := os.WriteFile(statusPath, raw, 0o644); err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		wg.Go(func() { reconcileUnraidUpdateStatus("ghcr.io/org/a:latest", "sha256:a1") })
		wg.Go(func() { reconcileUnraidUpdateStatus("ghcr.io/org/b:latest", "sha256:b1") })
		wg.Wait()

		afterRaw, _ := os.ReadFile(statusPath)
		var after map[string]map[string]any
		if err := json.Unmarshal(afterRaw, &after); err != nil {
			t.Fatal(err)
		}
		if after["ghcr.io/org/a:latest"]["status"] != "true" || after["ghcr.io/org/b:latest"]["status"] != "true" {
			t.Fatalf("lost concurrent update: %+v", after)
		}
	})
}
