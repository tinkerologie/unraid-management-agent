package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestUpdateContainerRetainsAndRestoresOriginal(t *testing.T) {
	for _, tc := range []struct {
		name         string
		running      bool
		failure      string
		wantOriginal bool
		wantRetained bool
	}{
		{name: "running", running: true},
		{name: "stopped"},
		{name: "stop fails", running: true, failure: "stop", wantOriginal: true},
		{name: "rename fails", running: true, failure: "rename", wantOriginal: true},
		{name: "create fails", running: true, failure: "create", wantOriginal: true},
		{name: "create fails when stopped", failure: "create", wantOriginal: true},
		{name: "ambiguous create", running: true, failure: "ambiguous", wantOriginal: true},
		{name: "invalid replacement ID", running: true, failure: "invalid-id", wantOriginal: true},
		{name: "start fails", running: true, failure: "start", wantOriginal: true},
		{name: "unrelated name conflict", running: true, failure: "conflict", wantRetained: true},
		{name: "cleanup fails", running: true, failure: "cleanup", wantRetained: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := &updateTestEngine{originalName: "fixture", originalRunning: tc.running, failure: tc.failure}
			server := httptest.NewServer(engine)
			t.Cleanup(server.Close)
			t.Setenv("DOCKER_HOST", server.URL)
			controller := NewDockerController()
			result, err := controller.UpdateContainer("fixture", true)
			engine.mu.Lock()
			defer engine.mu.Unlock()
			switch {
			case tc.wantOriginal:
				if err == nil || !strings.Contains(err.Error(), "original restored") || engine.originalName != "fixture" ||
					engine.originalRunning != tc.running || engine.replacement || engine.originalRemoved {
					t.Fatalf("original was not restored: err=%v name=%q running=%v replacement=%v removed=%v",
						err, engine.originalName, engine.originalRunning, engine.replacement, engine.originalRemoved)
				}
			case tc.failure == "conflict":
				if err == nil || !strings.Contains(err.Error(), "retained") || !engine.replacement || engine.originalRemoved {
					t.Fatalf("name conflict harmed an unrelated container: err=%v replacement=%v removed=%v",
						err, engine.replacement, engine.originalRemoved)
				}
			default:
				if err != nil || result == nil || !result.Updated || !result.Recreated || !engine.replacement ||
					engine.replacementRunning != tc.running || engine.originalRemoved == tc.wantRetained {
					t.Fatalf("update result=%+v, err=%v, replacement=%v running=%v original removed=%v",
						result, err, engine.replacement, engine.replacementRunning, engine.originalRemoved)
				}
				if tc.wantRetained && !strings.Contains(result.Message, engine.originalName) {
					t.Fatalf("cleanup warning omits retained container %q: %s", engine.originalName, result.Message)
				}
				engine.assertCreateConfig(t)
			}
		})
	}
}

type updateTestEngine struct {
	mu                 sync.Mutex
	originalName       string
	originalRunning    bool
	restartPolicy      string
	originalRemoved    bool
	replacement        bool
	replacementRunning bool
	failure            string
	created            map[string]any
	caAppdata          string
	caNativeEdit       bool
	caPull             string
	caReplacementName  string
	caActions          []string
}

const (
	updateOriginalID    = "aaaaaaaaaaaa0001"
	updateReplacementID = "bbbbbbbbbbbb0002"
)

func (e *updateTestEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	path := strings.TrimPrefix(r.URL.Path, "/v1.56")
	switch {
	case path == "/_ping":
		w.Header().Set("API-Version", "1.56")
	case path == "/images/create":
		e.caPull = r.URL.Query().Get("fromImage") + ":" + r.URL.Query().Get("tag")
		if e.failure == "pull" {
			_, _ = fmt.Fprintln(w, `{"errorDetail":{"message":"registry pull failed"},"error":"registry pull failed"}`)
			return
		}
		_, _ = fmt.Fprintln(w, `{"status":"pulled"}`)
	case strings.HasPrefix(path, "/images/") && strings.HasSuffix(path, "/json"):
		_, _ = fmt.Fprint(w, `{"Id":"sha256:new"}`)
	case path == "/containers/create":
		e.caReplacementName = r.URL.Query().Get("name")
		e.caActions = append(e.caActions, "create replacement")
		e.create(w, r)
	case strings.HasSuffix(path, "/json"):
		e.inspect(w, strings.TrimSuffix(strings.TrimPrefix(path, "/containers/"), "/json"))
	case path == "/containers/"+updateOriginalID+"/update":
		var payload struct{ RestartPolicy container.RestartPolicy }
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			writeUpdateTestError(w, 400)
			return
		}
		if e.failure == "policy-disable" || (e.failure == "policy-restore" && payload.RestartPolicy.Name == container.RestartPolicyAlways) {
			writeUpdateTestError(w, 500)
			return
		}
		e.restartPolicy = string(payload.RestartPolicy.Name)
		_, _ = fmt.Fprint(w, `{"Warnings":[]}`)
	case path == "/containers/"+updateOriginalID+"/stop":
		e.caActions = append(e.caActions, "stop original")
		e.originalRunning = false
		if e.failure == "stop" {
			writeUpdateTestError(w, 500)
		}
	case path == "/containers/"+updateOriginalID+"/rename":
		name := r.URL.Query().Get("name")
		if name == "fixture" {
			e.caActions = append(e.caActions, "restore original")
		} else {
			e.caActions = append(e.caActions, "retain original")
		}
		if e.failure == "rename" || (name == "fixture" && (e.replacement || e.failure == "restore-name")) {
			writeUpdateTestError(w, 409)
			return
		}
		e.originalName = name
	case path == "/containers/"+updateOriginalID+"/restart":
		e.caActions = append(e.caActions, "restart original")
		e.originalRunning = true
	case path == "/containers/"+updateOriginalID+"/start":
		e.caActions = append(e.caActions, "start original")
		if e.failure == "restart" {
			writeUpdateTestError(w, 500)
			return
		}
		e.originalRunning = true
	case path == "/containers/"+updateReplacementID+"/start":
		e.caActions = append(e.caActions, "start replacement")
		if e.failure == "start" {
			writeUpdateTestError(w, 500)
			return
		}
		e.replacementRunning = true
	case r.Method == http.MethodDelete && path == "/containers/"+updateOriginalID:
		if r.URL.RawQuery != "" && e.caAppdata != "" {
			writeUpdateTestError(w, 400)
			return
		}
		e.caActions = append(e.caActions, "remove original")
		if e.failure == "cleanup" {
			writeUpdateTestError(w, 500)
			return
		}
		e.originalRemoved = true
	case r.Method == http.MethodDelete && path == "/containers/"+updateReplacementID:
		if r.URL.RawQuery != "force=1" && e.caAppdata != "" {
			writeUpdateTestError(w, 400)
			return
		}
		e.caActions = append(e.caActions, "force-remove replacement")
		e.replacement = false
	default:
		e.caActions = append(e.caActions, r.Method+" "+path)
		writeUpdateTestError(w, 404)
	}
}

func (e *updateTestEngine) create(w http.ResponseWriter, r *http.Request) {
	if err := json.NewDecoder(r.Body).Decode(&e.created); err != nil {
		writeUpdateTestError(w, 400)
		return
	}
	switch e.failure {
	case "invalid-id":
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprint(w, `{"Id":""}`)
	case "create", "restore-name", "restart", "missing-original", "inspect-partial", "policy-restore":
		writeUpdateTestError(w, 500)
	case "ambiguous", "conflict":
		e.replacement = true
		writeUpdateTestError(w, 409)
	default:
		e.replacement = true
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"Id":%q}`, updateReplacementID)
	}
}

func (e *updateTestEngine) inspect(w http.ResponseWriter, ref string) {
	if e.failure == "missing-original" && e.originalName != "fixture" && ref == updateOriginalID {
		writeUpdateTestError(w, 404)
		return
	}
	if e.failure == "incomplete" {
		_, _ = fmt.Fprint(w, `{"Id":"fixture"}`)
		return
	}
	if e.failure == "auto-remove" {
		_, _ = fmt.Fprintf(w, `{"Id":%q,"Name":"/fixture","Config":{"Image":"fixture"},"HostConfig":{"AutoRemove":true}}`, updateOriginalID)
		return
	}
	if !e.originalRemoved && (ref == updateOriginalID || ref == e.originalName) {
		if e.caAppdata != "" {
			_, _ = fmt.Fprint(w, e.caInspectResponse(e.originalName))
			return
		}
		_, _ = fmt.Fprintf(w, `{
			"Id":%q,"Name":%q,"Image":"sha256:old","Config":{"Image":"fixture:latest"},
			"State":{"Running":%t},"HostConfig":{"Memory":268435456,"MemorySwap":536870912,"NetworkMode":"static","RestartPolicy":{"Name":%q}},
			"Mounts":[{"Type":"volume","Name":"existing-data","Destination":"/data","RW":true}],
			"NetworkSettings":{"Networks":{
				"static":{"IPAMConfig":{"IPv4Address":"192.0.2.5","IPv6Address":"2001:db8::5"},"Aliases":["static-alias","aaaaaaaaaaaa"],"EndpointID":"old-static"},
				"dynamic":{"IPAddress":"198.51.100.2","Aliases":["dynamic-alias"],"MacAddress":"02:42:ac:11:00:09","EndpointID":"old-dynamic"}
			}}}`, updateOriginalID, "/"+e.originalName, e.originalRunning, e.restartPolicy)
		return
	}
	if e.originalName != "fixture" && e.failure == "inspect-partial" && ref == "fixture" {
		writeUpdateTestError(w, 500)
		return
	}
	if e.replacement && (ref == "fixture" || ref == updateReplacementID) {
		labels := any(nil)
		if e.failure != "conflict" {
			labels = e.created["Labels"]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id": updateReplacementID, "Config": map[string]any{"Labels": labels},
		})
		return
	}
	writeUpdateTestError(w, 404)
}

func writeUpdateTestError(w http.ResponseWriter, code int) {
	w.WriteHeader(code)
	_, _ = fmt.Fprint(w, `{"message":"fixture failure"}`)
}

func (e *updateTestEngine) assertCreateConfig(t *testing.T) {
	t.Helper()
	host, _ := e.created["HostConfig"].(map[string]any)
	if host["Memory"] != float64(268435456) || host["MemorySwap"] != float64(536870912) {
		t.Fatalf("memory limits were not preserved: %v", host)
	}
	mounts, _ := host["Mounts"].([]any)
	if len(mounts) != 1 {
		t.Fatalf("existing volume mount is missing: %v", mounts)
	}
	volume, _ := mounts[0].(map[string]any)
	if volume["Source"] != "existing-data" || volume["Target"] != "/data" {
		t.Fatalf("unexpected volume mount: %v", volume)
	}
	networking, _ := e.created["NetworkingConfig"].(map[string]any)
	endpoints, _ := networking["EndpointsConfig"].(map[string]any)
	static, _ := endpoints["static"].(map[string]any)
	dynamic, _ := endpoints["dynamic"].(map[string]any)
	ipam, _ := static["IPAMConfig"].(map[string]any)
	aliases, _ := static["Aliases"].([]any)
	if len(endpoints) != 2 || ipam["IPv4Address"] != "192.0.2.5" || ipam["IPv6Address"] != "2001:db8::5" ||
		len(aliases) != 1 || aliases[0] != "static-alias" || static["EndpointID"] != "" ||
		dynamic["IPAMConfig"] != nil || dynamic["IPAddress"] != "" || dynamic["EndpointID"] != "" || dynamic["MacAddress"] != "" {
		t.Fatalf("unexpected endpoint config: %v", endpoints)
	}
}

func TestUpdateContainerAbortsOnRegistryStreamError(t *testing.T) {
	engine := &updateTestEngine{originalName: "fixture", originalRunning: true, failure: "pull"}
	server := httptest.NewServer(engine)
	t.Cleanup(server.Close)
	t.Setenv("DOCKER_HOST", server.URL)

	_, err := NewDockerController().UpdateContainer("fixture", true)
	engine.mu.Lock()
	defer engine.mu.Unlock()
	if err == nil || !strings.Contains(err.Error(), "registry pull failed") || !engine.originalRunning ||
		engine.originalName != "fixture" || engine.originalRemoved || engine.created != nil {
		t.Fatalf("failed pull reached recreation: err=%v engine=%+v", err, engine)
	}
}

func TestDockerUpdatePreflightGuards(t *testing.T) {
	for _, tc := range []struct{ failure, ref, reason string }{
		{"invalid-ref", "../fixture", "invalid container reference"},
		{"incomplete", "fixture", "incomplete container configuration"},
		{"auto-remove", "fixture", "auto-remove container"},
		{"busy", "fixture", "already in progress"},
	} {
		t.Run(tc.failure, func(t *testing.T) {
			engine := &updateTestEngine{originalName: "fixture", originalRunning: true, failure: tc.failure}
			server := httptest.NewServer(engine)
			t.Cleanup(server.Close)
			t.Setenv("DOCKER_HOST", server.URL)
			if tc.failure == "busy" {
				release, err := reserveDockerUpdate(updateOriginalID, "fixture")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(release)
			}
			_, err := NewDockerController().UpdateContainer(tc.ref, true)
			engine.mu.Lock()
			defer engine.mu.Unlock()
			if err == nil || !strings.Contains(err.Error(), tc.reason) || !engine.originalRunning || engine.created != nil {
				t.Fatalf("preflight reached recreation or lost its reason: %v", err)
			}
		})
	}
}

func TestDockerUpdateReservationProtectsTheNameAndReleasesTheID(t *testing.T) {
	release, err := reserveDockerUpdate("original", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	if _, err := reserveDockerUpdate("replacement", "fixture"); err == nil {
		t.Fatal("reserved name was accepted with a different ID")
	}
	next, err := reserveDockerUpdate("replacement", "different")
	if err != nil {
		t.Fatal("name conflict leaked ID reservation:", err)
	}
	next()
}

func TestDockerUpdateReportsRecoveryFailures(t *testing.T) {
	for _, tc := range []struct{ fault, reason string }{
		{"restore-name", "restore original name"},
		{"restart", "restart original"},
		{"inspect-partial", "check for a partial replacement"},
		{"missing-original", "inspect original"},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			engine := &updateTestEngine{originalName: "fixture", originalRunning: true, failure: tc.fault}
			server := httptest.NewServer(engine)
			t.Cleanup(server.Close)
			t.Setenv("DOCKER_HOST", server.URL)
			_, err := NewDockerController().UpdateContainer("fixture", true)
			engine.mu.Lock()
			defer engine.mu.Unlock()
			if err == nil || !strings.Contains(err.Error(), tc.reason) || engine.originalRemoved {
				t.Fatalf("expected a recovery error retaining the original: %v", err)
			}
		})
	}
}

func TestDockerReplacementResolvesImplicitMountsWithoutMutatingInspect(t *testing.T) {
	host := &container.HostConfig{
		Binds: []string{"shared:/shared:ro", "/anonymous:rw,nocopy", "/read-only:ro", "/default"},
		Mounts: []mount.Mount{
			{Type: mount.TypeVolume, Target: "/options", VolumeOptions: &mount.VolumeOptions{Subpath: "fixture"}},
			{Type: mount.TypeVolume, Source: "named", Target: "/named"},
		},
	}
	got := dockerReplacementHostConfig(container.InspectResponse{
		HostConfig: host,
		Mounts: []container.MountPoint{
			{Type: mount.TypeBind, Source: "/tmp/fixture", Destination: "/bind"},
			{Type: mount.TypeVolume, Name: "shared", Destination: "/shared"},
			{Type: mount.TypeVolume, Name: "named", Destination: "/named"},
			{Type: mount.TypeVolume, Name: "assigned", Destination: "/options"},
			{Type: mount.TypeVolume, Name: "old-data", Destination: "/anonymous"},
			{Type: mount.TypeVolume, Name: "old-read", Destination: "/read-only"},
			{Type: mount.TypeVolume, Name: "old-default", Destination: "/default"},
		},
	})
	if !slices.Equal(got.Binds, []string{"shared:/shared:ro", "old-data:/anonymous:rw,nocopy", "old-read:/read-only:ro,nocopy", "old-default:/default:nocopy"}) ||
		len(got.Mounts) != 2 ||
		got.Mounts[0].Source != "assigned" || got.Mounts[0].VolumeOptions.Subpath != "fixture" || !got.Mounts[0].VolumeOptions.NoCopy ||
		got.Mounts[1].Source != "named" {
		t.Fatalf("unexpected replacement configuration: %+v, %+v", got.Binds, got.Mounts)
	}
	if host.Binds[1] != "/anonymous:rw,nocopy" || host.Mounts[0].Source != "" || host.Mounts[0].VolumeOptions.NoCopy {
		t.Fatal("replacement config changed the original inspect response")
	}
}

func TestDockerReplacementSkipsEmptyNetworkEndpoints(t *testing.T) {
	for _, settings := range []*container.NetworkSettings{nil, {Networks: map[string]*network.EndpointSettings{"removed": nil}}} {
		if got := dockerReplacementNetworks(settings, "fixture", nil); got != nil {
			t.Fatalf("unexpected network config %+v", got)
		}
	}
}

func TestFailedReplacementCannotRemoveOriginal(t *testing.T) {
	controller := NewDockerController()
	err := controller.removeFailedDockerReplacement(t.Context(), dockerReplacement{originalID: "fixture", replacementID: "fixture"})
	if err == nil || !strings.Contains(err.Error(), "distinct Docker ID") {
		t.Fatal("expected refusal to remove the original:", err)
	}
}

func TestDockerNetworkListingMembershipAndInspectFailures(t *testing.T) {
	for _, tc := range []string{"missing", "unavailable", "canceled"} {
		t.Run(tc, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch strings.TrimPrefix(r.URL.Path, "/v1.56") {
				case "/_ping":
					w.Header().Set("API-Version", "1.56")
				case "/networks":
					_, _ = fmt.Fprint(w, `[{"Id":"active","Name":"active"},{"Id":"removed","Name":"removed"}]`)
				case "/networks/active":
					_, _ = fmt.Fprint(w, `{"Id":"active","Containers":{"1":{"Name":"beta"},"2":{"Name":"alpha"},"3":{"Name":"beta"},"4":{"Name":""}}}`)
				case "/networks/removed":
					switch tc {
					case "missing":
						writeUpdateTestError(w, 404)
					case "canceled":
						cancel()
						<-r.Context().Done()
					default:
						writeUpdateTestError(w, 503)
					}
				default:
					t.Error("unexpected engine request", r.URL.Path)
					writeUpdateTestError(w, 404)
				}
			}))
			t.Cleanup(server.Close)
			t.Setenv("DOCKER_HOST", server.URL)
			got, err := NewDockerController().ListNetworks(ctx)
			switch tc {
			case "missing":
				if err != nil || len(got) != 1 || !slices.Equal(got[0].ContainerNames, []string{"alpha", "beta"}) {
					t.Fatalf("unexpected networks %+v: %v", got, err)
				}
			case "canceled":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("expected canceled inspect: %v", err)
				}
			default:
				if err != nil || len(got) != 2 || got[0].MembershipUnavailable ||
					!slices.Equal(got[0].ContainerNames, []string{"alpha", "beta"}) ||
					!got[1].MembershipUnavailable || got[1].ContainerNames == nil || len(got[1].ContainerNames) != 0 {
					t.Fatalf("unexpected partial inventory %+v: %v", got, err)
				}
			}
		})
	}
}

func TestDockerRetainedOriginalCannotAutomaticallyRestart(t *testing.T) {
	for _, tc := range []struct{ fault, wantPolicy, wantError string }{
		{"cleanup", "no", ""},
		{"start", "always", "original restored"},
		{"policy-disable", "always", "disable original restart policy"},
		{"policy-restore", "no", "restore original restart policy"},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			engine := &updateTestEngine{originalName: "fixture", originalRunning: true, failure: tc.fault, restartPolicy: "always"}
			server := httptest.NewServer(engine)
			t.Cleanup(server.Close)
			t.Setenv("DOCKER_HOST", server.URL)
			result, err := NewDockerController().UpdateContainer("fixture", true)
			engine.mu.Lock()
			defer engine.mu.Unlock()
			if engine.restartPolicy != tc.wantPolicy || engine.originalRemoved {
				t.Fatalf("unexpected retained container: policy=%q removed=%t", engine.restartPolicy, engine.originalRemoved)
			}
			if tc.wantError == "" {
				if err != nil || result == nil || !result.Updated || engine.originalRunning {
					t.Fatalf("original was not safely retained: %+v, %v", result, err)
				}
				host, _ := engine.created["HostConfig"].(map[string]any)
				restart, _ := host["RestartPolicy"].(map[string]any)
				if restart["Name"] != "always" {
					t.Fatalf("replacement lost configured policy: %+v", restart)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("expected %q, got %v", tc.wantError, err)
			}
			if tc.fault == "policy-restore" && !engine.originalRunning {
				t.Fatal("restart-policy error prevented restarting the original")
			}
			if tc.fault == "policy-disable" && (!engine.originalRunning || engine.created != nil) {
				t.Fatal("failed policy change allowed the update to interrupt the original")
			}
		})
	}
}

func TestUpdateContainerOptionsPullRecreateAndDryRun(t *testing.T) {
	const digestSame = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const digestNew = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	newEngine := func(remoteDigest string, remoteImageID string) (*httptest.Server, *int, *int) {
		var mu sync.Mutex
		pulls := 0
		creates := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			path := strings.TrimPrefix(r.URL.Path, "/v1.56")
			switch {
			case path == "/_ping":
				w.Header().Set("API-Version", "1.56")
			case path == "/containers/fixture/json" || path == "/containers/"+updateOriginalID+"/json":
				_, _ = fmt.Fprintf(w, `{"Id":%q,"Name":"/fixture","Image":"sha256:old","Config":{"Image":"fixture:latest"},"State":{"Running":true},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`, updateOriginalID)
			case path == "/images/sha256:old/json":
				_, _ = fmt.Fprintf(w, `{"Id":"sha256:old","Os":"linux","Architecture":"amd64","RepoDigests":["fixture@%s"]}`, digestSame)
			case path == "/images/fixture:latest/json":
				_, _ = fmt.Fprintf(w, `{"Id":%q,"Os":"linux","Architecture":"amd64","RepoDigests":["fixture@%s"]}`, remoteImageID, remoteDigest)
			case strings.HasPrefix(path, "/distribution/") && strings.HasSuffix(path, "/json"):
				_, _ = fmt.Fprintf(w, `{"Descriptor":{"digest":%q}}`, remoteDigest)
			case path == "/images/create":
				pulls++
				_, _ = fmt.Fprintln(w, `{"status":"pulled"}`)
			case path == "/containers/"+updateOriginalID+"/update":
				_, _ = fmt.Fprint(w, `{"Warnings":[]}`)
			case path == "/containers/"+updateOriginalID+"/stop" || path == "/containers/"+updateOriginalID+"/rename" || path == "/containers/"+updateReplacementID+"/start":
				// no-op success
			case path == "/containers/create":
				creates++
				w.WriteHeader(http.StatusCreated)
				_, _ = fmt.Fprintf(w, `{"Id":%q}`, updateReplacementID)
			case path == "/containers/"+updateReplacementID+"/json":
				_, _ = fmt.Fprintf(w, `{"Id":%q,"Image":%q}`, updateReplacementID, remoteImageID)
			case r.Method == http.MethodDelete && path == "/containers/"+updateOriginalID:
				// removed
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		return srv, &pulls, &creates
	}

	t.Run("pull=false and recreate=false skips everything", func(t *testing.T) {
		srv, pulls, creates := newEngine(digestSame, "sha256:old")
		defer srv.Close()
		t.Setenv("DOCKER_HOST", srv.URL)

		res, err := NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{
			Pull:     false,
			Recreate: false,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Pulled || res.Recreated || res.Updated || *pulls != 0 || *creates != 0 || res.Decision != "skipped" {
			t.Fatalf("unexpected result=%+v pulls=%d creates=%d", res, *pulls, *creates)
		}
	})

	t.Run("pull=false and recreate=true recreates without pulling", func(t *testing.T) {
		srv, pulls, creates := newEngine(digestSame, "sha256:old")
		defer srv.Close()
		t.Setenv("DOCKER_HOST", srv.URL)

		res, err := NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{
			Pull:     false,
			Recreate: true,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Pulled || !res.Recreated || res.Updated || *pulls != 0 || *creates != 1 || res.Decision != "recreated" {
			t.Fatalf("unexpected result=%+v pulls=%d creates=%d", res, *pulls, *creates)
		}
	})

	t.Run("pull=true and recreate=true recreates even when image unchanged", func(t *testing.T) {
		srv, pulls, creates := newEngine(digestSame, "sha256:old")
		defer srv.Close()
		t.Setenv("DOCKER_HOST", srv.URL)

		res, err := NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{
			Pull:     true,
			Recreate: true,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !res.Pulled || !res.Recreated || res.Updated || *pulls != 1 || *creates != 1 || res.Decision != "recreated" {
			t.Fatalf("unexpected result=%+v pulls=%d creates=%d", res, *pulls, *creates)
		}
	})

	t.Run("pull=false and recreate=true resolves moved local tag before stopping", func(t *testing.T) {
		var mu sync.Mutex
		inspectedID := "sha256:local-moved"
		creates := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			path := strings.TrimPrefix(r.URL.Path, "/v1.56")
			switch {
			case path == "/_ping":
				w.Header().Set("API-Version", "1.56")
			case path == "/containers/fixture/json" || path == "/containers/"+updateOriginalID+"/json":
				_, _ = fmt.Fprintf(w, `{"Id":%q,"Name":"/fixture","Image":"sha256:old","Config":{"Image":"fixture:latest"},"State":{"Running":true},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`, updateOriginalID)
			case path == "/images/sha256:old/json":
				_, _ = fmt.Fprintf(w, `{"Id":"sha256:old","Os":"linux","Architecture":"amd64","RepoDigests":["fixture@%s"]}`, digestSame)
			case path == "/images/fixture:latest/json":
				_, _ = fmt.Fprintf(w, `{"Id":%q,"Os":"linux","Architecture":"amd64","RepoDigests":["fixture@%s"]}`, inspectedID, digestNew)
			case path == "/containers/"+updateOriginalID+"/stop" || path == "/containers/"+updateOriginalID+"/rename" || path == "/containers/"+updateReplacementID+"/start":
				// ok
			case path == "/containers/create":
				creates++
				w.WriteHeader(http.StatusCreated)
				_, _ = fmt.Fprintf(w, `{"Id":%q}`, updateReplacementID)
			case path == "/containers/"+updateReplacementID+"/json":
				_, _ = fmt.Fprintf(w, `{"Id":%q,"Image":%q}`, updateReplacementID, inspectedID)
			case r.Method == http.MethodDelete && path == "/containers/"+updateOriginalID:
				// ok
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()
		t.Setenv("DOCKER_HOST", srv.URL)

		res, err := NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{
			Pull:     false,
			Recreate: true,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Pulled || !res.Recreated || !res.Updated || res.TargetImageID != "sha256:local-moved" || creates != 1 {
			t.Fatalf("unexpected moved-tag recreate result=%+v creates=%d", res, creates)
		}

		// Dry run with pull=false, recreate=true must also inspect the moved local tag and match expected_digest against it.
		dryRes, err := NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{
			Pull:           false,
			Recreate:       true,
			DryRun:         true,
			ExpectedDigest: digestNew,
		})
		if err != nil {
			t.Fatalf("unexpected dry_run error: %v", err)
		}
		if dryRes.Decision != "would_recreate" || dryRes.TargetImageID != "sha256:local-moved" || dryRes.ImageChanged == nil || !*dryRes.ImageChanged {
			t.Fatalf("dry_run did not inspect moved local tag: %+v", dryRes)
		}

		// If the moved local image has NO RepoDigests, it must NOT inherit the old image's digest.
		mu.Lock()
		inspectedID = "sha256:local-no-repodigests"
		mu.Unlock()
		srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			path := strings.TrimPrefix(r.URL.Path, "/v1.56")
			switch {
			case path == "/_ping":
				w.Header().Set("API-Version", "1.56")
			case path == "/containers/fixture/json" || path == "/containers/"+updateOriginalID+"/json":
				_, _ = fmt.Fprintf(w, `{"Id":%q,"Name":"/fixture","Image":"sha256:old","Config":{"Image":"fixture:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`, updateOriginalID)
			case path == "/images/sha256:old/json":
				_, _ = fmt.Fprintf(w, `{"Id":"sha256:old","Os":"linux","Architecture":"amd64","RepoDigests":["fixture@%s"]}`, digestSame)
			case path == "/images/fixture:latest/json":
				_, _ = fmt.Fprint(w, `{"Id":"sha256:local-no-repodigests","Os":"linux","Architecture":"amd64","RepoDigests":[]}`)
			case path == "/containers/"+updateOriginalID+"/rename":
				// ok
			case path == "/containers/create":
				w.WriteHeader(http.StatusCreated)
				_, _ = fmt.Fprintf(w, `{"Id":%q}`, updateReplacementID)
			case path == "/containers/"+updateReplacementID+"/json":
				_, _ = fmt.Fprintf(w, `{"Id":%q,"Image":"sha256:local-no-repodigests"}`, updateReplacementID)
			case r.Method == http.MethodDelete && path == "/containers/"+updateOriginalID:
				// ok
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv2.Close()
		t.Setenv("DOCKER_HOST", srv2.URL)

		resNoDigest, err := NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{
			Pull:     false,
			Recreate: true,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resNoDigest.ResolvedDigest != "" {
			t.Fatalf("expected empty ResolvedDigest when moved local image has no RepoDigests, got %q", resNoDigest.ResolvedDigest)
		}
	})

	t.Run("dry_run=true inspects registry without pulling or recreating", func(t *testing.T) {
		srv, pulls, creates := newEngine(digestNew, "sha256:old")
		defer srv.Close()
		t.Setenv("DOCKER_HOST", srv.URL)

		res, err := NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{
			Pull:   true,
			DryRun: true,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !res.DryRun || res.Pulled || res.Recreated || *pulls != 0 || *creates != 0 {
			t.Fatalf("dry run mutated state: res=%+v pulls=%d creates=%d", res, *pulls, *creates)
		}
		if res.ImageChanged != nil || res.Decision != "would_pull" {
			t.Fatalf("unexpected dry_run decision: %+v", res)
		}
	})

	t.Run("dry_run covers pull=false, up-to-date, mismatch, platform, and unavailable registry", func(t *testing.T) {
		srv, pulls, creates := newEngine(digestSame, "sha256:old")
		defer srv.Close()
		t.Setenv("DOCKER_HOST", srv.URL)

		// pull=false, recreate=false
		res, err := NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{
			Pull:   false,
			DryRun: true,
		})
		if err != nil || res.Decision != "would_skip" || res.ImageChanged == nil || *res.ImageChanged {
			t.Fatalf("unexpected pull=false skip dry_run: %+v, err=%v", res, err)
		}

		// pull=false, recreate=true
		res, err = NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{
			Pull:     false,
			Recreate: true,
			DryRun:   true,
		})
		if err != nil || res.Decision != "would_recreate" {
			t.Fatalf("unexpected pull=false recreate dry_run: %+v, err=%v", res, err)
		}

		// pull=false, expected_digest mismatch
		res, err = NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{
			Pull:           false,
			DryRun:         true,
			ExpectedDigest: digestNew,
		})
		if err != nil || res.Decision != "would_abort" {
			t.Fatalf("unexpected pull=false digest mismatch dry_run: %+v, err=%v", res, err)
		}

		// pull=true, digest unchanged, recreate=false -> would_skip
		res, err = NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{
			Pull:   true,
			DryRun: true,
		})
		if err != nil || res.Decision != "would_skip" || res.ImageChanged == nil || *res.ImageChanged {
			t.Fatalf("unexpected up-to-date dry_run: %+v, err=%v", res, err)
		}

		// pull=true, digest unchanged, recreate=true -> would_recreate
		res, err = NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{
			Pull:     true,
			Recreate: true,
			DryRun:   true,
		})
		if err != nil || res.Decision != "would_recreate" {
			t.Fatalf("unexpected recreate dry_run: %+v, err=%v", res, err)
		}

		// pull=true, expected_digest mismatch -> would_abort
		res, err = NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{
			Pull:           true,
			DryRun:         true,
			ExpectedDigest: digestNew,
		})
		if err != nil || res.Decision != "would_abort" {
			t.Fatalf("unexpected digest mismatch dry_run: %+v, err=%v", res, err)
		}

		// pull=false with expected_digest mismatch in real mode -> 409 conflict
		_, err = NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{
			Pull:           false,
			Recreate:       true,
			ExpectedDigest: digestNew,
		})
		if HTTPStatusCode(err) != http.StatusConflict {
			t.Fatalf("expected 409 on pull=false digest mismatch, got %v", err)
		}

		if *pulls != 0 || *creates != 0 {
			t.Fatalf("expected zero mutations, got pulls=%d creates=%d", *pulls, *creates)
		}
	})

	t.Run("dry_run handles DistributionInspect failure and platform checks", func(t *testing.T) {
		var mu sync.Mutex
		distStatus := http.StatusUnauthorized
		platforms := []map[string]string{{"os": "linux", "architecture": "arm64"}}
		hasLocalDigest := false

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			path := strings.TrimPrefix(r.URL.Path, "/v1.56")
			switch {
			case path == "/_ping":
				w.Header().Set("API-Version", "1.56")
			case path == "/containers/fixture/json":
				_, _ = fmt.Fprintf(w, `{"Id":%q,"Name":"/fixture","Image":"sha256:old","Config":{"Image":"fixture:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`, updateOriginalID)
			case path == "/images/sha256:old/json":
				if hasLocalDigest {
					_, _ = fmt.Fprintf(w, `{"Id":"sha256:old","Os":"linux","Architecture":"amd64","RepoDigests":["fixture@%s"]}`, digestSame)
				} else {
					_, _ = fmt.Fprint(w, `{"Id":"sha256:old","Os":"linux","Architecture":"amd64"}`)
				}
			case strings.HasPrefix(path, "/distribution/") && strings.HasSuffix(path, "/json"):
				if distStatus != http.StatusOK {
					w.WriteHeader(distStatus)
					_, _ = fmt.Fprint(w, `{"message":"unauthorized"}`)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Descriptor": map[string]any{"digest": digestSame},
					"Platforms":  platforms,
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()
		t.Setenv("DOCKER_HOST", srv.URL)

		// Dist fail without expected_digest and recreate=false -> unknown, ImageChanged=nil
		res, err := NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{Pull: true, DryRun: true})
		if err != nil || res.ImageChanged != nil || res.Decision != "unknown" {
			t.Fatalf("unexpected dist-fail dry_run: %+v, err=%v", res, err)
		}
		// Dist fail with recreate=true -> would_recreate
		res, err = NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{Pull: true, Recreate: true, DryRun: true})
		if err != nil || res.Decision != "would_recreate" {
			t.Fatalf("unexpected dist-fail recreate dry_run: %+v, err=%v", res, err)
		}
		// Dist fail with expected_digest -> error 502
		_, err = NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{Pull: true, DryRun: true, ExpectedDigest: digestSame})
		if HTTPStatusCode(err) != http.StatusBadGateway {
			t.Fatalf("expected 502 on dist fail with expected_digest, got %v", err)
		}
		// Dist succeeds, unsupported platform -> would_abort
		mu.Lock()
		distStatus = http.StatusOK
		mu.Unlock()
		res, err = NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{Pull: true, DryRun: true})
		if err != nil || res.Decision != "would_abort" {
			t.Fatalf("expected would_abort on unsupported platform, got %+v, err=%v", res, err)
		}
		// Dist succeeds, supported platform, no local repo digest -> unknown
		mu.Lock()
		platforms = []map[string]string{{"os": "linux", "architecture": "amd64"}}
		mu.Unlock()
		res, err = NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{Pull: true, DryRun: true})
		if err != nil || res.Decision != "unknown" || res.ImageChanged != nil {
			t.Fatalf("expected unknown when local repo digest absent, got %+v, err=%v", res, err)
		}
		_ = hasLocalDigest
	})
}

func TestUpdateContainerExpectedDigestVerification(t *testing.T) {
	const expectedDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	const otherDigest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"

	type engineState struct {
		mu              sync.Mutex
		registryDigest  string
		platforms       []map[string]string
		replacementImg  string
		currentName     string
		currentRunning  bool
		pullQuery       string
		taggedSource    string
		taggedTarget    string
		createdConfig   map[string]any
		stoppedOriginal bool
		startedRepl     bool
		restoredOrig    bool
	}

	startEngine := func(st *engineState) *httptest.Server {
		if st.currentName == "" {
			st.currentName = "fixture"
			st.currentRunning = true
		}
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			st.mu.Lock()
			defer st.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			path := strings.TrimPrefix(r.URL.Path, "/v1.56")
			switch {
			case path == "/_ping":
				w.Header().Set("API-Version", "1.56")
			case path == "/containers/"+st.currentName+"/json" || path == "/containers/"+updateOriginalID+"/json":
				_, _ = fmt.Fprintf(w, `{"Id":%q,"Name":%q,"Image":"sha256:old","Config":{"Image":"ghcr.io/org/app:latest"},"State":{"Running":%t},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`,
					updateOriginalID, "/"+st.currentName, st.currentRunning)
			case path == "/images/sha256:old/json":
				_, _ = fmt.Fprint(w, `{"Id":"sha256:old","Os":"linux","Architecture":"amd64","RepoDigests":["ghcr.io/org/app@sha256:0000000000000000000000000000000000000000000000000000000000000000"]}`)
			case strings.HasPrefix(path, "/distribution/") && strings.HasSuffix(path, "/json"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Descriptor": map[string]any{"digest": st.registryDigest},
					"Platforms":  st.platforms,
				})
			case path == "/images/create":
				st.pullQuery = r.URL.Query().Get("fromImage") + "|" + r.URL.Query().Get("tag")
				// Simulate moving tag changing on registry after preflight!
				st.registryDigest = otherDigest
				_, _ = fmt.Fprintln(w, `{"status":"pulled"}`)
			case path == "/images/ghcr.io/org/app@"+expectedDigest+"/json":
				_, _ = fmt.Fprintf(w, `{"Id":"sha256:verified-new","Os":"linux","Architecture":"amd64","RepoDigests":["ghcr.io/org/app@%s"]}`, expectedDigest)
			case strings.HasSuffix(path, "/tag"):
				st.taggedSource = strings.TrimSuffix(strings.TrimPrefix(path, "/images/"), "/tag")
				st.taggedTarget = r.URL.Query().Get("repo") + ":" + r.URL.Query().Get("tag")
				w.WriteHeader(http.StatusCreated)
			case path == "/containers/"+updateOriginalID+"/stop":
				st.stoppedOriginal = true
				st.currentRunning = false
			case path == "/containers/"+updateOriginalID+"/rename":
				st.currentName = r.URL.Query().Get("name")
				if st.currentName == "fixture" {
					st.restoredOrig = true
				}
			case path == "/containers/"+updateOriginalID+"/start":
				st.currentRunning = true
				st.restoredOrig = true
			case path == "/containers/create":
				_ = json.NewDecoder(r.Body).Decode(&st.createdConfig)
				w.WriteHeader(http.StatusCreated)
				_, _ = fmt.Fprintf(w, `{"Id":%q}`, updateReplacementID)
			case path == "/containers/"+updateReplacementID+"/json":
				img := st.replacementImg
				if img == "" {
					img = "sha256:verified-new"
				}
				_, _ = fmt.Fprintf(w, `{"Id":%q,"Image":%q,"Config":{"Labels":%s}}`, updateReplacementID, img, mustMarshalJSON(st.createdConfig["Labels"]))
			case path == "/containers/"+updateReplacementID+"/start":
				st.startedRepl = true
			case r.Method == http.MethodDelete && (path == "/containers/"+updateOriginalID || path == "/containers/"+updateReplacementID):
				// ok
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
	}

	t.Run("pulls immutable digest, preserves Config.Image, and verifies replacement before start", func(t *testing.T) {
		st := &engineState{
			registryDigest: expectedDigest,
			platforms:      []map[string]string{{"os": "linux", "architecture": "amd64"}},
		}
		srv := startEngine(st)
		defer srv.Close()
		t.Setenv("DOCKER_HOST", srv.URL)

		res, err := NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{
			Pull:           true,
			ExpectedDigest: "sha256:" + strings.ToUpper(strings.TrimPrefix(expectedDigest, "sha256:")),
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !res.Updated || !res.Recreated || res.ResolvedDigest != expectedDigest {
			t.Fatalf("unexpected result: %+v", res)
		}
		if st.pullQuery != "ghcr.io/org/app|"+expectedDigest {
			t.Fatalf("expected immutable digest pull, got %q", st.pullQuery)
		}
		if st.taggedSource != "sha256:verified-new" || st.taggedTarget != "ghcr.io/org/app:latest" {
			t.Fatalf("unexpected retag: source=%q target=%q", st.taggedSource, st.taggedTarget)
		}
		if st.createdConfig["Image"] != "ghcr.io/org/app:latest" || !st.startedRepl {
			t.Fatalf("Config.Image not preserved or replacement not started: %+v", st.createdConfig)
		}
	})

	t.Run("digest mismatch aborts before stopping container", func(t *testing.T) {
		st := &engineState{registryDigest: otherDigest}
		srv := startEngine(st)
		defer srv.Close()
		t.Setenv("DOCKER_HOST", srv.URL)

		_, err := NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{
			Pull:           true,
			ExpectedDigest: expectedDigest,
		})
		if HTTPStatusCode(err) != http.StatusConflict || st.stoppedOriginal || st.pullQuery != "" {
			t.Fatalf("expected 409 preflight abort without mutation: err=%v stopped=%v pull=%q", err, st.stoppedOriginal, st.pullQuery)
		}
	})

	t.Run("unsupported platform aborts before stopping container", func(t *testing.T) {
		st := &engineState{
			registryDigest: expectedDigest,
			platforms:      []map[string]string{{"os": "linux", "architecture": "arm64"}},
		}
		srv := startEngine(st)
		defer srv.Close()
		t.Setenv("DOCKER_HOST", srv.URL)

		_, err := NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{
			Pull:           true,
			ExpectedDigest: expectedDigest,
		})
		if HTTPStatusCode(err) != http.StatusBadRequest || st.stoppedOriginal || st.pullQuery != "" {
			t.Fatalf("expected 400 platform abort without mutation: err=%v stopped=%v pull=%q", err, st.stoppedOriginal, st.pullQuery)
		}
	})

	t.Run("invalid expected_digest rejected cleanly", func(t *testing.T) {
		_, err := NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{
			Pull:           true,
			ExpectedDigest: "not-a-digest",
		})
		if HTTPStatusCode(err) != http.StatusBadRequest {
			t.Fatalf("expected 400 validation error, got %v", err)
		}
	})

	t.Run("wrong replacement image triggers rollback before start", func(t *testing.T) {
		st := &engineState{
			registryDigest: expectedDigest,
			platforms:      []map[string]string{{"os": "linux", "architecture": "amd64"}},
			replacementImg: "sha256:wrong-image",
		}
		srv := startEngine(st)
		defer srv.Close()
		t.Setenv("DOCKER_HOST", srv.URL)

		_, err := NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{
			Pull:           true,
			ExpectedDigest: expectedDigest,
		})
		if err == nil || st.startedRepl || !st.restoredOrig || !strings.Contains(err.Error(), "original restored") {
			t.Fatalf("expected rollback before start: err=%v startedRepl=%v restoredOrig=%v", err, st.startedRepl, st.restoredOrig)
		}
	})

	t.Run("expected_digest matching local image skips recreate when recreate=false", func(t *testing.T) {
		st := &engineState{
			registryDigest: expectedDigest,
			platforms:      []map[string]string{{"os": "linux", "architecture": "amd64"}},
		}
		// Override pulled image ID to match original ("sha256:old") by pointing handler below:
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			path := strings.TrimPrefix(r.URL.Path, "/v1.56")
			switch {
			case path == "/_ping":
				w.Header().Set("API-Version", "1.56")
			case path == "/containers/fixture/json":
				_, _ = fmt.Fprintf(w, `{"Id":%q,"Name":"/fixture","Image":"sha256:old","Config":{"Image":"ghcr.io/org/app:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`, updateOriginalID)
			case path == "/images/sha256:old/json" || path == "/images/ghcr.io/org/app@"+expectedDigest+"/json":
				_, _ = fmt.Fprintf(w, `{"Id":"sha256:old","Os":"linux","Architecture":"amd64","RepoDigests":["ghcr.io/org/app@%s"]}`, expectedDigest)
			case strings.HasPrefix(path, "/distribution/") && strings.HasSuffix(path, "/json"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Descriptor": map[string]any{"digest": expectedDigest},
					"Platforms":  st.platforms,
				})
			case path == "/images/create":
				_, _ = fmt.Fprintln(w, `{"status":"pulled"}`)
			case strings.HasSuffix(path, "/tag"):
				w.WriteHeader(http.StatusCreated)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()
		t.Setenv("DOCKER_HOST", srv.URL)

		res, err := NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{
			Pull:           true,
			Recreate:       false,
			ExpectedDigest: expectedDigest,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !res.Pulled || res.Recreated || res.Updated || res.Decision != "up_to_date" {
			t.Fatalf("expected up_to_date when already at expected digest, got %+v", res)
		}
	})

	t.Run("skips ImageTag when Config.Image already names a digest", func(t *testing.T) {
		tagCalled := false
		pinnedRef := "ghcr.io/org/app@" + expectedDigest
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			path := strings.TrimPrefix(r.URL.Path, "/v1.56")
			switch {
			case path == "/_ping":
				w.Header().Set("API-Version", "1.56")
			case path == "/containers/fixture/json":
				_, _ = fmt.Fprintf(w, `{"Id":%q,"Name":"/fixture","Image":"sha256:old","Config":{"Image":%q},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`, updateOriginalID, pinnedRef)
			case path == "/images/sha256:old/json":
				_, _ = fmt.Fprint(w, `{"Id":"sha256:old","Os":"linux","Architecture":"amd64","RepoDigests":[]}`)
			case strings.HasPrefix(path, "/distribution/") && strings.HasSuffix(path, "/json"):
				_, _ = fmt.Fprintf(w, `{"Descriptor":{"digest":%q}}`, expectedDigest)
			case path == "/images/create":
				_, _ = fmt.Fprintln(w, `{"status":"pulled"}`)
			case path == "/images/"+pinnedRef+"/json":
				_, _ = fmt.Fprintf(w, `{"Id":"sha256:verified-new","Os":"linux","Architecture":"amd64","RepoDigests":[%q]}`, pinnedRef)
			case strings.HasSuffix(path, "/tag"):
				tagCalled = true
				w.WriteHeader(http.StatusBadRequest)
			case path == "/containers/"+updateOriginalID+"/rename":
				// ok
			case path == "/containers/create":
				w.WriteHeader(http.StatusCreated)
				_, _ = fmt.Fprintf(w, `{"Id":%q}`, updateReplacementID)
			case path == "/containers/"+updateReplacementID+"/json":
				_, _ = fmt.Fprintf(w, `{"Id":%q,"Image":"sha256:verified-new"}`, updateReplacementID)
			case r.Method == http.MethodDelete && path == "/containers/"+updateOriginalID:
				// ok
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()
		t.Setenv("DOCKER_HOST", srv.URL)

		res, err := NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{
			Pull:           true,
			ExpectedDigest: expectedDigest,
		})
		if err != nil {
			t.Fatalf("unexpected error with digest-pinned Config.Image: %v", err)
		}
		if tagCalled || !res.Updated || !res.Recreated {
			t.Fatalf("unexpected result tagCalled=%v res=%+v", tagCalled, res)
		}
	})

	t.Run("expected_digest verifies pulled repo digest, platform, tag, and init errors", func(t *testing.T) {
		// Invalid DOCKER_HOST exercises initClient failure path.
		t.Setenv("DOCKER_HOST", "://bad-host")
		if _, err := NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{Pull: true}); HTTPStatusCode(err) != http.StatusInternalServerError {
			t.Fatalf("expected 500 on initClient failure, got %v", err)
		}

		// Helper assertions on platform/digest utilities.
		if !imageMatchesPlatform(clientImageInspect("linux", "arm64", "v8"), ocispecPlatform("linux", "arm64", "v8")) {
			t.Fatal("expected matching platform with variant")
		}
		if imageMatchesPlatform(clientImageInspect("linux", "arm64", "v7"), ocispecPlatform("linux", "arm64", "v8")) {
			t.Fatal("expected mismatched variant")
		}
		if got := extractDigestForImage([]string{"other/img@" + expectedDigest}, "ghcr.io/org/app:latest"); got != expectedDigest {
			t.Fatalf("extractDigestForImage fallback = %q", got)
		}
		if got := repoWithoutTagOrDigest("localhost:5000/ns/app:v1@sha256:abc"); got != "localhost:5000/ns/app" {
			t.Fatalf("repoWithoutTagOrDigest = %q", got)
		}
		if formatPlatform(ocispecPlatform("linux", "arm", "v7")) != "linux/arm/v7" {
			t.Fatal("unexpected formatPlatform")
		}

		// Mode-driven failure cases in expected_digest pull/verify/tag pipeline.
		for _, tc := range []struct {
			mode     string
			wantCode int
		}{
			{"dist-fail", http.StatusBadGateway},
			{"pull-fail", http.StatusBadGateway},
			{"inspect-fail", http.StatusInternalServerError},
			{"digest-mismatch-local", http.StatusConflict},
			{"platform-mismatch-local", http.StatusBadRequest},
			{"tag-fail", http.StatusInternalServerError},
		} {
			t.Run(tc.mode, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					path := strings.TrimPrefix(r.URL.Path, "/v1.56")
					switch {
					case path == "/_ping":
						w.Header().Set("API-Version", "1.56")
					case path == "/containers/fixture/json":
						_, _ = fmt.Fprintf(w, `{"Id":%q,"Name":"/fixture","Image":"sha256:old","Config":{"Image":"ghcr.io/org/app:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`, updateOriginalID)
					case path == "/images/sha256:old/json":
						_, _ = fmt.Fprint(w, `{"Id":"sha256:old","Os":"linux","Architecture":"amd64"}`)
					case strings.HasPrefix(path, "/distribution/") && strings.HasSuffix(path, "/json"):
						if tc.mode == "dist-fail" {
							w.WriteHeader(http.StatusUnauthorized)
							_, _ = fmt.Fprint(w, `{"message":"unauthorized"}`)
							return
						}
						_, _ = fmt.Fprintf(w, `{"Descriptor":{"digest":%q}}`, expectedDigest)
					case path == "/images/create":
						if tc.mode == "pull-fail" {
							w.WriteHeader(http.StatusInternalServerError)
							_, _ = fmt.Fprint(w, `{"message":"pull error"}`)
							return
						}
						_, _ = fmt.Fprintln(w, `{"status":"pulled"}`)
					case path == "/images/ghcr.io/org/app@"+expectedDigest+"/json":
						switch tc.mode {
						case "inspect-fail":
							w.WriteHeader(http.StatusInternalServerError)
						case "digest-mismatch-local":
							_, _ = fmt.Fprintf(w, `{"Id":"sha256:v","Os":"linux","Architecture":"amd64","RepoDigests":["ghcr.io/org/app@%s"]}`, otherDigest)
						case "platform-mismatch-local":
							_, _ = fmt.Fprintf(w, `{"Id":"sha256:v","Os":"windows","Architecture":"amd64","RepoDigests":["ghcr.io/org/app@%s"]}`, expectedDigest)
						default:
							_, _ = fmt.Fprintf(w, `{"Id":"sha256:v","Os":"linux","Architecture":"amd64","RepoDigests":["ghcr.io/org/app@%s"]}`, expectedDigest)
						}
					case strings.HasSuffix(path, "/tag"):
						if tc.mode == "tag-fail" {
							w.WriteHeader(http.StatusInternalServerError)
							return
						}
						w.WriteHeader(http.StatusCreated)
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				}))
				t.Setenv("DOCKER_HOST", srv.URL)
				_, err := NewDockerController().UpdateContainerWithOptions(context.Background(), "fixture", DockerUpdateOptions{
					Pull:           true,
					ExpectedDigest: expectedDigest,
				})
				srv.Close()
				if HTTPStatusCode(err) != tc.wantCode {
					t.Fatalf("%s: status = %d, want %d (err=%v)", tc.mode, HTTPStatusCode(err), tc.wantCode, err)
				}
			})
		}
	})
}

func mustMarshalJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func clientImageInspect(osName, arch, variant string) client.ImageInspectResult {
	var r client.ImageInspectResult
	r.Os = osName
	r.Architecture = arch
	r.Variant = variant
	return r
}

func ocispecPlatform(osName, arch, variant string) ocispec.Platform {
	return ocispec.Platform{OS: osName, Architecture: arch, Variant: variant}
}

func TestPortConflictInspectWarningRateLimiting(t *testing.T) {
	clearPortConflictInspectWarn("test-cid")
	now := time.Now()
	if !shouldWarnPortConflictInspect("test-cid", "corrupt layer", now) {
		t.Fatal("expected first warning to fire")
	}
	if shouldWarnPortConflictInspect("test-cid", "corrupt layer", now.Add(time.Minute)) {
		t.Fatal("expected identical warning within interval to be suppressed")
	}
	if !shouldWarnPortConflictInspect("test-cid", "different error", now.Add(time.Minute)) {
		t.Fatal("expected different error message to warn")
	}
	if !shouldWarnPortConflictInspect("test-cid", "different error", now.Add(portConflictWarnInterval+time.Minute)) {
		t.Fatal("expected warning after interval elapsed")
	}
	clearPortConflictInspectWarn("test-cid")
	if !shouldWarnPortConflictInspect("test-cid", "different error", now.Add(portConflictWarnInterval+2*time.Minute)) {
		t.Fatal("expected warning after state cleared")
	}
}

func TestPortConflictsWithFakeEngine(t *testing.T) {
	clearPortConflictInspectWarn("bad111111111")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(r.URL.Path, "/v1.56")
		switch {
		case path == "/_ping":
			w.Header().Set("API-Version", "1.56")
		case path == "/containers/json":
			_, _ = fmt.Fprint(w, `[
				{"Id":"run111111111","Names":["/app1"]},
				{"Id":"run222222222","Names":["/app2"]},
				{"Id":"stop33333333","Names":["/stopped"]},
				{"Id":"bad111111111","Names":["/broken"]}
			]`)
		case path == "/containers/run111111111/json" || path == "/containers/run222222222/json":
			_, _ = fmt.Fprint(w, `{"Id":"run","State":{"Running":true},"HostConfig":{"PortBindings":{"8080/tcp":[{"HostPort":"8080"}]}}}`)
		case path == "/containers/stop33333333/json":
			_, _ = fmt.Fprint(w, `{"Id":"stop","State":{"Running":false},"HostConfig":{"PortBindings":{"8080/tcp":[{"HostPort":"8080"}]}}}`)
		case path == "/containers/bad111111111/json":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = fmt.Fprint(w, `{"message":"corrupt layer"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", srv.URL)

	conflicts, err := NewDockerController().PortConflicts()
	if err != nil {
		t.Fatalf("PortConflicts failed: %v", err)
	}
	if len(conflicts) != 1 || conflicts[0].HostPort != 8080 || len(conflicts[0].Containers) != 2 {
		t.Fatalf("unexpected conflicts: %+v", conflicts)
	}
	// Second run exercises suppressed duplicate warning path cleanly.
	if _, err := NewDockerController().PortConflicts(); err != nil {
		t.Fatalf("second PortConflicts failed: %v", err)
	}
	// Verify vanished container entries are pruned from warning map.
	_ = shouldWarnPortConflictInspect("vanished999999", "gone", time.Now())
	if _, err := NewDockerController().PortConflicts(); err != nil {
		t.Fatalf("third PortConflicts failed: %v", err)
	}
	portConflictWarnMu.Lock()
	_, stillPresent := portConflictWarnStates["vanished999999"]
	portConflictWarnMu.Unlock()
	if stillPresent {
		t.Fatal("expected vanished container ID to be pruned from portConflictWarnStates")
	}
	clearPortConflictInspectWarn("bad111111111")
}

func TestUpdateAllContainersMixedOutcomes(t *testing.T) {
	const dOld = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	const dNew = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

	var mu sync.Mutex
	pulled := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(r.URL.Path, "/v1.56")
		switch {
		case path == "/_ping":
			w.Header().Set("API-Version", "1.56")
		case path == "/containers/json":
			_, _ = fmt.Fprint(w, `[
				{"Id":"skip00000001","Names":["/skipme"],"Image":"skip:latest"},
				{"Id":"fail00000002","Names":["/failme"],"Image":"fail:latest"},
				{"Id":"good00000003","Names":["/goodme"],"Image":"good:latest"}
			]`)
		case path == "/containers/skip00000001/json":
			_, _ = fmt.Fprint(w, `{"Id":"skip00000001","Name":"/skipme","Image":"sha256:skip","Config":{"Image":"skip:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`)
		case path == "/containers/fail00000002/json":
			_, _ = fmt.Fprint(w, `{"Id":"fail00000002","Name":"/failme","Image":"sha256:fail","Config":{"Image":"fail:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`)
		case path == "/containers/good00000003/json":
			_, _ = fmt.Fprint(w, `{"Id":"good00000003","Name":"/goodme","Image":"sha256:good-old","Config":{"Image":"good:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`)
		case path == "/images/sha256:skip/json":
			_, _ = fmt.Fprintf(w, `{"Id":"sha256:skip","RepoDigests":["skip@%s"]}`, dOld)
		case path == "/images/sha256:fail/json" || path == "/images/sha256:good-old/json":
			_, _ = fmt.Fprintf(w, `{"Id":"sha256:good-old","RepoDigests":["good@%s"]}`, dOld)
		case path == "/distribution/skip:latest/json":
			_, _ = fmt.Fprintf(w, `{"Descriptor":{"digest":%q}}`, dOld)
		case path == "/distribution/fail:latest/json" || path == "/distribution/good:latest/json":
			_, _ = fmt.Fprintf(w, `{"Descriptor":{"digest":%q}}`, dNew)
		case path == "/images/create":
			if r.URL.Query().Get("fromImage") == "fail" {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = fmt.Fprint(w, `{"message":"pull failure"}`)
				return
			}
			pulled = true
			_, _ = fmt.Fprintln(w, `{"status":"pulled"}`)
		case path == "/images/good:latest/json":
			id := "sha256:good-old"
			if pulled {
				id = "sha256:good-new"
			}
			_, _ = fmt.Fprintf(w, `{"Id":%q,"RepoDigests":["good@%s"]}`, id, dNew)
		case path == "/containers/good00000003/rename":
			// ok
		case path == "/containers/create":
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"Id":"bbbbbbbbbbbb0002"}`)
		case r.Method == http.MethodDelete && path == "/containers/good00000003":
			// ok
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", srv.URL)

	res, err := NewDockerController().UpdateAllContainers()
	if err != nil {
		t.Fatalf("UpdateAllContainers failed: %v", err)
	}
	if res.Succeeded != 1 || res.Failed != 1 || res.Skipped != 1 {
		t.Fatalf("unexpected bulk result: %+v", res)
	}
}
