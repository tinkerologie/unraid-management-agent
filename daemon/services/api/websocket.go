package api

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

// maxWSMessageSize is the maximum allowed size (bytes) for an incoming WebSocket message.
const maxWSMessageSize = 64 * 1024 // 64 KB

// broadcastMessage carries an event with its topic name through the broadcast channel.
type broadcastMessage struct {
	Topic string
	Data  any
}

// WSHub manages WebSocket client connections and broadcasts messages to all connected clients.
// It handles client registration, unregistration, and message broadcasting in a thread-safe manner.
type WSHub struct {
	now        func() time.Time
	clients    map[*WSClient]bool
	broadcast  chan broadcastMessage
	register   chan *WSClient
	unregister chan *WSClient
	mu         sync.RWMutex
	// demand, when set (Dynamic collection mode), learns each client's topic
	// filter so subscribed collectors run at their active rate (#280).
	demand wsDemand
}

// wsDemand records WebSocket topic filters; a nil filter means every topic.
type wsDemand interface {
	WSAdd(topics map[string]bool)
	WSRemove(topics map[string]bool)
}

// WSClient represents a single WebSocket client connection.
// It maintains the connection to the hub, the WebSocket connection, and a send channel for outgoing messages.
type WSClient struct {
	hub    *WSHub
	conn   *websocket.Conn
	send   chan dto.WSEvent
	topics map[string]bool // nil = all topics; non-nil = only matching topics
	topMu  sync.RWMutex
	// tracked is true while the hub's demand counts this client. Protected by topMu.
	tracked bool
	// authorized is nil unless a managed token opened the connection.
	authorized func() bool
}

// NewWSHub creates and initializes a new WebSocket hub.
// The hub is ready to accept client connections and broadcast messages.
func NewWSHub() *WSHub {
	return &WSHub{
		now:        time.Now,
		clients:    make(map[*WSClient]bool),
		broadcast:  make(chan broadcastMessage, constants.WSBufferSize),
		register:   make(chan *WSClient),
		unregister: make(chan *WSClient),
	}
}

// ClientCount returns the number of currently connected WebSocket clients.
func (h *WSHub) ClientCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients)
}

// Run starts the WebSocket hub's main event loop.
// It handles client registration, unregistration, and message broadcasting until the context is cancelled.
func (h *WSHub) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			logger.Info("WebSocket hub stopping due to context cancellation")
			// Close all client connections
			h.mu.Lock()
			for client := range h.clients {
				client.untrack()
				close(client.send)
				delete(h.clients, client)
			}
			h.mu.Unlock()
			return

		case client := <-h.register:
			h.mu.Lock()
			h.clients[client] = true
			h.mu.Unlock()
			client.track()
			logger.Debug("WebSocket client connected")

		case client := <-h.unregister:
			h.mu.Lock()
			if _, ok := h.clients[client]; ok {
				client.untrack()
				delete(h.clients, client)
				close(client.send)
				logger.Debug("WebSocket client disconnected")
			}
			h.mu.Unlock()

		case msg := <-h.broadcast:
			event := dto.WSEvent{
				Event:     msg.Topic,
				Timestamp: h.now(),
				Data:      msg.Data,
			}

			h.mu.RLock()
			targets := make([]*WSClient, 0, len(h.clients))
			for client := range h.clients {
				if !client.wantsTopic(msg.Topic) {
					continue
				}
				targets = append(targets, client)
			}
			h.mu.RUnlock()

			staleClients := make([]*WSClient, 0)
			for _, client := range targets {
				select {
				case client.send <- event:
				default:
					staleClients = append(staleClients, client)
				}
			}

			if len(staleClients) == 0 {
				continue
			}

			h.mu.Lock()
			for _, client := range staleClients {
				if _, ok := h.clients[client]; ok {
					client.untrack()
					delete(h.clients, client)
					close(client.send)
					// A client is evicted when its send buffer (WSBufferSize) is
					// full, i.e. it cannot keep up with the broadcast rate — on a
					// congested link this surfaces to the consumer as a dropped
					// connection ("EOF"). Log it so this is diagnosable from the
					// agent log instead of being silent (ha-unraid-management-agent#83).
					logger.Warning("WebSocket: evicting slow client %s — send buffer full (%d) on topic %q; it must reconnect",
						clientRemoteAddr(client), constants.WSBufferSize, event.Event)
				}
			}
			h.mu.Unlock()
		}
	}
}

// clientRemoteAddr returns the client's remote address for logging, or
// "unknown" if the connection is unavailable. Kept defensive so a logging call
// can never panic on a half-torn-down connection.
func clientRemoteAddr(c *WSClient) string {
	if c == nil || c.conn == nil {
		return "unknown"
	}
	if addr := c.conn.RemoteAddr(); addr != nil {
		return addr.String()
	}
	return "unknown"
}

// wantsTopic returns true if the client is subscribed to the given topic.
// A nil topics map means the client receives all topics (default).
func (c *WSClient) wantsTopic(topic string) bool {
	c.topMu.RLock()
	defer c.topMu.RUnlock()
	if c.topics == nil {
		return true
	}
	return c.topics[topic]
}

// setTopics updates the client's topic filter.
// A nil or empty list resets to receiving all topics.
func (c *WSClient) setTopics(topics []string) {
	c.topMu.Lock()
	defer c.topMu.Unlock()
	if d := c.demandLocked(); d != nil {
		d.WSRemove(c.topics)
		defer func() { d.WSAdd(c.topics) }()
	}
	if len(topics) == 0 {
		c.topics = nil
		return
	}
	c.topics = make(map[string]bool, len(topics))
	for _, t := range topics {
		c.topics[t] = true
	}
}

// demandLocked returns the hub's demand recorder while it counts this
// client; topMu must be held.
func (c *WSClient) demandLocked() wsDemand {
	if !c.tracked || c.hub == nil {
		return nil
	}
	return c.hub.demand
}

// track starts counting the client's topic filter as demand.
func (c *WSClient) track() {
	c.topMu.Lock()
	defer c.topMu.Unlock()
	if c.hub == nil || c.hub.demand == nil || c.tracked {
		return
	}
	c.tracked = true
	c.hub.demand.WSAdd(c.topics)
}

// untrack stops counting the client's topic filter as demand.
func (c *WSClient) untrack() {
	c.topMu.Lock()
	defer c.topMu.Unlock()
	if d := c.demandLocked(); d != nil {
		d.WSRemove(c.topics)
		c.tracked = false
	}
}

// Broadcast sends a message to all connected WebSocket clients matching the topic filter.
func (h *WSHub) Broadcast(topic string, data any) {
	h.broadcast <- broadcastMessage{Topic: topic, Data: data}
}

// handleWebSocket godoc
//
//	@Summary		WebSocket connection
//	@Description	Open a WebSocket connection to receive system events.
//	@Description
//	@Description	**Connection:** `ws://localhost:8043/api/v1/ws`
//	@Description
//	@Description	**Event Format:**
//	@Description	```json
//	@Description	{
//	@Description	  "event": "system_update",
//	@Description	  "timestamp": "2025-01-01T00:00:00Z",
//	@Description	  "data": { ... }
//	@Description	}
//	@Description	```
//	@Description
//	@Description	**Examples of event topics:**
//	@Description	- system_update: System metrics (CPU, RAM, temps)
//	@Description	- array_status_update: Array status changes
//	@Description	- disk_list_update: Disk information updates
//	@Description	- container_list_update: Docker container updates
//	@Description	- vm_list_update: VM status updates
//	@Description	- ups_status_update: UPS status updates
//	@Description	- gpu_metrics_update: GPU metrics updates
//	@Description	- network_list_update: Network interface updates
//	@Description	- hardware_update: Hardware information updates
//	@Description	- notifications_update: Notification updates
//	@Description	- zfs_pools_update: ZFS pool updates
//	@Tags			WebSocket
//	@Router			/ws [get]
func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	u := websocket.Upgrader{
		CheckOrigin: func(req *http.Request) bool {
			origin := req.Header.Get("Origin")
			if origin == "" {
				return true // non-browser clients don't send Origin
			}
			corsOrigin := s.ctx.CORSOrigin
			if corsOrigin == "" {
				corsOrigin = "*"
			}

			if corsOrigin == "*" {
				// In wildcard mode, verify origin matches request origin (scheme + host + port)
				// to prevent drive-by CSRF from arbitrary external sites.
				parsed, err := url.Parse(origin)
				if err != nil {
					return false
				}

				originScheme := parsed.Scheme
				originHostPort := parsed.Host // includes port if present

				requestScheme := "http"
				if req.TLS != nil {
					requestScheme = "https"
				}
				requestHostPort := req.Host

				// Exact origin match (scheme, host, and port)
				if originScheme == requestScheme && originHostPort == requestHostPort {
					return true
				}

				// Allow localhost aliases to match each other only if scheme and port also match
				originHost := parsed.Hostname()
				requestHost := stripHostPort(req.Host)
				if isLocalhost(originHost) && isLocalhost(requestHost) {
					// Both are localhost variants, now verify scheme and port match
					originPort := parsed.Port()
					if originPort == "" {
						if originScheme == "https" {
							originPort = "443"
						} else {
							originPort = "80"
						}
					}

					requestPort := ""
					if _, port, err := net.SplitHostPort(requestHostPort); err == nil {
						requestPort = port
					} else {
						if requestScheme == "https" {
							requestPort = "443"
						} else {
							requestPort = "80"
						}
					}

					if originScheme == requestScheme && originPort == requestPort {
						return true
					}
				}

				return false
			}
			return origin == corsOrigin
		},
	}

	conn, err := u.Upgrade(w, r, nil)
	if err != nil {
		logger.Error("WebSocket upgrade error: %v", err)
		return
	}

	conn.SetReadLimit(maxWSMessageSize)

	client := &WSClient{
		hub:  s.wsHub,
		conn: conn,
		send: make(chan dto.WSEvent, constants.WSBufferSize),

		authorized: s.streamAuthorization(r.Context()),
	}

	client.hub.register <- client

	go client.writePump()
	go client.readPump()
}

// isAuthorized reports whether the connection's credential is still valid.
func (c *WSClient) isAuthorized() bool {
	return c.authorized == nil || c.authorized()
}

func (c *WSClient) writePump() {
	ticker := time.NewTicker(time.Duration(constants.WSPingInterval) * time.Second)
	defer func() {
		ticker.Stop()
		if err := c.conn.Close(); err != nil {
			logger.Debug("Error closing WebSocket connection in writePump: %v", err)
		}
	}()

	for {
		select {
		case event, ok := <-c.send:
			if !ok {
				// Channel closed, send close message
				if err := c.conn.WriteMessage(websocket.CloseMessage, []byte{}); err != nil {
					logger.Debug("Error writing close message: %v", err)
				}
				return
			}

			if !c.isAuthorized() {
				return
			}
			if err := c.conn.WriteJSON(event); err != nil {
				return
			}

		case <-ticker.C:
			if !c.isAuthorized() {
				return
			}
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

func (c *WSClient) readPump() {
	defer func() {
		c.hub.unregister <- c
		if err := c.conn.Close(); err != nil {
			logger.Debug("Error closing WebSocket connection in readPump: %v", err)
		}
	}()

	if err := c.conn.SetReadDeadline(time.Now().Add(60 * time.Second)); err != nil {
		logger.Warning("Error setting initial read deadline: %v", err)
		return
	}
	c.conn.SetPongHandler(func(string) error {
		if err := c.conn.SetReadDeadline(time.Now().Add(60 * time.Second)); err != nil {
			logger.Debug("Error setting read deadline in pong handler: %v", err)
		}
		return nil
	})

	for {
		_, raw, err := c.conn.ReadMessage()
		if err != nil {
			break
		}
		// Try to parse subscribe message. Use a raw map to distinguish between
		// "subscribe" key absent vs. explicitly set to null (both unmarshal to
		// nil []string, but only the latter should reset topics to "all").
		var envelope map[string]json.RawMessage
		if json.Unmarshal(raw, &envelope) != nil {
			continue
		}
		rawSub, hasKey := envelope["subscribe"]
		if !hasKey {
			continue
		}
		var topics []string
		// json.Unmarshal handles both null → nil and ["a","b"] → slice.
		if err := json.Unmarshal(rawSub, &topics); err != nil {
			continue
		}
		c.setTopics(topics) // nil means "all topics"
		logger.Debug("WebSocket client updated topic filter: %v", topics)
	}
}
