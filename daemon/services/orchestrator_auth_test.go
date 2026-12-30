package services

import (
	"context"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/discovery"
)

func waitForCondition(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestWatchDiscoveryAuthRefreshesOnCreateRevokeAndExpiry(t *testing.T) {
	store := domain.NewTokenStore(t.TempDir())
	if err := store.Load(); err != nil {
		t.Fatalf("store.Load(): %v", err)
	}

	appCtx := &domain.Context{
		Config: domain.Config{
			Version: "test",
			Port:    8043,
		},
		DiscoveryConfig: domain.DiscoveryConfig{Enabled: true},
		Hub:             domain.NewEventBus(16),
	}
	o := CreateOrchestrator(appCtx)
	o.tokenStore = store

	svc := discovery.NewService(appCtx.DiscoveryConfig, "tower", appCtx.Port, appCtx.Version, "127.0.0.1", false)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		o.watchDiscoveryAuth(ctx, svc)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("watchDiscoveryAuth goroutine did not exit after cancel")
		}
	})

	// Initially false (tokenless).
	if svc.AuthEnabled() {
		t.Fatal("expected initial AuthEnabled() == false")
	}

	// 1. Create a non-expiring token -> discovery updates to authEnabled=true immediately.
	tok, err := store.Create(domain.CreateTokenInput{
		Name: "ha",
		Role: domain.AuthRoleReadOnly,
	})
	if err != nil {
		t.Fatalf("Create(ha): %v", err)
	}
	waitForCondition(t, 2*time.Second, "AuthEnabled() == true after Create", svc.AuthEnabled)

	// 2. Revoke the token -> discovery updates back to authEnabled=false immediately.
	if _, err := store.Revoke(tok.Metadata.ID, true); err != nil {
		t.Fatalf("Revoke(ha): %v", err)
	}
	waitForCondition(t, 2*time.Second, "AuthEnabled() == false after Revoke", func() bool {
		return !svc.AuthEnabled()
	})

	// 3. Create a short-lived token (150ms) -> authEnabled becomes true, then flips back to false automatically on expiry.
	exp := time.Now().UTC().Add(150 * time.Millisecond)
	if _, err := store.Create(domain.CreateTokenInput{
		Name:      "short-lived",
		Role:      domain.AuthRoleReadOnly,
		ExpiresAt: &exp,
	}); err != nil {
		t.Fatalf("Create(short-lived): %v", err)
	}
	waitForCondition(t, 2*time.Second, "AuthEnabled() == true for short-lived token", svc.AuthEnabled)
	waitForCondition(t, 2*time.Second, "AuthEnabled() == false after short-lived token expires", func() bool {
		return !svc.AuthEnabled()
	})
}

func TestWatchDiscoveryAuthNoOpWhenNilDeps(t *testing.T) {
	o := CreateOrchestrator(&domain.Context{Hub: domain.NewEventBus(4)})
	// Must return immediately without blocking or panicking when svc or tokenStore is nil.
	o.watchDiscoveryAuth(context.Background(), nil)
}

func TestInitializeDiscoveryUsesActiveTokenStore(t *testing.T) {
	store := domain.NewTokenStore(t.TempDir())
	if err := store.Load(); err != nil {
		t.Fatalf("store.Load(): %v", err)
	}
	if _, err := store.Create(domain.CreateTokenInput{
		Name: "mdns-test",
		Role: domain.AuthRoleReadOnly,
	}); err != nil {
		t.Fatalf("store.Create: %v", err)
	}

	o := CreateOrchestrator(&domain.Context{
		Config: domain.Config{
			Version:     "test",
			Port:        8043,
			BindAddress: "127.0.0.1", // loopback skips real mDNS socket registration
		},
		DiscoveryConfig: domain.DiscoveryConfig{Enabled: true},
		Hub:             domain.NewEventBus(4),
	})
	o.tokenStore = store

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	o.initializeDiscovery(ctx)
	if o.discoveryService == nil {
		t.Fatal("expected discoveryService to be initialized")
	}
	defer o.discoveryService.Shutdown()
	if !o.discoveryService.AuthEnabled() {
		t.Fatal("expected discoveryService.AuthEnabled() == true when managed token is active")
	}
}
