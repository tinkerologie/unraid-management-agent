package controllers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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

	t.Run("deduplicates exact repeated refs while preserving casing and order", func(t *testing.T) {
		fullUpper := strings.Repeat("ABCDEF01", 8)
		fullLower := strings.ToLower(fullUpper)
		got, err := ValidateBatchUpdateContainerRefs([]string{
			"sonarr", "plex", "sonarr", "ABC123DEF456", "radarr", "plex", "abc123def456", "ABC123DEF456", fullUpper, fullLower, fullUpper, // pragma: allowlist secret
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []string{"sonarr", "plex", "ABC123DEF456", "radarr", "abc123def456", fullUpper, fullLower} // pragma: allowlist secret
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

func TestUpdateContainersDeduplicatesIDAndNameAliases(t *testing.T) {
	const (
		plexShortID = "123456abcdef"                                                     // pragma: allowlist secret
		plexFullID  = "123456abcdef123456abcdef123456abcdef123456abcdef123456abcdef1234" // pragma: allowlist secret
	)

	for _, tc := range []struct {
		name string
		refs []string
	}{
		{name: "short ID then name", refs: []string{plexShortID, "plex"}},
		{name: "name then short ID", refs: []string{"plex", plexShortID}},
		{name: "uppercase short ID then name", refs: []string{strings.ToUpper(plexShortID), "plex"}},
		{name: "case-variant short IDs", refs: []string{strings.ToUpper(plexShortID), plexShortID}},
		{name: "name then full ID", refs: []string{"plex", plexFullID}},
		{name: "full ID then short ID then name", refs: []string{plexFullID, plexShortID, "plex"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pullCalls atomic.Int32
			var createCalls atomic.Int32
			var recreated atomic.Bool

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				path := strings.TrimPrefix(r.URL.Path, "/v1.56")
				switch {
				case path == "/_ping":
					w.Header().Set("API-Version", "1.56")
				case path == "/containers/plex/json":
					id := plexFullID
					if recreated.Load() {
						id = "999999abcdef999999abcdef999999abcdef999999abcdef999999abcdef9999" // pragma: allowlist secret
					}
					_, _ = fmt.Fprintf(w, `{"Id":%q,"Name":"/plex","Image":"sha256:same","Config":{"Image":"plex:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`, id)
				case strings.EqualFold(path, "/containers/"+plexShortID+"/json") || strings.EqualFold(path, "/containers/"+plexFullID+"/json"):
					if recreated.Load() {
						w.WriteHeader(http.StatusNotFound)
						_, _ = fmt.Fprint(w, `{"message":"No such container"}`)
						return
					}
					_, _ = fmt.Fprintf(w, `{"Id":%q,"Name":"/plex","Image":"sha256:same","Config":{"Image":"plex:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`, plexFullID)
				case path == "/images/sha256:same/json" || path == "/images/plex:latest/json":
					_, _ = fmt.Fprint(w, `{"Id":"sha256:same"}`)
				case path == "/images/create":
					pullCalls.Add(1)
					_, _ = fmt.Fprintln(w, `{"status":"pulled"}`)
				case strings.HasSuffix(path, "/rename") || strings.HasSuffix(path, "/update"):
					_, _ = fmt.Fprint(w, `{"Warnings":[]}`)
				case path == "/containers/create":
					createCalls.Add(1)
					recreated.Store(true)
					w.WriteHeader(http.StatusCreated)
					_, _ = fmt.Fprint(w, `{"Id":"999999abcdef999999abcdef999999abcdef999999abcdef999999abcdef9999"}`)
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

			res, err := dc.UpdateContainers(context.Background(), tc.refs, true)
			if err != nil {
				t.Fatalf("UpdateContainers(%v) error = %v", tc.refs, err)
			}
			if res.Succeeded != 1 || res.Failed != 0 || res.Skipped != 0 || len(res.Results) != 1 {
				t.Fatalf("counts = (succeeded=%d, failed=%d, skipped=%d, len=%d), want (1, 0, 0, 1); results=%+v",
					res.Succeeded, res.Failed, res.Skipped, len(res.Results), res.Results)
			}
			if pullCalls.Load() != 1 || createCalls.Load() != 1 {
				t.Fatalf("pullCalls=%d createCalls=%d, want 1, 1 (must not double-recreate alias)", pullCalls.Load(), createCalls.Load())
			}
		})
	}
}

func TestUpdateContainersCancelsMidBatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var inspected []string
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(r.URL.Path, "/v1.56")
		switch {
		case path == "/_ping":
			w.Header().Set("API-Version", "1.56")
		case strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/json"):
			name := strings.TrimSuffix(strings.TrimPrefix(path, "/containers/"), "/json")
			mu.Lock()
			if len(inspected) == 0 || inspected[len(inspected)-1] != name {
				inspected = append(inspected, name)
			}
			mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"Id":"%s000000000001","Name":"/%s","Image":"sha256:same","Config":{"Image":"redis:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`, name, name)
		case path == "/images/sha256:same/json" || path == "/images/redis:latest/json":
			_, _ = fmt.Fprint(w, `{"Id":"sha256:same"}`)
		case path == "/images/create":
			// Cancel context during the first container's pull so subsequent containers must not run.
			cancel()
			_, _ = fmt.Fprintln(w, `{"status":"pulled"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", srv.URL)

	dc := NewDockerController()
	defer dc.Close() //nolint:errcheck

	res, err := dc.UpdateContainers(ctx, []string{"app1", "app2", "app3", "app4"}, false)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("UpdateContainers() err = %v, want context.Canceled (res=%+v)", err, res)
	}
	// The interrupted container may have been touched, so it must be reported for the refresh.
	if res == nil || res.Failed != 1 || len(res.Results) != 1 || res.Results[0].ContainerName != "app1" {
		t.Fatalf("expected app1 recorded as failed on cancellation, got %+v", res)
	}
	mu.Lock()
	gotInspected := slices.Clone(inspected)
	mu.Unlock()
	if !slices.Equal(gotInspected, []string{"app1"}) {
		t.Fatalf("inspected containers = %v, want only [app1]", gotInspected)
	}
}

func TestUpdateContainersInspectTimeoutContinuesToNext(t *testing.T) {
	origTimeout := batchUpdateInspectTimeout
	batchUpdateInspectTimeout = 50 * time.Millisecond
	t.Cleanup(func() { batchUpdateInspectTimeout = origTimeout })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(r.URL.Path, "/v1.56")
		switch {
		case path == "/_ping":
			w.Header().Set("API-Version", "1.56")
		case path == "/containers/stalled/json":
			// Block until the bounded pre-update inspect context expires.
			<-r.Context().Done()
		case path == "/containers/app2/json":
			_, _ = fmt.Fprint(w, `{"Id":"2222222222220002","Name":"/app2","Image":"sha256:same","Config":{"Image":"redis:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`)
		case path == "/images/sha256:same/json" || path == "/images/redis:latest/json":
			_, _ = fmt.Fprint(w, `{"Id":"sha256:same"}`)
		case path == "/images/create":
			_, _ = fmt.Fprintln(w, `{"status":"pulled"}`)
		case strings.HasSuffix(path, "/rename") || strings.HasSuffix(path, "/update"):
			_, _ = fmt.Fprint(w, `{"Warnings":[]}`)
		case path == "/containers/create":
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"Id":"3333333333330003"}`)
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

	start := time.Now()
	res, err := dc.UpdateContainers(context.Background(), []string{"stalled", "app2"}, true)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("UpdateContainers() unexpected error = %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("UpdateContainers() took %v, expected bounded inspect timeout", elapsed)
	}
	if res.Failed != 1 || res.Succeeded != 1 || len(res.Results) != 2 {
		t.Fatalf("counts = (succeeded=%d, failed=%d, skipped=%d, len=%d), want (1, 1, 0, 2); results=%+v",
			res.Succeeded, res.Failed, res.Skipped, len(res.Results), res.Results)
	}
	if res.Results[0].ContainerName != "stalled" || res.Results[0].Decision != "failed" {
		t.Fatalf("unexpected stalled result: %+v", res.Results[0])
	}
	if res.Results[1].ContainerName != "app2" || !res.Results[1].Recreated {
		t.Fatalf("expected app2 to be recreated after stalled timeout, got: %+v", res.Results[1])
	}
}

func TestUpdateContainersPreservesCaseSensitiveHexNamedContainer(t *testing.T) {
	var seenRefs []string
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(r.URL.Path, "/v1.56")
		switch {
		case path == "/_ping":
			w.Header().Set("API-Version", "1.56")
		case strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/json"):
			ref := strings.TrimSuffix(strings.TrimPrefix(path, "/containers/"), "/json")
			mu.Lock()
			seenRefs = append(seenRefs, ref)
			mu.Unlock()
			switch ref {
			case "app1":
				// app1 has lowercase short ID "abcdef123456" // pragma: allowlist secret
				_, _ = fmt.Fprint(w, `{"Id":"abcdef1234560000000000000000000000000000000000000000000000000001","Name":"/app1","Image":"sha256:same","Config":{"Image":"redis:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`) // pragma: allowlist secret
			case "ABCDEF123456": // pragma: allowlist secret
				// Distinct container literally named "ABCDEF123456" — case-sensitive! // pragma: allowlist secret
				_, _ = fmt.Fprint(w, `{"Id":"9999998888880000000000000000000000000000000000000000000000000002","Name":"/ABCDEF123456","Image":"sha256:same","Config":{"Image":"redis:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`) // pragma: allowlist secret
			default:
				w.WriteHeader(http.StatusNotFound)
				_, _ = fmt.Fprintf(w, `{"message":"No such container: %s"}`, ref)
			}
		case path == "/images/sha256:same/json" || path == "/images/redis:latest/json":
			_, _ = fmt.Fprint(w, `{"Id":"sha256:same"}`)
		case path == "/images/create":
			_, _ = fmt.Fprintln(w, `{"status":"pulled"}`)
		case strings.HasSuffix(path, "/rename") || strings.HasSuffix(path, "/update"):
			_, _ = fmt.Fprint(w, `{"Warnings":[]}`)
		case path == "/containers/create":
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"Id":"7777777777770000000000000000000000000000000000000000000000000009"}`)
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

	res, err := dc.UpdateContainers(context.Background(), []string{"app1", "ABCDEF123456"}, true) // pragma: allowlist secret
	if err != nil {
		t.Fatalf("UpdateContainers() error = %v", err)
	}
	if res.Succeeded != 2 || res.Failed != 0 || len(res.Results) != 2 {
		t.Fatalf("counts = (succeeded=%d, failed=%d, len=%d), want (2, 0, 2); results=%+v",
			res.Succeeded, res.Failed, len(res.Results), res.Results)
	}
	mu.Lock()
	gotRefs := slices.Clone(seenRefs)
	mu.Unlock()
	if !slices.Contains(gotRefs, "ABCDEF123456") { // pragma: allowlist secret
		t.Fatalf("expected verbatim 'ABCDEF123456' to be sent to Docker, saw %v", gotRefs) // pragma: allowlist secret
	}
	if slices.Contains(gotRefs, "abcdef123456") { // pragma: allowlist secret
		t.Fatalf("must not lowercase 'ABCDEF123456' to 'abcdef123456', saw %v", gotRefs) // pragma: allowlist secret
	}
}

func TestUpdateContainersReturnsPartialResultOnCancelAfterFirstContainer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(r.URL.Path, "/v1.56")
		switch {
		case path == "/_ping":
			w.Header().Set("API-Version", "1.56")
		case path == "/containers/app1/json":
			_, _ = fmt.Fprint(w, `{"Id":"1111111111110001","Name":"/app1","Image":"sha256:same","Config":{"Image":"redis:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`)
		case path == "/containers/app2/json":
			// Cancel context when the second container starts inspecting.
			cancel()
			w.WriteHeader(http.StatusRequestTimeout)
		case path == "/images/sha256:same/json" || path == "/images/redis:latest/json":
			_, _ = fmt.Fprint(w, `{"Id":"sha256:same"}`)
		case path == "/images/create":
			_, _ = fmt.Fprintln(w, `{"status":"pulled"}`)
		case strings.HasSuffix(path, "/rename") || strings.HasSuffix(path, "/update"):
			_, _ = fmt.Fprint(w, `{"Warnings":[]}`)
		case path == "/containers/create":
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"Id":"2222222222220002"}`)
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

	res, err := dc.UpdateContainers(ctx, []string{"app1", "app2", "app3"}, true)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("UpdateContainers() err = %v, want context.Canceled", err)
	}
	if res == nil || res.Succeeded != 1 || len(res.Results) != 1 || res.Results[0].ContainerName != "app1" {
		t.Fatalf("expected partial result with app1 succeeded, got %+v", res)
	}
}

func TestUpdateContainersEdgeCases(t *testing.T) {
	dc := NewDockerController()
	defer dc.Close() //nolint:errcheck

	// Invalid refs rejected before touching Docker.
	if _, err := dc.UpdateContainers(context.Background(), nil, false); err == nil {
		t.Fatal("expected validation error for nil refs")
	}

	// Missing hex ID records ContainerID on failure, and nil context defaults cleanly.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(r.URL.Path, "/v1.56")
		if path == "/_ping" {
			w.Header().Set("API-Version", "1.56")
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprint(w, `{"message":"No such container"}`)
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", srv.URL)

	//nolint:staticcheck // intentionally testing nil context handling
	res, err := dc.UpdateContainers(nil, []string{"deadbeef1234"}, false) // pragma: allowlist secret
	if err != nil {
		t.Fatalf("UpdateContainers(nil ctx) error = %v", err)
	}
	if res.Failed != 1 || len(res.Results) != 1 || res.Results[0].ContainerID != "deadbeef1234" { // pragma: allowlist secret
		t.Fatalf("unexpected failed hex ID result: %+v", res)
	}
}
