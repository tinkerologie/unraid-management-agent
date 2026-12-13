package mqtt

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eclipse/paho.mqtt.golang/packets"
)

// startFakeMQTTBroker listens on addr and accepts one MQTT CONNECT handshake,
// forwarding every PUBLISH packet to published until the peer disconnects.
func startFakeMQTTBroker(t *testing.T, addr string) (published <-chan *packets.PublishPacket, cleanup func()) {
	t.Helper()
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("listen %s: %v", addr, err)
	}
	ch := make(chan *packets.PublishPacket, 16)
	done := make(chan struct{})
	var connMu sync.Mutex
	var activeConn net.Conn
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		connMu.Lock()
		activeConn = conn
		connMu.Unlock()
		defer conn.Close() //nolint:errcheck
		for {
			pkt, err := packets.ReadPacket(conn)
			if err != nil {
				return
			}
			switch p := pkt.(type) {
			case *packets.ConnectPacket:
				ack := packets.NewControlPacket(packets.Connack).(*packets.ConnackPacket)
				ack.ReturnCode = packets.Accepted
				if err := ack.Write(conn); err != nil {
					return
				}
			case *packets.PublishPacket:
				if p.Qos == 1 {
					puback := packets.NewControlPacket(packets.Puback).(*packets.PubackPacket)
					puback.MessageID = p.MessageID
					_ = puback.Write(conn)
				}
				select {
				case ch <- p:
				default:
				}
			case *packets.SubscribePacket:
				suback := packets.NewControlPacket(packets.Suback).(*packets.SubackPacket)
				suback.MessageID = p.MessageID
				suback.ReturnCodes = make([]byte, len(p.Topics))
				_ = suback.Write(conn)
			case *packets.PingreqPacket:
				pingresp := packets.NewControlPacket(packets.Pingresp).(*packets.PingrespPacket)
				_ = pingresp.Write(conn)
			case *packets.DisconnectPacket:
				return
			}
		}
	}()
	return ch, func() {
		_ = listener.Close()
		connMu.Lock()
		c := activeConn
		connMu.Unlock()
		if c != nil {
			_ = c.Close()
		}
		<-done
	}
}

func reserveClosedTCPAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func TestConnectRetriesInBackgroundUntilBrokerStarts(t *testing.T) {
	addr := reserveClosedTCPAddr(t)

	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.Broker = "tcp://" + addr
	cfg.AutoReconnect = true
	cfg.ConnectTimeout = 1
	cfg.HomeAssistantMode = false

	client := NewClient(cfg, "retry-host", "1.0.0", nil)
	client.connectRetryInterval = 50 * time.Millisecond

	var stateMu sync.Mutex
	var states []bool
	client.SetConnectionStateHandler(func(connected bool) {
		stateMu.Lock()
		states = append(states, connected)
		stateMu.Unlock()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect with AutoReconnect=true should not fail synchronously: %v", err)
	}
	defer client.Disconnect()

	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("Connect blocked startup for %v", elapsed)
	}

	// Wait for at least two retry cycles so both initial warning and repeated
	// debug logging paths are exercised while GetStatus stays responsive.
	deadline := time.Now().Add(2 * time.Second)
	for {
		st := client.GetStatus()
		if !st.Enabled || st.Connected {
			t.Fatalf("unexpected status while broker is down: %+v", st)
		}
		if st.LastError != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("LastError never populated while broker was down: %+v", st)
		}
		time.Sleep(15 * time.Millisecond)
	}
	// Let a second retry attempt run with the same error.
	time.Sleep(120 * time.Millisecond)

	// Re-calling Connect while retrying must cleanly replace the prior loop.
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("second Connect while retrying failed: %v", err)
	}

	// Now start the broker on the same port; client must connect automatically.
	published, stopBroker := startFakeMQTTBroker(t, addr)
	defer stopBroker()

	select {
	case pkt := <-published:
		if !strings.HasSuffix(pkt.TopicName, "/availability") || string(pkt.Payload) != "online" {
			t.Fatalf("expected online availability packet, got topic=%q payload=%q", pkt.TopicName, string(pkt.Payload))
		}
	case <-ctx.Done():
		t.Fatalf("client did not connect after broker came up; status=%+v", client.GetStatus())
	}

	st := client.GetStatus()
	if !st.Connected || st.LastError != "" {
		t.Fatalf("expected connected=true and cleared last_error, got %+v", st)
	}

	stateMu.Lock()
	defer stateMu.Unlock()
	if len(states) < 2 || states[0] != false || !states[len(states)-1] {
		t.Fatalf("expected connection state transition false -> true, got %v", states)
	}
}

func TestConnectRetryStopsCleanlyOnDisconnectAndCancel(t *testing.T) {
	t.Run("Disconnect stops active retry loop", func(t *testing.T) {
		addr := reserveClosedTCPAddr(t)
		cfg := DefaultConfig()
		cfg.Enabled = true
		cfg.Broker = "tcp://" + addr
		cfg.AutoReconnect = true
		cfg.ConnectTimeout = 1
		cfg.HomeAssistantMode = false

		client := NewClient(cfg, "shutdown-host", "1.0.0", nil)
		client.connectRetryInterval = 50 * time.Millisecond

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		if err := client.Connect(ctx); err != nil {
			t.Fatalf("Connect failed: %v", err)
		}

		client.mu.RLock()
		done := client.retryDone
		client.mu.RUnlock()
		if done == nil {
			t.Fatal("expected background retry goroutine")
		}

		client.Disconnect()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("retry goroutine did not exit after Disconnect()")
		}
		// Double disconnect must remain safe.
		client.Disconnect()
	})

	t.Run("context cancel stops active retry loop", func(t *testing.T) {
		addr := reserveClosedTCPAddr(t)
		cfg := DefaultConfig()
		cfg.Enabled = true
		cfg.Broker = "tcp://" + addr
		cfg.AutoReconnect = true
		cfg.ConnectTimeout = 1
		cfg.HomeAssistantMode = false

		client := NewClient(cfg, "cancel-host", "1.0.0", nil)
		client.connectRetryInterval = 50 * time.Millisecond

		ctx, cancel := context.WithCancel(context.Background())
		if err := client.Connect(ctx); err != nil {
			t.Fatalf("Connect failed: %v", err)
		}

		client.mu.RLock()
		done := client.retryDone
		client.mu.RUnlock()

		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("retry goroutine did not exit after context cancellation")
		}
		client.Disconnect()
	})
}

func TestConnectWithoutAutoReconnectFailsOnce(t *testing.T) {
	addr := reserveClosedTCPAddr(t)
	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.Broker = "tcp://" + addr
	cfg.AutoReconnect = false
	cfg.ConnectTimeout = 1

	client := NewClient(cfg, "single-host", "1.0.0", nil)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	err := client.Connect(ctx)
	if err == nil {
		t.Fatal("expected single-attempt Connect error with AutoReconnect=false")
	}
	st := client.GetStatus()
	if st.Connected || st.LastError == "" {
		t.Fatalf("expected connected=false and populated last_error, got %+v", st)
	}
}
