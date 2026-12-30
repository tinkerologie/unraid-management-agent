package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
)

type recordingMQTTClient struct {
	mockMQTTClient
	topics []string
}

func (m *recordingMQTTClient) PublishCustom(topic string, _ any, _ bool) error {
	m.topics = append(m.topics, topic)
	return nil
}

func TestMQTTPublishCommandTopicsRequireAdmin(t *testing.T) {
	const legacyToken = "legacy-admin-secret-token-123456"
	server, store, _ := newAuthTestServer(t, domain.Config{APIToken: legacyToken}, true)
	client := &recordingMQTTClient{mockMQTTClient: mockMQTTClient{connected: true}}
	server.SetMQTTClient(client)
	operator := func(name string, domains ...string) string {
		t.Helper()
		tok, err := store.Create(domain.CreateTokenInput{Name: name, Role: domain.AuthRoleOperator, Domains: domains})
		if err != nil {
			t.Fatal(err)
		}
		return tok.Token
	}

	tests := []struct {
		name, token, topic string
		want               int
	}{
		{"system operator cannot reach docker commands", operator("sys", "system"), "cmd/docker/plex/restart", http.StatusForbidden},
		{"unscoped operator cannot reach command topics", operator("any"), "cmd/system/reboot", http.StatusForbidden},
		{"system operator can publish other topics", operator("sys2", "system"), "custom/topic", http.StatusOK},
		{"admin can publish command topics", legacyToken, "cmd/docker/plex/restart", http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client.topics = nil
			rr := doAuthRequest(server, http.MethodPost, "/api/v1/mqtt/publish", tt.token, `{"topic":"`+tt.topic+`","payload":""}`)
			if rr.Code != tt.want {
				t.Fatalf("status = %d, want %d: %s", rr.Code, tt.want, rr.Body.String())
			}
			if published := len(client.topics) > 0; published != (tt.want == http.StatusOK) {
				t.Fatalf("published topics = %v", client.topics)
			}
		})
	}
}

func TestExpiredTokensKeepAuthenticationEnforced(t *testing.T) {
	server, store, _ := newAuthTestServer(t, domain.Config{AllowUnauthenticatedWrites: true}, true)
	if rr := doAuthRequest(server, http.MethodGet, "/api/v1/logs", "", ""); rr.Code != http.StatusOK {
		t.Fatalf("tokenless install status = %d, want 200", rr.Code)
	}
	exp := time.Now().Add(100 * time.Millisecond)
	tok, err := store.Create(domain.CreateTokenInput{Name: "short", Role: domain.AuthRoleAdmin, ExpiresAt: &exp})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Until(exp) + 20*time.Millisecond)

	for _, bearer := range []string{"", tok.Token} {
		if rr := doAuthRequest(server, http.MethodGet, "/api/v1/logs", bearer, ""); rr.Code != http.StatusUnauthorized {
			t.Errorf("GET /logs after expiry = %d, want 401", rr.Code)
		}
	}
	if !server.AuthActive() {
		t.Error("AuthActive() = false after the last token expired")
	}
}

func TestStreamsEndWhenTokenIsRevoked(t *testing.T) {
	newServer := func(t *testing.T) (*Server, *domain.TokenStore, *domain.CreatedToken, *httptest.Server) {
		t.Helper()
		server, _ := setupTestServer()
		t.Cleanup(server.Stop)
		store := domain.NewTokenStore(t.TempDir())
		server.SetTokenStore(store)
		tok, err := store.Create(domain.CreateTokenInput{Name: "ro", Role: domain.AuthRoleReadOnly})
		if err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewServer(server.GetRouter())
		t.Cleanup(ts.Close)
		return server, store, tok, ts
	}

	t.Run("websocket", func(t *testing.T) {
		server, store, tok, ts := newServer(t)
		go server.wsHub.Run(t.Context())
		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/api/v1/ws",
			http.Header{"Authorization": {"Bearer " + tok.Token}})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close() //nolint:errcheck
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		waitWSClients(t, server.wsHub, 1)

		server.wsHub.Broadcast("before", "ok")
		if _, _, err := conn.ReadMessage(); err != nil {
			t.Fatalf("event before revocation: %v", err)
		}
		if _, err := store.Revoke(tok.Metadata.ID, true); err != nil {
			t.Fatal(err)
		}
		server.wsHub.Broadcast("after", "secret")
		if _, msg, err := conn.ReadMessage(); err == nil {
			t.Fatalf("received %q after revocation", msg)
		}
	})

	t.Run("sse", func(t *testing.T) {
		_, store, tok, _ := newServer(t)
		rec := httptest.NewRecorder()
		sse, err := newSSEWriter(rec, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		sse.authorized = func() bool { return store.IsActive(tok.Metadata.ID) }
		if err := sse.SendHeartbeat(time.Now()); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Revoke(tok.Metadata.ID, true); err != nil {
			t.Fatal(err)
		}
		size := rec.Body.Len()
		if err := sse.SendHeartbeat(time.Now()); err == nil || rec.Body.Len() != size {
			t.Fatalf("stream kept writing after revocation (err=%v)", err)
		}
	})
}

func waitWSClients(t *testing.T, hub *WSHub, want int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); hub.ClientCount() != want; {
		if time.Now().After(deadline) {
			t.Fatalf("WebSocket clients = %d, want %d", hub.ClientCount(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
