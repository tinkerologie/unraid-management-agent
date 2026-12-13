package services

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/api"
)

func TestInitializeMQTTNonBlockingWhenBrokerDown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve closed port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	cfg := domain.DefaultMQTTConfig()
	cfg.Enabled = true
	cfg.Broker = "127.0.0.1"
	cfg.Port = port

	app := &domain.Context{
		Hub:        domain.NewEventBus(10),
		MQTTConfig: cfg,
		Version:    "test",
	}
	o := CreateOrchestrator(app)
	apiServer := api.NewServer(app)
	t.Cleanup(func() { apiServer.Stop() })

	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(context.Background())

	start := time.Now()
	o.initializeMQTT(ctx, &wg, apiServer)
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		cancel()
		o.mqttClient.Disconnect()
		wg.Wait()
		t.Fatalf("initializeMQTT blocked startup for %v while broker was down", elapsed)
	}

	if o.mqttClient == nil {
		cancel()
		wg.Wait()
		t.Fatal("expected mqttClient to be created when MQTT is enabled")
	}

	// API server must already have the MQTT client registered and respond without blocking.
	st := o.mqttClient.GetStatus()
	if !st.Enabled || st.Connected {
		cancel()
		o.mqttClient.Disconnect()
		wg.Wait()
		t.Fatalf("unexpected MQTT status while broker down: %+v", st)
	}

	cancel()
	o.mqttClient.Disconnect()
	wg.Wait()
}

func TestInitializeMQTTCancelledContext(t *testing.T) {
	cfg := domain.DefaultMQTTConfig()
	cfg.Enabled = true
	cfg.Broker = "127.0.0.1"
	cfg.Port = 1

	app := &domain.Context{
		Hub:        domain.NewEventBus(10),
		MQTTConfig: cfg,
		Version:    "test",
	}
	o := CreateOrchestrator(app)
	apiServer := api.NewServer(app)
	t.Cleanup(func() { apiServer.Stop() })

	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	o.initializeMQTT(ctx, &wg, apiServer)
	if o.mqttClient != nil {
		o.mqttClient.Disconnect()
	}
	wg.Wait()
}
