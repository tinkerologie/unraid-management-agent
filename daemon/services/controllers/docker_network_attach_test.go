package controllers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
)

type attachTestEngine struct {
	mu                sync.Mutex
	apiVersion        string
	versionStatus     int
	containerMissing  bool
	networkMissing    bool
	connectStatus     int
	connectCalls      int
	lastConnectBody   map[string]any
	dropExistingAfter bool
	changeStartedAt   bool
	overrideGwAfter   *int
	skipNewAfter      bool

	inspected container.InspectResponse
	netInfo   network.Inspect
}

func newAttachTestEngine() *attachTestEngine {
	return &attachTestEngine{
		apiVersion: "1.48",
		inspected: container.InspectResponse{
			ID:   "1111111111111111111111111111111111111111111111111111111111111111",
			Name: "/plex",
			State: &container.State{
				Running:   true,
				StartedAt: "2026-05-01T00:00:00Z",
			},
			NetworkSettings: &container.NetworkSettings{
				Networks: map[string]*network.EndpointSettings{
					"br0": {
						NetworkID: "net_br0_id_0000000000000000000000000000000000000000000000000000",
						IPAddress: netip.MustParseAddr("192.168.1.50"),
					},
				},
			},
		},
		netInfo: network.Inspect{
			Network: network.Network{
				ID:   "net_bridge_id_00000000000000000000000000000000000000000000000000",
				Name: "proxynet",
			},
		},
	}
}

func (e *attachTestEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if strings.HasSuffix(r.URL.Path, "/_ping") {
		_ = json.NewEncoder(w).Encode("OK")
		return
	}
	if strings.HasSuffix(r.URL.Path, "/version") {
		if e.versionStatus >= 400 {
			w.WriteHeader(e.versionStatus)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "version error"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ApiVersion": e.apiVersion})
		return
	}
	if strings.Contains(r.URL.Path, "/containers/") && strings.HasSuffix(r.URL.Path, "/json") {
		if e.containerMissing {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "No such container"})
			return
		}
		_ = json.NewEncoder(w).Encode(e.inspected)
		return
	}
	if strings.Contains(r.URL.Path, "/networks/") && strings.HasSuffix(r.URL.Path, "/connect") {
		e.connectCalls++
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &e.lastConnectBody)
		if e.connectStatus >= 400 {
			w.WriteHeader(e.connectStatus)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "connect rejected"})
			return
		}
		if e.changeStartedAt {
			e.inspected.State.StartedAt = "2026-05-01T00:00:05Z"
		}
		if e.dropExistingAfter {
			delete(e.inspected.NetworkSettings.Networks, "br0")
		}
		if !e.skipNewAfter {
			gw := 0
			if epCfg, ok := e.lastConnectBody["EndpointConfig"].(map[string]any); ok {
				if rawGw, ok := epCfg["GwPriority"].(float64); ok {
					gw = int(rawGw)
				}
			}
			if e.overrideGwAfter != nil {
				gw = *e.overrideGwAfter
			}
			e.inspected.NetworkSettings.Networks[e.netInfo.Name] = &network.EndpointSettings{
				NetworkID:         e.netInfo.ID,
				IPAddress:         netip.MustParseAddr("172.18.0.5"),
				GlobalIPv6Address: netip.MustParseAddr("fd00::5"),
				GwPriority:        gw,
			}
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	if strings.Contains(r.URL.Path, "/networks/") {
		if e.networkMissing {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "No such network"})
			return
		}
		_ = json.NewEncoder(w).Encode(e.netInfo)
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

func TestAPIVersionAtLeast(t *testing.T) {
	for _, tc := range []struct {
		ver  string
		want bool
		err  bool
	}{
		{"1.48", true, false},
		{"v1.49.1", true, false},
		{"2.0", true, false},
		{"1.47", false, false},
		{"", false, true},
		{"1", false, true},
		{"bad.ver", false, true},
	} {
		got, err := apiVersionAtLeast(tc.ver, 1, 48)
		if (err != nil) != tc.err || got != tc.want {
			t.Errorf("apiVersionAtLeast(%q) = (%v, %v), want (%v, err=%v)", tc.ver, got, err, tc.want, tc.err)
		}
	}
}

func TestAttachNetworkSuccessAndGuards(t *testing.T) {
	t.Run("success with gw_priority -1 on API 1.48", func(t *testing.T) {
		engine := newAttachTestEngine()
		srv := httptest.NewServer(engine)
		t.Cleanup(srv.Close)
		t.Setenv("DOCKER_HOST", srv.URL)

		gw := -1
		res, err := NewDockerController().AttachNetwork(context.Background(), "plex", "proxynet", &gw)
		if err != nil {
			t.Fatalf("AttachNetwork failed: %v", err)
		}
		if res.NetworkName != "proxynet" || res.GwPriority != -1 || res.IPAddress != "172.18.0.5" || !slices.Equal(res.PreservedNetworks, []string{"br0"}) {
			t.Fatalf("unexpected attach result: %+v", res)
		}
		if engine.connectCalls != 1 {
			t.Fatalf("connectCalls = %d, want 1", engine.connectCalls)
		}
	})

	t.Run("fail-closed when nonzero gw_priority on API 1.47", func(t *testing.T) {
		engine := newAttachTestEngine()
		engine.apiVersion = "1.47"
		srv := httptest.NewServer(engine)
		t.Cleanup(srv.Close)
		t.Setenv("DOCKER_HOST", srv.URL)

		gw := -1
		_, err := NewDockerController().AttachNetwork(context.Background(), "plex", "proxynet", &gw)
		if err == nil || HTTPStatusCode(err) != http.StatusBadRequest || engine.connectCalls != 0 {
			t.Fatalf("expected 400 fail-closed without connect call, got err=%v calls=%d", err, engine.connectCalls)
		}
	})

	t.Run("fail-closed when ServerVersion fails for nonzero gw_priority", func(t *testing.T) {
		engine := newAttachTestEngine()
		engine.versionStatus = http.StatusInternalServerError
		srv := httptest.NewServer(engine)
		t.Cleanup(srv.Close)
		t.Setenv("DOCKER_HOST", srv.URL)

		gw := 5
		_, err := NewDockerController().AttachNetwork(context.Background(), "plex", "proxynet", &gw)
		if err == nil || HTTPStatusCode(err) != http.StatusBadRequest || engine.connectCalls != 0 {
			t.Fatalf("expected 400 fail-closed on version error, got err=%v calls=%d", err, engine.connectCalls)
		}
	})

	t.Run("unset gw_priority works on older API 1.44", func(t *testing.T) {
		engine := newAttachTestEngine()
		engine.apiVersion = "1.44"
		srv := httptest.NewServer(engine)
		t.Cleanup(srv.Close)
		t.Setenv("DOCKER_HOST", srv.URL)

		res, err := NewDockerController().AttachNetwork(context.Background(), "plex", "proxynet", nil)
		if err != nil || res.NetworkName != "proxynet" {
			t.Fatalf("expected attach without gw_priority to succeed on 1.44, got res=%+v err=%v", res, err)
		}
	})

	t.Run("already attached fails with 409 without side effects", func(t *testing.T) {
		engine := newAttachTestEngine()
		srv := httptest.NewServer(engine)
		t.Cleanup(srv.Close)
		t.Setenv("DOCKER_HOST", srv.URL)

		engine.netInfo.Name = "br0"
		engine.netInfo.ID = engine.inspected.NetworkSettings.Networks["br0"].NetworkID
		_, err := NewDockerController().AttachNetwork(context.Background(), "plex", "br0", nil)
		if err == nil || HTTPStatusCode(err) != http.StatusConflict || engine.connectCalls != 0 {
			t.Fatalf("expected 409 conflict without connect, got err=%v calls=%d", err, engine.connectCalls)
		}
	})

	t.Run("missing container or network returns 404", func(t *testing.T) {
		engine := newAttachTestEngine()
		engine.containerMissing = true
		srv := httptest.NewServer(engine)
		t.Cleanup(srv.Close)
		t.Setenv("DOCKER_HOST", srv.URL)

		_, err := NewDockerController().AttachNetwork(context.Background(), "missing", "proxynet", nil)
		if err == nil || HTTPStatusCode(err) != http.StatusNotFound {
			t.Fatalf("expected 404 for missing container, got %v", err)
		}

		engine.containerMissing = false
		engine.networkMissing = true
		_, err = NewDockerController().AttachNetwork(context.Background(), "plex", "missing", nil)
		if err == nil || HTTPStatusCode(err) != http.StatusNotFound {
			t.Fatalf("expected 404 for missing network, got %v", err)
		}
	})

	t.Run("invalid references return 400", func(t *testing.T) {
		dc := NewDockerController()
		if _, err := dc.AttachNetwork(context.Background(), "../bad", "proxynet", nil); err == nil || HTTPStatusCode(err) != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid container ref, got %v", err)
		}
		if _, err := dc.AttachNetwork(context.Background(), "plex", "bad net", nil); err == nil || HTTPStatusCode(err) != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid network ref, got %v", err)
		}
	})

	t.Run("post-connect verification catches restart, dropped endpoint, missing new endpoint, or gw mismatch", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			setup func(*attachTestEngine)
			gw    *int
		}{
			{"restarted", func(e *attachTestEngine) { e.changeStartedAt = true }, nil},
			{"dropped existing", func(e *attachTestEngine) { e.dropExistingAfter = true }, nil},
			{"missing new endpoint", func(e *attachTestEngine) { e.skipNewAfter = true }, nil},
			{"gw mismatch", func(e *attachTestEngine) { v := 0; e.overrideGwAfter = &v }, new(-1)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				engine := newAttachTestEngine()
				tc.setup(engine)
				srv := httptest.NewServer(engine)
				t.Cleanup(srv.Close)
				t.Setenv("DOCKER_HOST", srv.URL)

				if _, err := NewDockerController().AttachNetwork(context.Background(), "plex", "proxynet", tc.gw); err == nil {
					t.Fatalf("expected verification error for %s", tc.name)
				}
			})
		}
	})
}
