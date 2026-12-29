package controllers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestValidateBatchUpdateContainerRefs(t *testing.T) {
	t.Run("rejects empty list", func(t *testing.T) {
		for _, refs := range [][]string{nil, {}} {
			_, err := ValidateBatchUpdateContainerRefs(refs)
			if err == nil {
				t.Fatalf("expected error for %v, got nil", refs)
			}
			if HTTPStatusCode(err) != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (err=%v)", HTTPStatusCode(err), err)
			}
		}
	})

	t.Run("rejects more than 100 refs even with duplicates", func(t *testing.T) {
		refs := make([]string, 101)
		for i := range refs {
			refs[i] = "plex"
		}
		_, err := ValidateBatchUpdateContainerRefs(refs)
		if err == nil {
			t.Fatal("expected error for 101 refs, got nil")
		}
		if HTTPStatusCode(err) != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (err=%v)", HTTPStatusCode(err), err)
		}
	})

	t.Run("accepts exactly 100 unique refs", func(t *testing.T) {
		refs := make([]string, 100)
		for i := range refs {
			refs[i] = fmt.Sprintf("app-%03d", i)
		}
		got, err := ValidateBatchUpdateContainerRefs(refs)
		if err != nil {
			t.Fatalf("unexpected error for 100 refs: %v", err)
		}
		if len(got) != 100 {
			t.Fatalf("len = %d, want 100", len(got))
		}
	})

	t.Run("rejects invalid container refs", func(t *testing.T) {
		badCases := [][]string{
			{""},
			{"plex", "../escape"},
			{"plex", "bad/name"},
			{"plex", "bad\\name"},
			{"plex", "bad\x00name"},
			{"plex", "bad name"},
			{"-leading-dash"},
			{".leading-dot"},
		}
		for _, refs := range badCases {
			_, err := ValidateBatchUpdateContainerRefs(refs)
			if err == nil {
				t.Fatalf("expected error for %q, got nil", refs)
			}
			if HTTPStatusCode(err) != http.StatusBadRequest {
				t.Fatalf("status = %d for %q, want 400 (err=%v)", HTTPStatusCode(err), refs, err)
			}
		}
	})

	t.Run("deduplicates repeated refs while preserving order", func(t *testing.T) {
		got, err := ValidateBatchUpdateContainerRefs([]string{
			"sonarr", "plex", "sonarr", "aaaaaaaaaaaa", "radarr", "plex", "aaaaaaaaaaaa",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []string{"sonarr", "plex", "aaaaaaaaaaaa", "radarr"}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})
}

func TestUpdateContainersSequentialDedupContinueOnError(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", dir)
	secret := "batch-registry-secret-do-not-leak" // pragma: allowlist secret
	cfg, _ := json.Marshal(map[string]any{
		"auths": map[string]any{
			"ghcr.io": map[string]any{
				"auth": base64.StdEncoding.EncodeToString([]byte("u:" + secret)),
			},
		},
	})
	if err := os.WriteFile(filepath.Join(dir, "config.json"), cfg, 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var inspectOrder []string
	var inFlight int
	var maxConcurrent int
	pulled := map[string]bool{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(r.URL.Path, "/v1.56")
		switch {
		case path == "/_ping":
			w.Header().Set("API-Version", "1.56")
		case strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/json"):
			name := strings.TrimSuffix(strings.TrimPrefix(path, "/containers/"), "/json")
			mu.Lock()
			inFlight++
			if inFlight > maxConcurrent {
				maxConcurrent = inFlight
			}
			if len(inspectOrder) == 0 || inspectOrder[len(inspectOrder)-1] != name {
				inspectOrder = append(inspectOrder, name)
			}
			mu.Unlock()
			defer func() {
				mu.Lock()
				inFlight--
				mu.Unlock()
			}()

			switch name {
			case "app1", "aaaaaaaaaaaa0001":
				_, _ = fmt.Fprint(w, `{"Id":"aaaaaaaaaaaa0001","Name":"/app1","Image":"sha256:old1","Config":{"Image":"nginx:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`)
			case "currentapp", "aaaaaaaaaaaa0002":
				_, _ = fmt.Fprint(w, `{"Id":"aaaaaaaaaaaa0002","Name":"/currentapp","Image":"sha256:same2","Config":{"Image":"redis:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`)
			case "privfail", "aaaaaaaaaaaa0003":
				_, _ = fmt.Fprint(w, `{"Id":"aaaaaaaaaaaa0003","Name":"/privfail","Image":"sha256:old3","Config":{"Image":"ghcr.io/org/privfail:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`)
			case "app2", "aaaaaaaaaaaa0004":
				_, _ = fmt.Fprint(w, `{"Id":"aaaaaaaaaaaa0004","Name":"/app2","Image":"sha256:old4","Config":{"Image":"alpine:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`)
			default:
				w.WriteHeader(http.StatusNotFound)
				_, _ = fmt.Fprintf(w, `{"message":"No such container: %s"}`, name)
			}
		case path == "/images/sha256:old1/json":
			_, _ = fmt.Fprint(w, `{"Id":"sha256:old1"}`)
		case path == "/images/sha256:same2/json" || path == "/images/redis:latest/json":
			_, _ = fmt.Fprint(w, `{"Id":"sha256:same2"}`)
		case path == "/images/sha256:old3/json":
			_, _ = fmt.Fprint(w, `{"Id":"sha256:old3"}`)
		case path == "/images/sha256:old4/json":
			_, _ = fmt.Fprint(w, `{"Id":"sha256:old4"}`)
		case path == "/images/create":
			fromImage := r.URL.Query().Get("fromImage")
			if strings.Contains(fromImage, "privfail") {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = fmt.Fprintf(w, `{"message":"unauthorized: bad token (%s)"}`, secret)
				return
			}
			mu.Lock()
			switch {
			case strings.Contains(fromImage, "nginx"):
				pulled["nginx"] = true
			case strings.Contains(fromImage, "alpine"):
				pulled["alpine"] = true
			}
			mu.Unlock()
			_, _ = fmt.Fprintln(w, `{"status":"pulled"}`)
		case path == "/images/nginx:latest/json":
			mu.Lock()
			isPulled := pulled["nginx"]
			mu.Unlock()
			if isPulled {
				_, _ = fmt.Fprint(w, `{"Id":"sha256:new1"}`)
			} else {
				_, _ = fmt.Fprint(w, `{"Id":"sha256:old1"}`)
			}
		case path == "/images/alpine:latest/json":
			mu.Lock()
			isPulled := pulled["alpine"]
			mu.Unlock()
			if isPulled {
				_, _ = fmt.Fprint(w, `{"Id":"sha256:new4"}`)
			} else {
				_, _ = fmt.Fprint(w, `{"Id":"sha256:old4"}`)
			}
		case strings.HasSuffix(path, "/rename") || strings.HasSuffix(path, "/update"):
			_, _ = fmt.Fprint(w, `{"Warnings":[]}`)
		case path == "/containers/create":
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"Id":"bbbbbbbbbbbb9999"}`)
		case r.Method == http.MethodDelete && strings.HasPrefix(path, "/containers/"):
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", srv.URL)

	dc := NewDockerController()
	defer dc.Close() //nolint:errcheck

	res, err := dc.UpdateContainers(context.Background(), []string{
		"app1", "missing", "app1", "currentapp", "privfail", "app2", "missing",
	}, false)
	if err != nil {
		t.Fatalf("UpdateContainers returned unexpected error: %v", err)
	}

	if res.Succeeded != 2 || res.Failed != 2 || res.Skipped != 1 {
		t.Fatalf("counts = (succeeded=%d, failed=%d, skipped=%d), want (2, 2, 1); results=%+v",
			res.Succeeded, res.Failed, res.Skipped, res.Results)
	}
	if len(res.Results) != 5 {
		t.Fatalf("len(Results) = %d, want 5", len(res.Results))
	}

	mu.Lock()
	gotOrder := slices.Clone(inspectOrder)
	gotMaxConcurrent := maxConcurrent
	mu.Unlock()

	wantOrder := []string{"app1", "missing", "currentapp", "privfail", "app2"}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("inspect order = %v, want %v", gotOrder, wantOrder)
	}
	if gotMaxConcurrent != 1 {
		t.Fatalf("maxConcurrent = %d, want 1 (sequential execution)", gotMaxConcurrent)
	}

	// Ensure secret is never leaked in failure message.
	for _, r := range res.Results {
		if strings.Contains(r.Message, secret) {
			t.Fatalf("secret leaked in result message: %+v", r)
		}
	}
	if res.Results[1].ContainerName != "missing" || res.Results[1].Updated || res.Results[1].Recreated {
		t.Fatalf("unexpected failure entry for missing: %+v", res.Results[1])
	}
	if res.Results[2].ContainerName != "currentapp" || res.Results[2].Updated || res.Results[2].Recreated || !res.Results[2].Pulled {
		t.Fatalf("unexpected skipped entry for currentapp: %+v", res.Results[2])
	}
}

func TestUpdateContainersForceRecreatesUpToDate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(r.URL.Path, "/v1.56")
		switch {
		case path == "/_ping":
			w.Header().Set("API-Version", "1.56")
		case path == "/containers/currentapp/json" || path == "/containers/aaaaaaaaaaaa0002/json":
			_, _ = fmt.Fprint(w, `{"Id":"aaaaaaaaaaaa0002","Name":"/currentapp","Image":"sha256:same2","Config":{"Image":"redis:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`)
		case path == "/images/sha256:same2/json" || path == "/images/redis:latest/json":
			_, _ = fmt.Fprint(w, `{"Id":"sha256:same2"}`)
		case path == "/images/create":
			_, _ = fmt.Fprintln(w, `{"status":"pulled"}`)
		case strings.HasSuffix(path, "/rename") || strings.HasSuffix(path, "/update"):
			_, _ = fmt.Fprint(w, `{"Warnings":[]}`)
		case path == "/containers/create":
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"Id":"bbbbbbbbbbbb8888"}`)
		case r.Method == http.MethodDelete && strings.HasPrefix(path, "/containers/"):
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", srv.URL)

	dc := NewDockerController()
	defer dc.Close() //nolint:errcheck

	res, err := dc.UpdateContainers(context.Background(), []string{"currentapp"}, true)
	if err != nil {
		t.Fatalf("UpdateContainers(force=true) failed: %v", err)
	}
	if res.Succeeded != 1 || res.Failed != 0 || res.Skipped != 0 {
		t.Fatalf("counts = (succeeded=%d, failed=%d, skipped=%d), want (1, 0, 0); results=%+v",
			res.Succeeded, res.Failed, res.Skipped, res.Results)
	}
	if len(res.Results) != 1 || !res.Results[0].Recreated {
		t.Fatalf("expected recreated result, got %+v", res.Results)
	}
}
