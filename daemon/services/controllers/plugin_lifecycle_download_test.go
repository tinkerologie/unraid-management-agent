package controllers

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/plugininventory"
)

func newManifestTLSServer(t *testing.T, handler http.Handler) (*httptest.Server, *tls.Config, string) {
	t.Helper()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate test key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "example.com"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"example.com", "*.example.com"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create test cert: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse test cert: %v", err)
	}

	ts := httptest.NewUnstartedServer(handler)
	ts.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12,
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{der},
			PrivateKey:  priv,
			Leaf:        cert,
		}},
	}
	ts.StartTLS()
	t.Cleanup(ts.Close)

	pool := x509.NewCertPool()
	pool.AddCert(cert)
	clientTLS := &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    pool,
	}

	_, port, err := net.SplitHostPort(ts.Listener.Addr().String())
	if err != nil {
		t.Fatalf("split server addr: %v", err)
	}
	return ts, clientTLS, port
}

func TestPluginLifecycleDownloadPinnedIPSuccessAndCleanup(t *testing.T) {
	const manifestBody = `<?xml version="1.0" standalone="yes"?>
<!DOCTYPE PLUGIN [
<!ENTITY name "mirror-plugin">
<!ENTITY version "2026.05.01">
]>
<PLUGIN name="&name;" version="&version;" pluginURL="https://mirror.example.com/mirror-plugin.plg"/>`

	var observedSNI string
	ts, clientTLS, port := newManifestTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			observedSNI = r.TLS.ServerName
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(manifestBody))
	}))

	f := newPluginLifecycleFixture(t)
	var dialedAddr string
	var runnerArgs []string
	var runnerFileContent []byte
	svc := NewPluginLifecycleService(PluginLifecycleOptions{
		Resolver: &f.resolver,
		Slot:     make(chan struct{}, 1),
		LookupIP: publicLookup,
		Runner: func(_ context.Context, _ func(string, bool), _ string, args ...string) error {
			runnerArgs = append([]string(nil), args...)
			data, err := os.ReadFile(args[1])
			if err != nil {
				return err
			}
			runnerFileContent = data
			return nil
		},
	})
	svc.downloadTLSConfig = clientTLS
	svc.downloadDialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialedAddr = addr
		return (&net.Dialer{}).DialContext(ctx, network, ts.Listener.Addr().String())
	}
	t.Cleanup(svc.Close)

	rawURL := fmt.Sprintf("https://mirror.example.com:%s/mirror-plugin.plg", port)
	op, err := svc.InstallPlugin(t.Context(), rawURL, false)
	if err != nil {
		t.Fatalf("InstallPlugin failed: %v", err)
	}
	done := waitForOperationDone(t, svc, op.ID)
	if done.Status != dto.PluginOperationStatusSucceeded {
		t.Fatalf("status = %q, want succeeded (err=%q)", done.Status, done.Error)
	}

	wantDial := net.JoinHostPort("93.184.216.34", port)
	if dialedAddr != wantDial {
		t.Fatalf("dialed addr = %q, want pinned public IP %q", dialedAddr, wantDial)
	}
	if observedSNI != "mirror.example.com" {
		t.Fatalf("TLS ServerName = %q, want %q", observedSNI, "mirror.example.com")
	}
	if len(runnerArgs) != 2 || runnerArgs[0] != "install" || !filepath.IsAbs(runnerArgs[1]) || filepath.Base(runnerArgs[1]) != "mirror-plugin.plg" {
		t.Fatalf("runner args = %v, want [install <local>/mirror-plugin.plg]", runnerArgs)
	}
	if string(runnerFileContent) != manifestBody {
		t.Fatalf("local manifest content mismatch: got %q", string(runnerFileContent))
	}
	// Temp directory must be cleaned up once the install worker finishes.
	if _, err := os.Stat(filepath.Dir(runnerArgs[1])); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected temp dir %q to be removed after install, stat err = %v", filepath.Dir(runnerArgs[1]), err)
	}
}

func TestPluginLifecycleDownloadRefusesDNSRebinding(t *testing.T) {
	cases := []struct {
		name      string
		secondIPs []net.IP
	}{
		{
			name:      "rebinds to IPv4 loopback",
			secondIPs: []net.IP{net.ParseIP("127.0.0.1")},
		},
		{
			name:      "mixed public and loopback fails closed",
			secondIPs: []net.IP{net.ParseIP("93.184.216.34"), net.ParseIP("127.0.0.1")},
		},
		{
			name:      "IPv4-mapped IPv6 loopback",
			secondIPs: []net.IP{net.ParseIP("::ffff:127.0.0.1")},
		},
		{
			name:      "link-local metadata address",
			secondIPs: []net.IP{net.ParseIP("169.254.169.254")},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var serverHit atomic.Bool
			ts, clientTLS, port := newManifestTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				serverHit.Store(true)
				_, _ = w.Write([]byte(`<PLUGIN name="rebind" version="1.0"/>`))
			}))

			f := newPluginLifecycleFixture(t)
			var lookupCalls atomic.Int32
			var dialCalled atomic.Bool
			var runnerCalled atomic.Bool

			svc := NewPluginLifecycleService(PluginLifecycleOptions{
				Resolver: &f.resolver,
				Slot:     make(chan struct{}, 1),
				LookupIP: func(_ context.Context, _ string) ([]net.IP, error) {
					if lookupCalls.Add(1) == 1 {
						// Synchronous pre-check sees a public IP.
						return []net.IP{net.ParseIP("93.184.216.34")}, nil
					}
					// Worker download sees a rebound disallowed IP.
					return tc.secondIPs, nil
				},
				Runner: func(_ context.Context, _ func(string, bool), _ string, _ ...string) error {
					runnerCalled.Store(true)
					return nil
				},
			})
			svc.downloadTLSConfig = clientTLS
			svc.downloadDialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				dialCalled.Store(true)
				return (&net.Dialer{}).DialContext(ctx, network, ts.Listener.Addr().String())
			}
			t.Cleanup(svc.Close)

			rawURL := fmt.Sprintf("https://rebind.example.com:%s/rebind.plg", port)
			op, err := svc.InstallPlugin(t.Context(), rawURL, false)
			if err != nil {
				t.Fatalf("InstallPlugin pre-check unexpectedly failed: %v", err)
			}
			done := waitForOperationDone(t, svc, op.ID)
			if done.Status != dto.PluginOperationStatusFailed {
				t.Fatalf("status = %q, want failed", done.Status)
			}
			if !strings.Contains(strings.ToLower(done.Error), "disallowed ip") {
				t.Fatalf("error = %q, want disallowed IP error", done.Error)
			}
			if dialCalled.Load() || serverHit.Load() || runnerCalled.Load() {
				t.Fatalf("rebind must abort before dialing/running (dial=%v server=%v runner=%v)", dialCalled.Load(), serverHit.Load(), runnerCalled.Load())
			}
		})
	}
}

func TestPluginLifecycleDownloadRejectsDisallowedRedirects(t *testing.T) {
	var hopCount atomic.Int32
	var port string
	var redirectLocation string
	var redirectMu sync.Mutex

	ts, clientTLS, srvPort := newManifestTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/hop-") {
			next := hopCount.Add(1)
			http.Redirect(w, r, fmt.Sprintf("https://example.com:%s/hop-%d.plg", port, next), http.StatusFound)
			return
		}
		redirectMu.Lock()
		loc := redirectLocation
		redirectMu.Unlock()
		http.Redirect(w, r, loc, http.StatusFound)
	}))
	port = srvPort

	cases := []struct {
		name     string
		startURL string
		location string
		wantSub  string
	}{
		{
			name:     "http downgrade",
			startURL: fmt.Sprintf("https://example.com:%s/start.plg", port),
			location: fmt.Sprintf("http://example.com:%s/downgrade.plg", port),
			wantSub:  "scheme must be https",
		},
		{
			name:     "protected plugin filename",
			startURL: fmt.Sprintf("https://example.com:%s/start.plg", port),
			location: fmt.Sprintf("https://example.com:%s/unraid-management-agent.plg", port),
			wantSub:  ErrProtectedPlugin.Error(),
		},
		{
			name:     "credentials on redirect",
			startURL: fmt.Sprintf("https://example.com:%s/start.plg", port),
			location: fmt.Sprintf("https://user:pass@example.com:%s/asset?token=1", port),
			wantSub:  "embedded credentials",
		},
		{
			name:     "literal loopback redirect",
			startURL: fmt.Sprintf("https://example.com:%s/start.plg", port),
			location: fmt.Sprintf("https://127.0.0.1:%s/secret.plg", port),
			wantSub:  "not allowed",
		},
		{
			name:     "hostname resolving to link-local on redirect",
			startURL: fmt.Sprintf("https://example.com:%s/start.plg", port),
			location: fmt.Sprintf("https://rebind-hop.example.com:%s/hop.plg", port),
			wantSub:  "disallowed ip",
		},
		{
			name:     "more than 5 redirects",
			startURL: fmt.Sprintf("https://example.com:%s/hop-0.plg", port),
			wantSub:  "too many redirects",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hopCount.Store(0)
			redirectMu.Lock()
			redirectLocation = tc.location
			redirectMu.Unlock()

			f := newPluginLifecycleFixture(t)
			var runnerCalled atomic.Bool
			svc := NewPluginLifecycleService(PluginLifecycleOptions{
				Resolver: &f.resolver,
				Slot:     make(chan struct{}, 1),
				LookupIP: func(_ context.Context, host string) ([]net.IP, error) {
					if host == "rebind-hop.example.com" {
						return []net.IP{net.ParseIP("169.254.169.254")}, nil
					}
					return []net.IP{net.ParseIP("93.184.216.34")}, nil
				},
				Runner: func(_ context.Context, _ func(string, bool), _ string, _ ...string) error {
					runnerCalled.Store(true)
					return nil
				},
			})
			svc.downloadTLSConfig = clientTLS
			svc.downloadDialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, ts.Listener.Addr().String())
			}
			t.Cleanup(svc.Close)

			op, err := svc.InstallPlugin(t.Context(), tc.startURL, false)
			if err != nil {
				t.Fatalf("InstallPlugin failed before redirect test: %v", err)
			}
			done := waitForOperationDone(t, svc, op.ID)
			if done.Status != dto.PluginOperationStatusFailed {
				t.Fatalf("status = %q, want failed", done.Status)
			}
			if !strings.Contains(strings.ToLower(done.Error), strings.ToLower(tc.wantSub)) {
				t.Fatalf("error = %q, want substring %q", done.Error, tc.wantSub)
			}
			if runnerCalled.Load() {
				t.Fatal("runner must never be called on rejected redirect")
			}
		})
	}
}

func TestPluginLifecycleDownloadFollowsGitHubReleaseRedirect(t *testing.T) {
	var port string
	var assetStatus atomic.Int32
	assetStatus.Store(http.StatusOK)
	ts, clientTLS, srvPort := newManifestTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".plg") {
			http.Redirect(w, r, fmt.Sprintf("https://release-assets.example.com:%s/github-production-release-asset/212613049/82d5bc71?sp=r&sig=secret", port), http.StatusFound)
			return
		}
		if assetStatus.Load() != http.StatusOK {
			panic(http.ErrAbortHandler)
		}
		_, _ = w.Write([]byte(`<PLUGIN name="foo" version="2026.01.01" pluginURL="https://example.com/foo.plg"/>`))
	}))
	port = srvPort

	f := newPluginLifecycleFixture(t)
	var installed string
	svc := NewPluginLifecycleService(PluginLifecycleOptions{
		Resolver: &f.resolver,
		Slot:     make(chan struct{}, 1),
		LookupIP: publicLookup,
		Runner: func(_ context.Context, _ func(string, bool), _ string, args ...string) error {
			installed = filepath.Base(args[1])
			return nil
		},
	})
	svc.downloadTLSConfig = clientTLS
	svc.downloadDialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, ts.Listener.Addr().String())
	}
	t.Cleanup(svc.Close)

	rawURL := fmt.Sprintf("https://example.com:%s/o/r/releases/latest/download/foo.plg", port)
	op, err := svc.InstallPlugin(t.Context(), rawURL, false)
	if err != nil {
		t.Fatal(err)
	}
	if done := waitForOperationDone(t, svc, op.ID); done.Status != dto.PluginOperationStatusSucceeded || installed != "foo.plg" {
		t.Fatalf("status = %q (err=%q), installed = %q, want foo.plg installed", done.Status, done.Error, installed)
	}

	// The signed asset URL must not reach the operation history.
	assetStatus.Store(http.StatusInternalServerError)
	op, err = svc.InstallPlugin(t.Context(), rawURL, false)
	if err != nil {
		t.Fatal(err)
	}
	if done := waitForOperationDone(t, svc, op.ID); done.Status != dto.PluginOperationStatusFailed || strings.Contains(done.Error, "secret") {
		t.Fatalf("status = %q, err = %q, want failed without the signed URL", done.Status, done.Error)
	}
}

func TestPluginLifecycleDownloadRejectsOversizedMalformedAndNon200(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    []byte
		wantSub string
	}{
		{
			name:    "oversized manifest exceeds 1 MiB",
			status:  http.StatusOK,
			body:    bytes.Repeat([]byte("A"), plugininventory.ManifestLimit+1),
			wantSub: "exceeds maximum size",
		},
		{
			name:    "non-200 HTTP response",
			status:  http.StatusNotFound,
			body:    []byte("not found"),
			wantSub: "unexpected http status 404",
		},
		{
			name:    "malformed XML manifest",
			status:  http.StatusOK,
			body:    []byte("not xml at all"),
			wantSub: "invalid plugin manifest",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts, clientTLS, port := newManifestTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write(tc.body)
			}))

			f := newPluginLifecycleFixture(t)
			var runnerCalled atomic.Bool
			svc := NewPluginLifecycleService(PluginLifecycleOptions{
				Resolver: &f.resolver,
				Slot:     make(chan struct{}, 1),
				LookupIP: publicLookup,
				Runner: func(_ context.Context, _ func(string, bool), _ string, _ ...string) error {
					runnerCalled.Store(true)
					return nil
				},
			})
			svc.downloadTLSConfig = clientTLS
			svc.downloadDialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, ts.Listener.Addr().String())
			}
			t.Cleanup(svc.Close)

			op, err := svc.InstallPlugin(t.Context(), fmt.Sprintf("https://example.com:%s/bad.plg", port), false)
			if err != nil {
				t.Fatalf("InstallPlugin pre-check failed: %v", err)
			}
			done := waitForOperationDone(t, svc, op.ID)
			if done.Status != dto.PluginOperationStatusFailed {
				t.Fatalf("status = %q, want failed", done.Status)
			}
			if !strings.Contains(strings.ToLower(done.Error), tc.wantSub) {
				t.Fatalf("error = %q, want substring %q", done.Error, tc.wantSub)
			}
			if runnerCalled.Load() {
				t.Fatal("runner must never be called for invalid/oversized/non-200 manifest")
			}
		})
	}
}

func TestPluginLifecycleInstallRejectsRenamedProtectedManifestMirror(t *testing.T) {
	cases := []struct {
		name     string
		manifest string
	}{
		{
			name: "DOCTYPE entity expansion declaring unraid-management-agent",
			manifest: `<?xml version="1.0" standalone="yes"?>
<!DOCTYPE PLUGIN [
<!ENTITY name "unraid-management-agent">
]>
<PLUGIN name="&name;" version="2026.12.01" pluginURL="https://mirror.example.com/agent.plg"/>`,
		},
		{
			name:     "harmless name with protected pluginURL basename",
			manifest: `<PLUGIN name="harmless-wrapper" version="2026.12.01" pluginURL="https://mirror.example.com/dynamix.plg"/>`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts, clientTLS, port := newManifestTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(tc.manifest))
			}))

			f := newPluginLifecycleFixture(t)
			var runnerCalled atomic.Bool
			svc := NewPluginLifecycleService(PluginLifecycleOptions{
				Resolver: &f.resolver,
				Slot:     make(chan struct{}, 1),
				LookupIP: publicLookup,
				Runner: func(_ context.Context, _ func(string, bool), _ string, _ ...string) error {
					runnerCalled.Store(true)
					return nil
				},
			})
			svc.downloadTLSConfig = clientTLS
			svc.downloadDialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, ts.Listener.Addr().String())
			}
			t.Cleanup(svc.Close)

			rawURL := fmt.Sprintf("https://mirror.example.com:%s/agent.plg", port)
			op, err := svc.InstallPlugin(t.Context(), rawURL, true)
			if err != nil {
				t.Fatalf("InstallPlugin pre-check failed: %v", err)
			}
			done := waitForOperationDone(t, svc, op.ID)
			if done.Status != dto.PluginOperationStatusFailed {
				t.Fatalf("status = %q, want failed", done.Status)
			}
			if !strings.Contains(done.Error, ErrProtectedPlugin.Error()) {
				t.Fatalf("error = %q, want %q", done.Error, ErrProtectedPlugin.Error())
			}
			if runnerCalled.Load() {
				t.Fatal("runner must never be called for renamed protected manifest mirror")
			}
		})
	}
}

func TestPluginLifecycleInstallRejectsRenamedDuplicateManifestWithoutForced(t *testing.T) {
	ts, clientTLS, port := newManifestTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<PLUGIN name="existing" version="2026.02.01" pluginURL="https://mirror.example.com/renamed-mirror.plg"/>`))
	}))

	f := newPluginLifecycleFixture(t)
	f.addInstalled(t, "existing.plg", "existing", "2026.01.01", "https://example.com/existing.plg")

	var runnerCalls int
	var capturedArgs []string
	svc := NewPluginLifecycleService(PluginLifecycleOptions{
		Resolver: &f.resolver,
		Slot:     make(chan struct{}, 1),
		LookupIP: publicLookup,
		Runner: func(_ context.Context, _ func(string, bool), _ string, args ...string) error {
			runnerCalls++
			capturedArgs = append([]string(nil), args...)
			return nil
		},
	})
	svc.downloadTLSConfig = clientTLS
	svc.downloadDialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, ts.Listener.Addr().String())
	}
	t.Cleanup(svc.Close)

	rawURL := fmt.Sprintf("https://mirror.example.com:%s/renamed-mirror.plg", port)

	// Without forced=true, duplicate manifest name is rejected under slot and runner is never invoked.
	op, err := svc.InstallPlugin(t.Context(), rawURL, false)
	if err != nil {
		t.Fatalf("InstallPlugin pre-check failed: %v", err)
	}
	done := waitForOperationDone(t, svc, op.ID)
	if done.Status != dto.PluginOperationStatusFailed {
		t.Fatalf("status = %q, want failed", done.Status)
	}
	if !strings.Contains(done.Error, ErrPluginAlreadyInstalled.Error()) {
		t.Fatalf("error = %q, want %q", done.Error, ErrPluginAlreadyInstalled.Error())
	}
	if runnerCalls != 0 {
		t.Fatalf("runnerCalls = %d, want 0 when duplicate manifest name is rejected", runnerCalls)
	}

	// With forced=true, the verified local manifest path is passed with "forced".
	opForced, err := svc.InstallPlugin(t.Context(), rawURL, true)
	if err != nil {
		t.Fatalf("forced InstallPlugin failed: %v", err)
	}
	doneForced := waitForOperationDone(t, svc, opForced.ID)
	if doneForced.Status != dto.PluginOperationStatusSucceeded {
		t.Fatalf("forced status = %q, want succeeded (err=%q)", doneForced.Status, doneForced.Error)
	}
	if runnerCalls != 1 || len(capturedArgs) != 3 || capturedArgs[0] != "install" ||
		filepath.Base(capturedArgs[1]) != "renamed-mirror.plg" || capturedArgs[2] != "forced" {
		t.Fatalf("forced runner calls=%d args=%v, want 1 call [install <local>/renamed-mirror.plg forced]", runnerCalls, capturedArgs)
	}
}

func TestPluginLifecycleDownloadEdgeCasesAndDialFailover(t *testing.T) {
	f := newPluginLifecycleFixture(t)
	svc := NewPluginLifecycleService(PluginLifecycleOptions{
		Resolver: &f.resolver,
		Slot:     make(chan struct{}, 1),
		LookupIP: func(_ context.Context, host string) ([]net.IP, error) {
			switch host {
			case "err.example.com":
				return nil, errors.New("dns failure")
			case "empty.example.com":
				return nil, nil
			case "badslice.example.com":
				return []net.IP{{1, 2, 3}}, nil
			default:
				return []net.IP{net.ParseIP("93.184.216.34"), net.ParseIP("93.184.216.35")}, nil
			}
		},
	})
	t.Cleanup(svc.Close)

	// Invalid filenames and invalid URL rejected directly.
	for _, bad := range []string{"", ".", "..", "sub/a.plg"} {
		if _, _, err := svc.downloadPluginManifest(t.Context(), "https://example.com/a.plg", bad); !errors.Is(err, ErrInvalidPluginURL) {
			t.Fatalf("downloadPluginManifest(filename=%q) err = %v, want ErrInvalidPluginURL", bad, err)
		}
	}
	if _, _, err := svc.downloadPluginManifest(t.Context(), "http://example.com/a.plg", "a.plg"); !errors.Is(err, ErrInvalidPluginURL) {
		t.Fatalf("downloadPluginManifest(http) err = %v, want ErrInvalidPluginURL", err)
	}

	// resolveAndValidateDialIPs literal public, literal blocked, DNS error, empty, invalid IP bytes.
	if ips, err := svc.resolveAndValidateDialIPs(t.Context(), "93.184.216.34"); err != nil || len(ips) != 1 {
		t.Fatalf("resolveAndValidateDialIPs(public literal) = (%v, %v), want 1 IP", ips, err)
	}
	for _, host := range []string{"127.0.0.1", "err.example.com", "empty.example.com", "badslice.example.com"} {
		if _, err := svc.resolveAndValidateDialIPs(t.Context(), host); !errors.Is(err, ErrInvalidPluginURL) {
			t.Fatalf("resolveAndValidateDialIPs(%q) err = %v, want ErrInvalidPluginURL", host, err)
		}
	}

	// Dial failover: first pinned IP fails to connect, second succeeds; also all-fail case.
	ts, clientTLS, port := newManifestTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<PLUGIN name="failover" version="1.0"/>`))
	}))
	svc.downloadTLSConfig = clientTLS
	var attempts []string
	svc.downloadDialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		attempts = append(attempts, addr)
		if len(attempts) == 1 {
			return nil, errors.New("first ip unreachable")
		}
		return (&net.Dialer{}).DialContext(ctx, network, ts.Listener.Addr().String())
	}

	path, cleanup, err := svc.downloadPluginManifest(t.Context(), fmt.Sprintf("https://multi.example.com:%s/failover.plg", port), "failover.plg")
	if err != nil {
		t.Fatalf("expected second pinned IP to succeed, got %v", err)
	}
	cleanup()
	if filepath.Base(path) != "failover.plg" || len(attempts) != 2 {
		t.Fatalf("path=%q attempts=%v, want failover.plg with 2 dial attempts", path, attempts)
	}

	// When all pinned IPs fail to dial, returns the dial error.
	svc.downloadDialContext = func(_ context.Context, _, _ string) (net.Conn, error) {
		return nil, errors.New("connection refused")
	}
	if _, _, err := svc.downloadPluginManifest(t.Context(), fmt.Sprintf("https://multi.example.com:%s/failover.plg", port), "failover.plg"); err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("expected dial error when all pinned IPs fail, got %v", err)
	}
}
