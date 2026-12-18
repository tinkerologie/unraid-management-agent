package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

func TestPluginRefreshWriteTimeoutCoversCheckBudget(t *testing.T) {
	if pluginRefreshWriteTimeout != controllers.PluginCheckTimeout+30*time.Second {
		t.Fatalf("write timeout %v must cover the %v check budget plus margin", pluginRefreshWriteTimeout, controllers.PluginCheckTimeout)
	}
}

// A forced refresh that outlives the server-wide WriteTimeout must still
// deliver its response; without the extension the write is cut off.
func TestPluginRefreshResponseOutlivesServerWriteTimeout(t *testing.T) {
	tests := []struct {
		name         string
		writeTimeout time.Duration
		wantResponse bool
	}{
		{"extended deadline delivers response", 5 * time.Second, true},
		{"deadline shorter than check drops response", 50 * time.Millisecond, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			originalFn, originalTimeout := pluginUpdatesRefresh, pluginRefreshWriteTimeout
			t.Cleanup(func() { pluginUpdatesRefresh, pluginRefreshWriteTimeout = originalFn, originalTimeout })
			pluginRefreshWriteTimeout = tt.writeTimeout
			pluginUpdatesRefresh = func(context.Context) ([]dto.PluginInfo, error) {
				time.Sleep(300 * time.Millisecond)
				return []dto.PluginInfo{{Name: "pending", UpdateAvailable: true}}, nil
			}

			s := &Server{ctx: &domain.Context{Hub: domain.NewEventBus(4)}}
			ts := httptest.NewUnstartedServer(http.HandlerFunc(s.handlePluginUpdatesRefresh))
			ts.Config.WriteTimeout = 100 * time.Millisecond
			ts.Start()
			defer ts.Close()

			resp, err := ts.Client().Post(ts.URL, "application/json", nil)
			if err == nil {
				_, err = io.ReadAll(resp.Body)
				_ = resp.Body.Close()
			}
			if got := err == nil && resp.StatusCode == http.StatusOK; got != tt.wantResponse {
				t.Fatalf("response delivered = %v (err %v), want %v", got, err, tt.wantResponse)
			}
		})
	}
}
