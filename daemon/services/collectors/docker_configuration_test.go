package collectors

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

func TestDockerContainerInfoFromInspectBeforeCollection(t *testing.T) {
	var inspected container.InspectResponse
	err := json.Unmarshal([]byte(`{
		"Id":"0123456789abcdef","Name":"/fresh-install","RestartCount":2,
		"Config":{"Image":"example/app:1.2"},
		"State":{"Status":"running","StartedAt":"2026-01-01T00:00:00Z"},
		"HostConfig":{"NetworkMode":"bridge","Memory":268435456,
			"PortBindings":{"80/tcp":[{"HostPort":"8080"}]},
			"RestartPolicy":{"Name":"unless-stopped"}},
		"NetworkSettings":{
			"Ports":{"80/tcp":[{"HostIp":"0.0.0.0","HostPort":"8080"}],"53/udp":null},
			"Networks":{"bridge":{"IPAddress":"192.0.2.2","MacAddress":"02:42:00:00:00:02"}}
		},
		"Mounts":[{"Source":"/mnt/user/appdata/fresh-install","Destination":"/data","Mode":"rw"}]
	}`), &inspected)
	if err != nil {
		t.Fatal(err)
	}
	got := DockerContainerInfoFromInspect(inspected)
	if got.FullID != "0123456789abcdef" || got.ID != "0123456789ab" || got.Name != "fresh-install" ||
		got.Image != "example/app:1.2" || got.Version != "1.2" || got.State != "running" || got.Status != "running" ||
		got.UpdateStatus != dto.UpdateStatusUnknown || got.Timestamp.IsZero() {
		t.Fatalf("unexpected identity for the newly installed container: %+v", got)
	}
	if got.ConfiguredMemoryLimit == nil || *got.ConfiguredMemoryLimit != 268435456 ||
		got.RestartPolicy != "unless-stopped" || got.RestartCount != 2 || got.Uptime == "" ||
		got.NetworkMode != "bridge" || got.IPAddress != "192.0.2.2" || got.MACAddress != "02:42:00:00:00:02" ||
		!slices.Equal(got.PortMappings, []string{"8080:80/tcp"}) ||
		!slices.Equal(got.VolumeMappings, []dto.VolumeMapping{{HostPath: "/mnt/user/appdata/fresh-install", ContainerPath: "/data", Mode: "rw"}}) {
		t.Fatalf("unexpected configuration before collection: %+v", got)
	}
	if len(got.Ports) != 2 || !slices.Contains(got.Ports, dto.PortMapping{PrivatePort: 80, PublicPort: 8080, Type: "tcp"}) ||
		!slices.Contains(got.Ports, dto.PortMapping{PrivatePort: 53, Type: "udp"}) {
		t.Fatalf("unexpected exposed and bound ports: %+v", got.Ports)
	}
}

func TestDockerPublishesConfiguredMemoryForStoppedContainers(t *testing.T) {
	const list = `[
	  {"Id":"aaaaaaaaaaaa1","Names":["/capped"],"State":"exited"},
	  {"Id":"bbbbbbbbbbbb2","Names":["/unlimited"],"State":"running"},
	  {"Id":"cccccccccccc3","Names":["/unavailable"],"State":"exited"}
	]`
	var cappedInspections atomic.Int32
	hub := domain.NewEventBus(10)
	sub := hub.Sub(constants.TopicContainerListUpdate.Name)
	t.Cleanup(func() { hub.Unsub(sub) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("API-Version", "1.56")
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = fmt.Fprint(w, list)
		case strings.HasSuffix(r.URL.Path, "/aaaaaaaaaaaa1/json"):
			cappedInspections.Add(1)
			_, _ = fmt.Fprint(w, `{"HostConfig":{"Memory":268435456}}`)
		case strings.HasSuffix(r.URL.Path, "/bbbbbbbbbbbb2/json"):
			_, _ = fmt.Fprint(w, `{"HostConfig":{"Memory":0}}`)
		default:
			http.Error(w, "inspect unavailable", http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("DOCKER_HOST", server.URL)
	collector := NewDockerCollector(&domain.Context{Hub: hub}, nil)
	t.Cleanup(collector.Close)
	for range 2 {
		if err := collector.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		select {
		case event := <-sub:
			data, err := json.Marshal(event.([]*dto.ContainerInfo))
			if err != nil {
				t.Fatal(err)
			}
			var got []map[string]any
			if err := json.Unmarshal(data, &got); err != nil || len(got) != 3 {
				t.Fatalf("published %s, error %v", data, err)
			}
			if got[0]["configured_memory_limit_bytes"] != float64(268435456) || got[0]["memory_limit_bytes"] != float64(0) {
				t.Fatalf("stopped container limits = %v", got[0])
			}
			if got[1]["configured_memory_limit_bytes"] != float64(0) {
				t.Fatalf("unlimited container = %v", got[1])
			}
			if _, ok := got[2]["configured_memory_limit_bytes"]; ok {
				t.Fatalf("unavailable cap was published: %v", got[2])
			}
		case <-time.After(time.Second):
			t.Fatal("Docker refresh did not publish")
		}
	}
	if got := cappedInspections.Load(); got != 1 {
		t.Fatalf("stopped container was inspected %d times before expiry", got)
	}
}

func TestDockerPublishesSortedNetworksAndPrimaryAddress(t *testing.T) {
	const id = "11111111111111"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("API-Version", "1.56")
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = fmt.Fprint(w, `[{"Id":"`+id+`","Names":["/dual"],"State":"running"}]`)
		case strings.HasSuffix(r.URL.Path, "/"+id+"/json"):
			_, _ = fmt.Fprint(w, `{"HostConfig":{"NetworkMode":"net-z","PortBindings":{"80/tcp":[{"HostPort":"8080"}]}},
			  "Mounts":[{"Source":"/fixture","Destination":"/data","Mode":"ro"}],
			  "State":{"StartedAt":"2026-01-01T00:00:00Z","Pid":0},"NetworkSettings":{"Networks":{
			  "alpha":{"NetworkID":"net-a","IPAddress":"192.0.2.2","MacAddress":"02:42:00:00:00:02"},
			  "zulu":{"NetworkID":"net-z","IPAddress":"198.51.100.2","GlobalIPv6Address":"2001:db8::2","MacAddress":"02:42:00:00:00:03"}
			}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("DOCKER_HOST", server.URL)
	hub := domain.NewEventBus(10)
	sub := hub.Sub(constants.TopicContainerListUpdate.Name)
	t.Cleanup(func() { hub.Unsub(sub) })
	collector := NewDockerCollector(&domain.Context{Hub: hub}, nil)
	t.Cleanup(collector.Close)
	for range 4 {
		if err := collector.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		select {
		case event := <-sub:
			got := event.([]*dto.ContainerInfo)[0]
			data, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			want := `"networks":[{"network":"alpha","network_id":"net-a","ip_address":"192.0.2.2","mac_address":"02:42:00:00:00:02"},{"network":"zulu","network_id":"net-z","ip_address":"198.51.100.2","ipv6_address":"2001:db8::2","mac_address":"02:42:00:00:00:03"}]`
			if got.IPAddress != "198.51.100.2" || got.MACAddress != "02:42:00:00:00:03" || !strings.Contains(string(data), want) || len(got.PortMappings) != 1 || got.PortMappings[0] != "8080:80/tcp" ||
				len(got.VolumeMappings) != 1 || got.VolumeMappings[0].ContainerPath != "/data" || got.Uptime == "" {
				t.Fatalf("unexpected attachment data: %s", data)
			}
		case <-time.After(time.Second):
			t.Fatal("Docker refresh did not publish")
		}
	}
}

func TestDefaultDockerModePrefersBridgeAddress(t *testing.T) {
	ip, mac := selectLegacyEndpoint("default", []dto.ContainerNetworkAttachment{
		{Network: "alpha", IPAddress: "192.0.2.2", MACAddress: "02:42:00:00:00:02"},
		{Network: "bridge", IPAddress: "198.51.100.2", MACAddress: "02:42:00:00:00:03"},
	})
	if ip != "198.51.100.2" || mac != "02:42:00:00:00:03" {
		t.Fatalf("default mode selected %s / %s instead of bridge", ip, mac)
	}
}

func TestStoppedMemoryInspectionsBudgetAndCachePruning(t *testing.T) {
	var inspected []string
	requests := make(chan string, 32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/_ping") {
			w.Header().Set("API-Version", "1.56")
			return
		}
		requests <- r.URL.Path
		_, _ = fmt.Fprint(w, `{"HostConfig":{"Memory":268435456}}`)
	}))
	t.Cleanup(server.Close)
	t.Setenv("DOCKER_HOST", server.URL)
	collector := NewDockerCollector(&domain.Context{}, nil)
	t.Cleanup(collector.Close)
	if err := collector.initClient(); err != nil {
		t.Fatal(err)
	}
	items := make([]container.Summary, stoppedMemoryInspectBudget+2)
	for index := range items {
		items[index] = container.Summary{ID: fmt.Sprintf("fixture-%02d", index), State: "exited"}
	}
	collector.memoryCaps[items[0].ID] = dockerMemoryCap{lastAttempt: time.Now()}
	collector.inspectStoppedMemoryCaps(t.Context(), items)
	for len(requests) > 0 {
		inspected = append(inspected, <-requests)
	}
	if len(inspected) != stoppedMemoryInspectBudget || strings.Contains(strings.Join(inspected, " "), items[0].ID) {
		t.Fatalf("inspection budget or retry order incorrect: %v", inspected)
	}
	collector.inspectStoppedMemoryCaps(t.Context(), items)
	if len(requests) != 2 {
		t.Fatalf("expected only the two uninspected containers, got %d", len(requests))
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	collector.inspectStoppedMemoryCaps(ctx, []container.Summary{{ID: "canceled", State: "exited"}})
	if len(requests) != 2 {
		t.Fatal("canceled collection inspected an additional container")
	}
	collector.publishConfiguredMemoryCaps(map[string]*dto.ContainerInfo{items[0].ID: {}})
	if len(collector.memoryCaps) != 1 {
		t.Fatalf("removed containers remained in cache: %v", collector.memoryCaps)
	}
}

func TestDockerNetworkAttachmentsFallBackToAvailableMAC(t *testing.T) {
	if got := buildNetworkAttachments(nil); got != nil {
		t.Fatalf("empty endpoints returned %+v", got)
	}
	got := buildNetworkAttachments(map[string]*network.EndpointSettings{"gone": nil})
	if len(got) != 0 {
		t.Fatalf("removed endpoint was published: %+v", got)
	}
	const mac = "02:42:00:00:00:02"
	_, gotMAC := selectLegacyEndpoint("unavailable", []dto.ContainerNetworkAttachment{{Network: "alpha", MACAddress: mac}})
	if gotMAC != mac {
		t.Fatalf("MAC fallback returned %q", gotMAC)
	}
}

func TestDockerContainerInfoComposeAndGwPriority(t *testing.T) {
	inspected := container.InspectResponse{
		ID:   "0123456789abcdef0123456789abcdef", // pragma: allowlist secret
		Name: "/media-plex",
		State: &container.State{
			Status: "exited",
		},
		Config: &container.Config{
			Image: "plexinc/pms-docker:latest",
			Labels: map[string]string{
				"com.docker.compose.project":              "media",
				"com.docker.compose.service":              "plex",
				"com.docker.compose.project.working_dir":  "/stacks/media",
				"com.docker.compose.project.config_files": "/stacks/media/compose.yaml",
			},
		},
		NetworkSettings: &container.NetworkSettings{
			Networks: map[string]*network.EndpointSettings{
				"proxynet": {NetworkID: "net1", GwPriority: -1},
			},
		},
	}

	got := DockerContainerInfoFromInspect(inspected)
	if got.ComposeProject != "media" || got.ComposeService != "plex" || got.ComposeWorkingDir != "/stacks/media" || !slices.Equal(got.ComposeConfigFiles, []string{"/stacks/media/compose.yaml"}) {
		t.Fatalf("expected Compose metadata on ContainerInfo, got %+v", got)
	}
	if len(got.Networks) != 1 || got.Networks[0].GwPriority != -1 {
		t.Fatalf("expected GwPriority=-1 on network attachment, got %+v", got.Networks)
	}
}
