package mcp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

func deliverWithin(t *testing.T, handler http.Handler, serverWriteTimeout time.Duration, method string) bool {
	t.Helper()
	ts := httptest.NewUnstartedServer(handler)
	ts.Config.WriteTimeout = serverWriteTimeout
	ts.Start()
	defer ts.Close()
	req, err := http.NewRequest(method, ts.URL, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	_, err = io.ReadAll(resp.Body)
	return err == nil
}

func TestMCPPostWriteTimeoutCoversPluginCheckBudget(t *testing.T) {
	if mcpPostWriteTimeout != controllers.PluginCheckTimeout+30*time.Second {
		t.Fatalf("MCP POST write timeout %v must cover the %v plugin check budget plus margin", mcpPostWriteTimeout, controllers.PluginCheckTimeout)
	}
}

// A slow tool call answered after the server-wide WriteTimeout still arrives on
// POST; other methods keep the server-wide deadline.
func TestExtendPostWriteDeadline(t *testing.T) {
	slow := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	handler := extendPostWriteDeadline(slow)
	if !deliverWithin(t, handler, 100*time.Millisecond, http.MethodPost) {
		t.Fatal("slow POST response was cut off by the server WriteTimeout")
	}
	if deliverWithin(t, handler, 100*time.Millisecond, http.MethodPut) {
		t.Fatal("non-POST requests must keep the server WriteTimeout")
	}
}

// Both MCP HTTP handlers apply the POST deadline: an injected near-zero value
// must break POST responses even though the server allows plenty of time.
func TestMCPHandlersApplyPostWriteDeadline(t *testing.T) {
	server := NewServer(&domain.Context{Hub: domain.NewEventBus(4)}, newMockCacheProvider())
	if err := server.Initialize(); err != nil {
		t.Fatal(err)
	}
	original := mcpPostWriteTimeout
	t.Cleanup(func() { mcpPostWriteTimeout = original })

	for name, handler := range map[string]http.Handler{
		"session":   server.GetHTTPHandler(),
		"stateless": server.GetStatelessHTTPHandler(),
	} {
		t.Run(name, func(t *testing.T) {
			mcpPostWriteTimeout = time.Nanosecond
			if deliverWithin(t, handler, 10*time.Second, http.MethodPost) {
				t.Fatal("POST did not use the MCP write deadline")
			}
			mcpPostWriteTimeout = original
			if !deliverWithin(t, handler, 10*time.Second, http.MethodPost) {
				t.Fatal("POST response was not delivered with the default deadline")
			}
		})
	}
}
