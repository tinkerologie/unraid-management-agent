package collectors

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

func TestDockerContainerInfoFromInspectDetectsTailscaleEnabled(t *testing.T) {
	tests := []struct {
		name   string
		labels map[string]string
		env    []string
		want   bool
	}{
		{
			name:   "hostname label",
			labels: map[string]string{"net.unraid.docker.tailscale.hostname": "plex"},
			want:   true,
		},
		{
			name:   "webui label",
			labels: map[string]string{"net.unraid.docker.tailscale.webui": "https://[hostname][magicdns]"},
			want:   true,
		},
		{
			name: "state dir env",
			env:  []string{"TZ=UTC", "TAILSCALE_STATE_DIR=/config/.tailscale_state"},
			want: true,
		},
		{
			name:   "empty labels and empty state dir",
			labels: map[string]string{"net.unraid.docker.tailscale.hostname": "  ", "net.unraid.docker.tailscale.webui": ""},
			env:    []string{"TAILSCALE_STATE_DIR=", "TAILSCALE_STATE_DIR=   ", "OTHER_TAILSCALE_STATE_DIR=/tmp"},
			want:   false,
		},
		{
			name:   "plain container",
			labels: map[string]string{"net.unraid.docker.managed": "dockerman"},
			env:    []string{"PUID=99"},
			want:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inspected := container.InspectResponse{
				ID:    "0123456789abcdef0123456789abcdef", // pragma: allowlist secret
				Name:  "/sample",
				State: &container.State{Status: "exited"},
				Config: &container.Config{
					Image:  "example/app:1.0",
					Labels: tt.labels,
					Env:    tt.env,
				},
			}
			got := DockerContainerInfoFromInspect(inspected)
			if got.TailscaleEnabled != tt.want {
				t.Fatalf("TailscaleEnabled = %t, want %t", got.TailscaleEnabled, tt.want)
			}
			if got.Tailscale != nil {
				t.Fatalf("inspect-only path must not populate live Tailscale status, got %+v", got.Tailscale)
			}
		})
	}
}

func TestParseTailscaleStatusFullPayload(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	expiry := now.Add(15*24*time.Hour + 12*time.Hour)
	raw := `{
		"Version": "1.80.3-t12345",
		"BackendState": "Running",
		"MagicDNSSuffix": "tail12345.ts.net",
		"TailscaleIPs": ["100.64.0.10", "fd7a:115c:a1e0::10"],
		"Self": {
			"Online": true,
			"HostName": "plex",
			"DNSName": "plex.tail12345.ts.net.",
			"Relay": "nyc",
			"TailscaleIPs": ["100.64.0.10", "fd7a:115c:a1e0::10"],
			"PrimaryRoutes": ["192.168.1.0/24"],
			"ExitNodeOption": true,
			"KeyExpiry": "` + expiry.Format(time.RFC3339) + `"
		},
		"ExitNodeStatus": {
			"ID": "nEXIT123",
			"Online": true,
			"TailscaleIPs": ["100.64.0.1/32", "fd7a:115c:a1e0::1/128"]
		}
	}`
	labels := map[string]string{
		"net.unraid.docker.tailscale.hostname": "plex",
		"net.unraid.docker.tailscale.webui":    "https://[hostname][magicdns]:8443/web",
	}

	got, err := parseTailscaleStatus([]byte(raw), labels, now)
	if err != nil {
		t.Fatalf("parseTailscaleStatus() error = %v", err)
	}
	if !got.Online || got.Version != "1.80.3-t12345" || got.Hostname != "plex" ||
		got.DNSName != "plex.tail12345.ts.net" || got.Relay != "nyc" ||
		!slices.Equal(got.TailscaleIPs, []string{"100.64.0.10", "fd7a:115c:a1e0::10"}) ||
		!slices.Equal(got.PrimaryRoutes, []string{"192.168.1.0/24"}) ||
		!got.IsExitNode || got.BackendState != "Running" || got.NeedsAuth ||
		got.WebUIURL != "https://plex.tail12345.ts.net:8443/web" {
		t.Fatalf("unexpected parsed status: %+v", got)
	}
	if got.ExitNodeStatus == nil || got.ExitNodeStatus.ID != "nEXIT123" || !got.ExitNodeStatus.Online ||
		!slices.Equal(got.ExitNodeStatus.TailscaleIPs, []string{"100.64.0.1/32", "fd7a:115c:a1e0::1/128"}) {
		t.Fatalf("unexpected ExitNodeStatus: %+v", got.ExitNodeStatus)
	}
	if got.KeyExpiry == nil || !got.KeyExpiry.Equal(expiry) || got.KeyExpiryDays == nil || *got.KeyExpiryDays != 15 || got.KeyExpired {
		t.Fatalf("unexpected key expiry: expiry=%v days=%v expired=%t", got.KeyExpiry, got.KeyExpiryDays, got.KeyExpired)
	}
}

func TestParseTailscaleStatusRedactsAuthURLAndSetsNeedsAuth(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	const secretAuthURL = "https://login.tailscale.com/a/very-secret-login-token-987654" // pragma: allowlist secret

	tests := []struct {
		name      string
		raw       string
		wantAuth  bool
		wantOn    bool
		wantState string
	}{
		{
			name:      "AuthURL present with NeedsLogin",
			raw:       `{"BackendState":"NeedsLogin","AuthURL":"` + secretAuthURL + `","Self":{"Online":false,"HostName":"app"}}`,
			wantAuth:  true,
			wantOn:    false,
			wantState: "NeedsLogin",
		},
		{
			name:      "NeedsLogin without AuthURL",
			raw:       `{"BackendState":"NeedsLogin","Self":{"Online":false}}`,
			wantAuth:  true,
			wantOn:    false,
			wantState: "NeedsLogin",
		},
		{
			name:      "AuthURL present with Starting state",
			raw:       `{"BackendState":"Starting","AuthURL":"` + secretAuthURL + `","Self":{"Online":false}}`,
			wantAuth:  true,
			wantOn:    false,
			wantState: "Starting",
		},
		{
			name:      "NeedsMachineAuth",
			raw:       `{"BackendState":"NeedsMachineAuth","Self":{"Online":false}}`,
			wantAuth:  true,
			wantOn:    false,
			wantState: "NeedsMachineAuth",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseTailscaleStatus([]byte(tt.raw), nil, now)
			if err != nil {
				t.Fatalf("parseTailscaleStatus() error = %v", err)
			}
			if got.NeedsAuth != tt.wantAuth || got.Online != tt.wantOn || got.BackendState != tt.wantState {
				t.Fatalf("got needs_auth=%t online=%t state=%q, want (%t, %t, %q)",
					got.NeedsAuth, got.Online, got.BackendState, tt.wantAuth, tt.wantOn, tt.wantState)
			}
			wire, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			text := string(wire)
			for _, forbidden := range []string{"auth_url", "AuthURL", "very-secret-login-token", "login.tailscale.com", "relay_name", "latest_version"} {
				if strings.Contains(text, forbidden) {
					t.Fatalf("serialized telemetry leaked forbidden substring %q: %s", forbidden, text)
				}
			}
		})
	}
}

func TestParseTailscaleStatusKeyExpiryEdgeCases(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	t.Run("no key expiry", func(t *testing.T) {
		got, err := parseTailscaleStatus([]byte(`{"BackendState":"Running","Self":{"Online":true}}`), nil, now)
		if err != nil {
			t.Fatal(err)
		}
		if got.KeyExpiry != nil || got.KeyExpiryDays != nil || got.KeyExpired {
			t.Fatalf("expected nil expiry metadata, got %+v", got)
		}
	})

	t.Run("zero timestamp key expiry", func(t *testing.T) {
		got, err := parseTailscaleStatus([]byte(`{"BackendState":"Running","Self":{"Online":true,"KeyExpiry":"0001-01-01T00:00:00Z"}}`), nil, now)
		if err != nil {
			t.Fatal(err)
		}
		if got.KeyExpiry != nil || got.KeyExpiryDays != nil || got.KeyExpired {
			t.Fatalf("expected zero timestamp to be treated as no expiry, got %+v", got)
		}
	})

	t.Run("expires within 24 hours", func(t *testing.T) {
		exp := now.Add(6 * time.Hour).Format(time.RFC3339)
		got, err := parseTailscaleStatus([]byte(`{"BackendState":"Running","Self":{"Online":true,"KeyExpiry":"`+exp+`"}}`), nil, now)
		if err != nil {
			t.Fatal(err)
		}
		if got.KeyExpiry == nil || got.KeyExpiryDays == nil || *got.KeyExpiryDays != 0 || got.KeyExpired {
			t.Fatalf("expected 0 days remaining and not expired, got expiry=%v days=%v expired=%t",
				got.KeyExpiry, got.KeyExpiryDays, got.KeyExpired)
		}
		wire, _ := json.Marshal(got)
		if !strings.Contains(string(wire), `"key_expiry_days":0`) {
			t.Fatalf("expected explicit key_expiry_days:0 in JSON, got %s", wire)
		}
	})

	t.Run("already expired", func(t *testing.T) {
		exp := now.Add(-48 * time.Hour).Format(time.RFC3339)
		got, err := parseTailscaleStatus([]byte(`{"BackendState":"Running","Self":{"Online":true,"KeyExpiry":"`+exp+`"}}`), nil, now)
		if err != nil {
			t.Fatal(err)
		}
		if got.KeyExpiry == nil || got.KeyExpiryDays == nil || *got.KeyExpiryDays != 0 || !got.KeyExpired {
			t.Fatalf("expected expired key with 0 days remaining, got expiry=%v days=%v expired=%t",
				got.KeyExpiry, got.KeyExpiryDays, got.KeyExpired)
		}
	})

	t.Run("expired flag true without timestamp", func(t *testing.T) {
		got, err := parseTailscaleStatus([]byte(`{"BackendState":"Running","Self":{"Online":false,"Expired":true}}`), nil, now)
		if err != nil {
			t.Fatal(err)
		}
		if !got.KeyExpired {
			t.Fatalf("expected KeyExpired=true when Self.Expired is true")
		}
	})
}

func TestResolveTailscaleWebUIURLValidation(t *testing.T) {
	tests := []struct {
		name      string
		label     string
		dnsName   string
		hostname  string
		magicDNS  string
		wantValid string
	}{
		{"https direct", "https://plex.tail12345.ts.net:8443/web", "", "", "", "https://plex.tail12345.ts.net:8443/web"},
		{"http direct", "http://100.64.0.10:32400", "", "", "", "http://100.64.0.10:32400"},
		{"ipv6 literal", "https://[fd7a:115c:a1e0::10]:8443/app", "", "", "", "https://[fd7a:115c:a1e0::10]:8443/app"},
		{"expand via dnsName", "https://[hostname][magicdns]/ui", "vikunja.tail12345.ts.net", "vikunja", "tail12345.ts.net", "https://vikunja.tail12345.ts.net/ui"},
		{"expand via hostname and magicDNS", "https://[hostname][magicdns]:8443", "", "vikunja", "tail12345.ts.net", "https://vikunja.tail12345.ts.net:8443"},
		{"unresolved placeholder rejected", "https://[hostname][magicdns]", "", "", "", ""},
		{"embedded user pass rejected", "https://admin:secret@plex.tail12345.ts.net", "", "", "", ""}, // pragma: allowlist secret
		{"embedded user only rejected", "https://token@plex.tail12345.ts.net", "", "", "", ""},
		{"empty userinfo rejected", "https://@plex.tail12345.ts.net", "", "", "", ""},
		{"javascript scheme rejected", "javascript:alert(1)", "", "", "", ""},
		{"ftp scheme rejected", "ftp://plex.tail12345.ts.net", "", "", "", ""},
		{"file scheme rejected", "file:///etc/passwd", "", "", "", ""},
		{"scheme relative rejected", "//plex.tail12345.ts.net", "", "", "", ""},
		{"empty host rejected", "https:///path", "", "", "", ""},
		{"whitespace rejected", "https://plex.tail12345.ts.net/my app", "", "", "", ""},
		{"control char rejected", "https://plex.tail12345.ts.net/\n", "", "", "", ""},
		{"empty label", "", "plex.tail12345.ts.net", "plex", "tail12345.ts.net", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := resolveTailscaleWebUIURL(tt.label, tt.dnsName, tt.hostname, tt.magicDNS)
			if got != tt.wantValid {
				t.Fatalf("resolveTailscaleWebUIURL(%q) = %q, want %q", tt.label, got, tt.wantValid)
			}
		})
	}
}

func TestParseTailscaleStatusInvalidJSON(t *testing.T) {
	now := time.Now().UTC()
	for _, input := range []string{"", "   ", "not-json", "{truncated"} {
		if _, err := parseTailscaleStatus([]byte(input), nil, now); err == nil {
			t.Fatalf("expected error for invalid JSON %q", input)
		}
	}
}

func writeMultiplexedFrame(w io.Writer, stream stdcopy.StdType, payload []byte) {
	if len(payload) == 0 {
		return
	}
	var hdr [8]byte
	hdr[0] = byte(stream)
	binary.BigEndian.PutUint32(hdr[4:], uint32(len(payload)))
	_, _ = w.Write(hdr[:])
	_, _ = w.Write(payload)
}

func writeHijackedMultiplexed(w http.ResponseWriter, r *http.Request, stdout, stderr string) {
	if r != nil && r.Body != nil {
		_, _ = io.Copy(io.Discard, r.Body)
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}
	conn, buf, err := hj.Hijack()
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: tcp\r\nContent-Type: application/vnd.docker.raw-stream\r\n\r\n")
	writeMultiplexedFrame(buf, stdcopy.Stderr, []byte(stderr))
	writeMultiplexedFrame(buf, stdcopy.Stdout, []byte(stdout))
	_ = buf.Flush()
}

func TestDockerCollectorProbesOnlyRunningTailscaleContainers(t *testing.T) {
	const (
		tsLabelRunning = "111111111111aaaa"
		tsEnvRunning   = "222222222222bbbb"
		tsLabelStopped = "333333333333cccc"
		tsEnvStopped   = "444444444444dddd"
		plainRunning   = "555555555555eeee"
	)

	var (
		mu         sync.Mutex
		execCalled []string
		execByID   = make(map[string]string)
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("API-Version", "1.56")
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[
				{"Id":"`+tsLabelRunning+`","Names":["/plex"],"State":"running","Labels":{"net.unraid.docker.tailscale.hostname":"plex","net.unraid.docker.tailscale.webui":"https://[hostname][magicdns]"}},
				{"Id":"`+tsEnvRunning+`","Names":["/env-ts"],"State":"running","Labels":{}},
				{"Id":"`+tsLabelStopped+`","Names":["/stopped-label"],"State":"exited","Labels":{"net.unraid.docker.tailscale.hostname":"stopped-ts"}},
				{"Id":"`+tsEnvStopped+`","Names":["/stopped-env"],"State":"exited","Labels":{}},
				{"Id":"`+plainRunning+`","Names":["/nginx"],"State":"running","Labels":{"net.unraid.docker.managed":"dockerman"}}
			]`)
		case strings.HasSuffix(r.URL.Path, "/"+tsLabelRunning+"/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"Id":"`+tsLabelRunning+`","Config":{"Labels":{"net.unraid.docker.tailscale.hostname":"plex","net.unraid.docker.tailscale.webui":"https://[hostname][magicdns]"}},"HostConfig":{"Memory":0},"State":{"Status":"running"}}`)
		case strings.HasSuffix(r.URL.Path, "/"+tsEnvRunning+"/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"Id":"`+tsEnvRunning+`","Config":{"Env":["TAILSCALE_STATE_DIR=/config/.tailscale_state"]},"HostConfig":{"Memory":0},"State":{"Status":"running"}}`)
		case strings.HasSuffix(r.URL.Path, "/"+tsLabelStopped+"/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"Id":"`+tsLabelStopped+`","Config":{"Labels":{"net.unraid.docker.tailscale.hostname":"stopped-ts"}},"HostConfig":{"Memory":0},"State":{"Status":"exited"}}`)
		case strings.HasSuffix(r.URL.Path, "/"+tsEnvStopped+"/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"Id":"`+tsEnvStopped+`","Config":{"Env":["TAILSCALE_STATE_DIR=/state"]},"HostConfig":{"Memory":0},"State":{"Status":"exited"}}`)
		case strings.HasSuffix(r.URL.Path, "/"+plainRunning+"/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"Id":"`+plainRunning+`","Config":{"Labels":{"net.unraid.docker.managed":"dockerman"},"Env":["PUID=99"]},"HostConfig":{"Memory":0},"State":{"Status":"running"}}`)
		case strings.HasSuffix(r.URL.Path, "/exec"):
			var req struct {
				Cmd          []string `json:"Cmd"`
				AttachStdout bool     `json:"AttachStdout"`
				AttachStderr bool     `json:"AttachStderr"`
				Tty          bool     `json:"Tty"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if !slices.Equal(req.Cmd, []string{"tailscale", "status", "--json"}) || !req.AttachStdout || !req.AttachStderr || req.Tty {
				http.Error(w, "unexpected exec request", http.StatusBadRequest)
				return
			}
			parts := strings.Split(r.URL.Path, "/")
			cid := parts[len(parts)-2]
			execID := "exec-" + cid
			mu.Lock()
			execCalled = append(execCalled, cid)
			execByID[execID] = cid
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"Id":%q}`, execID)
		case strings.Contains(r.URL.Path, "/exec/") && strings.HasSuffix(r.URL.Path, "/start"):
			parts := strings.Split(r.URL.Path, "/")
			execID := parts[len(parts)-2]
			mu.Lock()
			cid := execByID[execID]
			mu.Unlock()
			if cid == tsLabelRunning {
				writeHijackedMultiplexed(w, r,
					`{"Version":"1.80.3","BackendState":"Running","Self":{"Online":true,"HostName":"plex","DNSName":"plex.tail12345.ts.net.","Relay":"nyc","TailscaleIPs":["100.64.0.10"]}}`,
					"warning: noisy stderr must not break JSON parsing\n",
				)
				return
			}
			writeHijackedMultiplexed(w, r,
				`{"Version":"1.80.3","BackendState":"Running","Self":{"Online":true,"HostName":"env-ts","DNSName":"env-ts.tail12345.ts.net.","Relay":"lhr","TailscaleIPs":["100.64.0.20"]}}`,
				"",
			)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("DOCKER_HOST", strings.Replace(server.URL, "http://", "tcp://", 1))

	hub := domain.NewEventBus(10)
	sub := hub.Sub(constants.TopicContainerListUpdate.Name)
	t.Cleanup(func() { hub.Unsub(sub) })

	collector := NewDockerCollector(&domain.Context{Hub: hub}, nil)
	t.Cleanup(collector.Close)

	if err := collector.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}

	var published []*dto.ContainerInfo
	select {
	case ev := <-sub:
		published = ev.([]*dto.ContainerInfo)
	case <-time.After(2 * time.Second):
		t.Fatal("Docker refresh did not publish")
	}

	byID := make(map[string]*dto.ContainerInfo, len(published))
	for _, c := range published {
		byID[c.FullID] = c
	}

	// 1. Running label-based Tailscale container
	c1 := byID[tsLabelRunning]
	if !c1.TailscaleEnabled || c1.Tailscale == nil || !c1.Tailscale.Online ||
		c1.Tailscale.DNSName != "plex.tail12345.ts.net" || c1.Tailscale.WebUIURL != "https://plex.tail12345.ts.net" {
		t.Fatalf("unexpected running label Tailscale container: enabled=%t ts=%+v", c1.TailscaleEnabled, c1.Tailscale)
	}
	// 2. Running env-based Tailscale container
	c2 := byID[tsEnvRunning]
	if !c2.TailscaleEnabled || c2.Tailscale == nil || !c2.Tailscale.Online || c2.Tailscale.Relay != "lhr" {
		t.Fatalf("unexpected running env Tailscale container: enabled=%t ts=%+v", c2.TailscaleEnabled, c2.Tailscale)
	}
	// 3. Stopped label-based Tailscale container
	c3 := byID[tsLabelStopped]
	if !c3.TailscaleEnabled || c3.Tailscale != nil {
		t.Fatalf("stopped label Tailscale container must report enabled without exec status: enabled=%t ts=%+v", c3.TailscaleEnabled, c3.Tailscale)
	}
	// 4. Stopped env-based Tailscale container
	c4 := byID[tsEnvStopped]
	if !c4.TailscaleEnabled || c4.Tailscale != nil {
		t.Fatalf("stopped env Tailscale container must report enabled without exec status: enabled=%t ts=%+v", c4.TailscaleEnabled, c4.Tailscale)
	}
	// 5. Running plain container
	c5 := byID[plainRunning]
	if c5.TailscaleEnabled || c5.Tailscale != nil {
		t.Fatalf("plain container must not have Tailscale data: enabled=%t ts=%+v", c5.TailscaleEnabled, c5.Tailscale)
	}

	mu.Lock()
	gotExec := append([]string(nil), execCalled...)
	mu.Unlock()
	slices.Sort(gotExec)
	wantExec := []string{tsLabelRunning, tsEnvRunning}
	if !slices.Equal(gotExec, wantExec) {
		t.Fatalf("exec called on %v, want only %v", gotExec, wantExec)
	}
}

func TestTailscaleProberCacheAndPruning(t *testing.T) {
	current := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var calls atomic.Int32

	prober := newTailscaleProber()
	prober.now = func() time.Time { return current }
	prober.execFn = func(_ context.Context, _ *client.Client, containerID string) ([]byte, error) {
		n := calls.Add(1)
		return fmt.Appendf(nil, `{"Version":"1.80.%d","BackendState":"Running","Self":{"Online":true,"HostName":%q,"DNSName":"app.tail12345.ts.net.","TailscaleIPs":["100.64.0.10"]}}`, n, containerID), nil
	}

	// First probe populates cache.
	c1 := &dto.ContainerInfo{FullID: "aaaa1111", ID: "aaaa1111", TailscaleEnabled: true}
	if err := prober.probeAll(t.Context(), nil, []tailscaleProbeTarget{{cont: c1}}); err != nil {
		t.Fatalf("probeAll() error = %v", err)
	}
	if calls.Load() != 1 || c1.Tailscale == nil || c1.Tailscale.Version != "1.80.1" {
		t.Fatalf("first probe unexpected: calls=%d ts=%+v", calls.Load(), c1.Tailscale)
	}
	// Mutating returned slice must not corrupt cached entry.
	c1.Tailscale.TailscaleIPs[0] = "mutated"

	// Within 60s TTL: cache hit, no new exec.
	current = current.Add(59 * time.Second)
	c2 := &dto.ContainerInfo{FullID: "aaaa1111", ID: "aaaa1111", TailscaleEnabled: true}
	if err := prober.probeAll(t.Context(), nil, []tailscaleProbeTarget{{cont: c2}}); err != nil {
		t.Fatalf("probeAll() error = %v", err)
	}
	if calls.Load() != 1 || c2.Tailscale == nil || c2.Tailscale.Version != "1.80.1" || c2.Tailscale.TailscaleIPs[0] != "100.64.0.10" {
		t.Fatalf("cache hit unexpected: calls=%d ts=%+v", calls.Load(), c2.Tailscale)
	}

	// At 60s TTL boundary: cache expires, re-probes.
	current = current.Add(1 * time.Second)
	c3 := &dto.ContainerInfo{FullID: "aaaa1111", ID: "aaaa1111", TailscaleEnabled: true}
	if err := prober.probeAll(t.Context(), nil, []tailscaleProbeTarget{{cont: c3}}); err != nil {
		t.Fatalf("probeAll() error = %v", err)
	}
	if calls.Load() != 2 || c3.Tailscale == nil || c3.Tailscale.Version != "1.80.2" {
		t.Fatalf("expired cache re-probe unexpected: calls=%d ts=%+v", calls.Load(), c3.Tailscale)
	}

	// Container removed/stopped: pruned from cache.
	if err := prober.probeAll(t.Context(), nil, nil); err != nil {
		t.Fatalf("probeAll(nil) error = %v", err)
	}
	prober.mu.Lock()
	cacheLen := len(prober.cache)
	prober.mu.Unlock()
	if cacheLen != 0 {
		t.Fatalf("expected removed container to be pruned from cache, got %d entries", cacheLen)
	}
}

func TestTailscaleProberFailuresNotCached(t *testing.T) {
	var attempt atomic.Int32
	prober := newTailscaleProber()
	prober.execFn = func(_ context.Context, _ *client.Client, _ string) ([]byte, error) {
		switch attempt.Add(1) {
		case 1:
			return nil, errors.New("tailscale binary not found")
		case 2:
			return []byte("{malformed json"), nil
		default:
			return []byte(`{"Version":"1.80.3","BackendState":"Running","Self":{"Online":true,"HostName":"recovered"}}`), nil
		}
	}

	// Attempt 1: exec error -> Online: false, not cached.
	c1 := &dto.ContainerInfo{FullID: "retry111", ID: "retry111", TailscaleEnabled: true}
	if err := prober.probeAll(t.Context(), nil, []tailscaleProbeTarget{{cont: c1}}); err != nil {
		t.Fatal(err)
	}
	if c1.Tailscale == nil || c1.Tailscale.Online {
		t.Fatalf("expected offline status on exec error, got %+v", c1.Tailscale)
	}

	// Attempt 2: malformed JSON -> Online: false, not cached.
	c2 := &dto.ContainerInfo{FullID: "retry111", ID: "retry111", TailscaleEnabled: true}
	if err := prober.probeAll(t.Context(), nil, []tailscaleProbeTarget{{cont: c2}}); err != nil {
		t.Fatal(err)
	}
	if c2.Tailscale == nil || c2.Tailscale.Online {
		t.Fatalf("expected offline status on malformed JSON, got %+v", c2.Tailscale)
	}

	// Attempt 3: succeeds on next cycle because failures were not cached.
	c3 := &dto.ContainerInfo{FullID: "retry111", ID: "retry111", TailscaleEnabled: true}
	if err := prober.probeAll(t.Context(), nil, []tailscaleProbeTarget{{cont: c3}}); err != nil {
		t.Fatal(err)
	}
	if c3.Tailscale == nil || !c3.Tailscale.Online || c3.Tailscale.Hostname != "recovered" {
		t.Fatalf("expected clean recovery on next cycle, got %+v", c3.Tailscale)
	}
}

func TestTailscaleProberBoundedConcurrency(t *testing.T) {
	const total = 12
	var (
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
	)

	prober := newTailscaleProber()
	prober.execFn = func(_ context.Context, _ *client.Client, containerID string) ([]byte, error) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		inFlight.Add(-1)
		return fmt.Appendf(nil, `{"Version":"1.80.3","BackendState":"Running","Self":{"Online":true,"HostName":%q}}`, containerID), nil
	}

	targets := make([]tailscaleProbeTarget, total)
	for i := range total {
		id := fmt.Sprintf("container-%02d", i)
		targets[i] = tailscaleProbeTarget{
			cont: &dto.ContainerInfo{FullID: id, ID: id, TailscaleEnabled: true},
		}
	}

	if err := prober.probeAll(t.Context(), nil, targets); err != nil {
		t.Fatalf("probeAll() error = %v", err)
	}
	if got := maxInFlight.Load(); got > tailscaleMaxConcurrency || got < 2 {
		t.Fatalf("max concurrent probes = %d, want in [2, %d]", got, tailscaleMaxConcurrency)
	}
	for i, tgt := range targets {
		if tgt.cont.Tailscale == nil || !tgt.cont.Tailscale.Online {
			t.Fatalf("target %d did not receive online status: %+v", i, tgt.cont.Tailscale)
		}
	}
}

func TestDockerCollectorTailscaleExecTimeoutUnblocksHijackedStream(t *testing.T) {
	const (
		hungID    = "aaaa000011112222"
		healthyID = "bbbb000011112222"
	)
	releaseHung := make(chan struct{})
	t.Cleanup(func() { close(releaseHung) })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("API-Version", "1.56")
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[
				{"Id":"`+hungID+`","Names":["/hung"],"State":"running","Labels":{"net.unraid.docker.tailscale.hostname":"hung"}},
				{"Id":"`+healthyID+`","Names":["/healthy"],"State":"running","Labels":{"net.unraid.docker.tailscale.hostname":"healthy"}}
			]`)
		case strings.HasSuffix(r.URL.Path, "/"+hungID+"/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"Id":"`+hungID+`","Config":{"Labels":{"net.unraid.docker.tailscale.hostname":"hung"}},"HostConfig":{"Memory":0},"State":{"Status":"running"}}`)
		case strings.HasSuffix(r.URL.Path, "/"+healthyID+"/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"Id":"`+healthyID+`","Config":{"Labels":{"net.unraid.docker.tailscale.hostname":"healthy"}},"HostConfig":{"Memory":0},"State":{"Status":"running"}}`)
		case strings.HasSuffix(r.URL.Path, "/exec"):
			parts := strings.Split(r.URL.Path, "/")
			cid := parts[len(parts)-2]
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"Id":"exec-%s"}`, cid)
		case strings.Contains(r.URL.Path, "/exec/exec-"+hungID+"/start"):
			_, _ = io.Copy(io.Discard, r.Body)
			hj, ok := w.(http.Hijacker)
			if !ok {
				return
			}
			conn, buf, err := hj.Hijack()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: tcp\r\nContent-Type: application/vnd.docker.raw-stream\r\n\r\n")
			_ = buf.Flush()
			<-releaseHung
		case strings.Contains(r.URL.Path, "/exec/exec-"+healthyID+"/start"):
			writeHijackedMultiplexed(w, r, `{"Version":"1.80.3","BackendState":"Running","Self":{"Online":true,"HostName":"healthy"}}`, "")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("DOCKER_HOST", strings.Replace(server.URL, "http://", "tcp://", 1))

	hub := domain.NewEventBus(10)
	sub := hub.Sub(constants.TopicContainerListUpdate.Name)
	t.Cleanup(func() { hub.Unsub(sub) })

	collector := NewDockerCollector(&domain.Context{Hub: hub}, nil)
	collector.tailscale.execTimeout = 150 * time.Millisecond
	t.Cleanup(collector.Close)

	start := time.Now()
	if err := collector.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Refresh() took %v despite 150ms exec timeout", elapsed)
	}

	var published []*dto.ContainerInfo
	select {
	case ev := <-sub:
		published = ev.([]*dto.ContainerInfo)
	case <-time.After(time.Second):
		t.Fatal("Docker refresh did not publish")
	}

	byID := make(map[string]*dto.ContainerInfo, len(published))
	for _, c := range published {
		byID[c.FullID] = c
	}
	if byID[hungID].Tailscale == nil || byID[hungID].Tailscale.Online {
		t.Fatalf("hung container should report online:false, got %+v", byID[hungID].Tailscale)
	}
	if byID[healthyID].Tailscale == nil || !byID[healthyID].Tailscale.Online {
		t.Fatalf("healthy sibling should still succeed, got %+v", byID[healthyID].Tailscale)
	}
}

func TestDockerCollectorTailscaleOversizedOutputRejected(t *testing.T) {
	const noisyID = "cccc000011112222"
	oversized := strings.Repeat("a", maxTailscaleStdoutBytes+1024)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("API-Version", "1.56")
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[{"Id":"`+noisyID+`","Names":["/noisy"],"State":"running","Labels":{"net.unraid.docker.tailscale.hostname":"noisy"}}]`)
		case strings.HasSuffix(r.URL.Path, "/"+noisyID+"/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"Id":"`+noisyID+`","Config":{"Labels":{"net.unraid.docker.tailscale.hostname":"noisy"}},"HostConfig":{"Memory":0},"State":{"Status":"running"}}`)
		case strings.HasSuffix(r.URL.Path, "/exec"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"Id":"exec-noisy"}`)
		case strings.Contains(r.URL.Path, "/exec/exec-noisy/start"):
			writeHijackedMultiplexed(w, r, `{"Version":"`+oversized+`"}`, "")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("DOCKER_HOST", strings.Replace(server.URL, "http://", "tcp://", 1))

	hub := domain.NewEventBus(10)
	sub := hub.Sub(constants.TopicContainerListUpdate.Name)
	t.Cleanup(func() { hub.Unsub(sub) })

	collector := NewDockerCollector(&domain.Context{Hub: hub}, nil)
	t.Cleanup(collector.Close)

	if err := collector.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}
	select {
	case ev := <-sub:
		got := ev.([]*dto.ContainerInfo)[0]
		if got.Tailscale == nil || got.Tailscale.Online {
			t.Fatalf("oversized output must fail closed as online:false, got %+v", got.Tailscale)
		}
	case <-time.After(time.Second):
		t.Fatal("Docker refresh did not publish")
	}
}

func TestDockerCollectorTailscaleParentCancelDoesNotPublish(t *testing.T) {
	const slowID = "dddd000011112222"
	entered := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("API-Version", "1.56")
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[{"Id":"`+slowID+`","Names":["/slow"],"State":"running","Labels":{"net.unraid.docker.tailscale.hostname":"slow"}}]`)
		case strings.HasSuffix(r.URL.Path, "/"+slowID+"/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"Id":"`+slowID+`","Config":{"Labels":{"net.unraid.docker.tailscale.hostname":"slow"}},"HostConfig":{"Memory":0},"State":{"Status":"running"}}`)
		case strings.HasSuffix(r.URL.Path, "/exec"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"Id":"exec-slow"}`)
		case strings.Contains(r.URL.Path, "/exec/exec-slow/start"):
			_, _ = io.Copy(io.Discard, r.Body)
			hj, ok := w.(http.Hijacker)
			if !ok {
				return
			}
			conn, buf, err := hj.Hijack()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: tcp\r\nContent-Type: application/vnd.docker.raw-stream\r\n\r\n")
			_ = buf.Flush()
			close(entered)
			<-release
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("DOCKER_HOST", strings.Replace(server.URL, "http://", "tcp://", 1))

	hub := domain.NewEventBus(10)
	sub := hub.Sub(constants.TopicContainerListUpdate.Name)
	t.Cleanup(func() { hub.Unsub(sub) })

	collector := NewDockerCollector(&domain.Context{Hub: hub}, nil)
	t.Cleanup(collector.Close)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- collector.Refresh(ctx) }()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("collector did not enter tailscale exec")
	}
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Refresh() = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Refresh() hung after parent cancellation")
	}

	select {
	case <-sub:
		t.Fatal("cancelled refresh must not publish to event bus")
	default:
	}
}

func TestTailscaleProberDeepClonesCachedStatus(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	expiry := now.Add(10 * 24 * time.Hour)
	prober := newTailscaleProber()
	prober.now = func() time.Time { return now }
	prober.execFn = func(_ context.Context, _ *client.Client, _ string) ([]byte, error) {
		return []byte(`{
			"Version": "1.80.3",
			"BackendState": "Running",
			"CurrentTailnet": {"MagicDNSSuffix": "tail99.ts.net"},
			"Self": {
				"Online": true,
				"HostName": "media",
				"TailscaleIPs": ["100.64.0.5"],
				"PrimaryRoutes": ["10.0.0.0/24"],
				"KeyExpiry": "` + expiry.Format(time.RFC3339) + `"
			},
			"ExitNodeStatus": {"ID": "nEXIT", "Online": true, "TailscaleIPs": ["100.64.0.1/32"]}
		}`), nil
	}

	labels := map[string]string{
		"net.unraid.docker.tailscale.webui": "https://[hostname][magicdns]",
	}
	c1 := &dto.ContainerInfo{FullID: "clone1", ID: "clone1", TailscaleEnabled: true}
	if err := prober.probeAll(t.Context(), nil, []tailscaleProbeTarget{{cont: c1, labels: labels}}); err != nil {
		t.Fatal(err)
	}
	if c1.Tailscale.WebUIURL != "https://media.tail99.ts.net" {
		t.Fatalf("expected CurrentTailnet.MagicDNSSuffix expansion, got %q", c1.Tailscale.WebUIURL)
	}

	// Mutate every pointer/slice field on c1's copy.
	c1.Tailscale.TailscaleIPs[0] = "mutated-ip"
	c1.Tailscale.PrimaryRoutes[0] = "mutated-route"
	c1.Tailscale.ExitNodeStatus.TailscaleIPs[0] = "mutated-exit-ip"
	c1.Tailscale.ExitNodeStatus.Online = false
	*c1.Tailscale.KeyExpiryDays = 999
	*c1.Tailscale.KeyExpiry = time.Time{}

	c2 := &dto.ContainerInfo{FullID: "clone1", ID: "clone1", TailscaleEnabled: true}
	if err := prober.probeAll(t.Context(), nil, []tailscaleProbeTarget{{cont: c2, labels: labels}}); err != nil {
		t.Fatal(err)
	}
	if c2.Tailscale.TailscaleIPs[0] != "100.64.0.5" ||
		c2.Tailscale.PrimaryRoutes[0] != "10.0.0.0/24" ||
		c2.Tailscale.ExitNodeStatus.TailscaleIPs[0] != "100.64.0.1/32" ||
		!c2.Tailscale.ExitNodeStatus.Online ||
		*c2.Tailscale.KeyExpiryDays != 10 ||
		!c2.Tailscale.KeyExpiry.Equal(expiry) {
		t.Fatalf("cache was corrupted by caller mutation: %+v", c2.Tailscale)
	}
}

func TestDockerCollectorTailscaleOversizedStderrRejected(t *testing.T) {
	const noisyErrID = "eeee000011112222"
	hugeStderr := strings.Repeat("e", maxTailscaleStreamBytes+4096)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("API-Version", "1.56")
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `[{"Id":"`+noisyErrID+`","Names":["/noisy-err"],"State":"running","Labels":{"net.unraid.docker.tailscale.hostname":"noisy-err"}}]`)
		case strings.HasSuffix(r.URL.Path, "/"+noisyErrID+"/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"Id":"`+noisyErrID+`","Config":{"Labels":{"net.unraid.docker.tailscale.hostname":"noisy-err"}},"HostConfig":{"Memory":0},"State":{"Status":"running"}}`)
		case strings.HasSuffix(r.URL.Path, "/exec"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"Id":"exec-noisy-err"}`)
		case strings.Contains(r.URL.Path, "/exec/exec-noisy-err/start"):
			writeHijackedMultiplexed(w, r, `{"Version":"1.80.3","BackendState":"Running","Self":{"Online":true}}`, hugeStderr)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("DOCKER_HOST", strings.Replace(server.URL, "http://", "tcp://", 1))

	hub := domain.NewEventBus(10)
	sub := hub.Sub(constants.TopicContainerListUpdate.Name)
	t.Cleanup(func() { hub.Unsub(sub) })

	collector := NewDockerCollector(&domain.Context{Hub: hub}, nil)
	t.Cleanup(collector.Close)

	if err := collector.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}
	select {
	case ev := <-sub:
		got := ev.([]*dto.ContainerInfo)[0]
		if got.Tailscale == nil || got.Tailscale.Online {
			t.Fatalf("oversized stderr stream must fail closed as online:false, got %+v", got.Tailscale)
		}
	case <-time.After(time.Second):
		t.Fatal("Docker refresh did not publish")
	}
}
