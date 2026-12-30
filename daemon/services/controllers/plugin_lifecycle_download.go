package controllers

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/plugininventory"
)

const maxPluginInstallRedirects = 5

// PluginManifestDownloader downloads a remote HTTPS .plg manifest to a local
// temporary file and returns its path along with a cleanup function.
type PluginManifestDownloader func(ctx context.Context, rawURL, filename string) (localPath string, cleanup func(), err error)

func (s *PluginLifecycleService) downloadPluginManifest(ctx context.Context, rawURL, filename string) (string, func(), error) {
	if filename == "" || filename == "." || filename == ".." || filepath.Base(filename) != filename {
		return "", nil, fmt.Errorf("%w: invalid manifest filename %q", ErrInvalidPluginURL, filename)
	}
	if _, err := lib.PluginInstallFilenameFromURL(rawURL); err != nil {
		return "", nil, fmt.Errorf("%w: %w", ErrInvalidPluginURL, err)
	}

	baseDial := s.downloadDialContext
	if baseDial == nil {
		baseDial = (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext
	}

	var tlsCfg *tls.Config
	if s.downloadTLSConfig != nil {
		tlsCfg = s.downloadTLSConfig.Clone()
	} else {
		tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12}
	}

	// Pin the validated destination IP inside DialContext so the HTTP client
	// cannot suffer DNS rebinding / TOCTOU between validation and connection,
	// while http.Transport preserves TLS ServerName from the original URL host.
	transport := &http.Transport{
		TLSClientConfig:       tlsCfg,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		DisableKeepAlives:     true,
		DialContext: func(dialCtx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("invalid dial address %q: %w", addr, err)
			}

			pinned, err := s.resolveAndValidateDialIPs(dialCtx, host)
			if err != nil {
				return nil, err
			}

			var lastErr error
			for _, ip := range pinned {
				conn, dialErr := baseDial(dialCtx, network, net.JoinHostPort(ip.String(), port))
				if dialErr == nil {
					return conn, nil
				}
				lastErr = dialErr
				if dialCtx.Err() != nil {
					break
				}
			}
			return nil, lastErr
		},
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxPluginInstallRedirects {
				return fmt.Errorf("%w: too many redirects (maximum %d)", ErrInvalidPluginURL, maxPluginInstallRedirects)
			}
			// Release assets redirect to signed URLs without a .plg path, so only the
			// scheme, credentials and host are checked here and the IP at dial time.
			if err := lib.ValidatePluginRedirectURL(req.URL); err != nil {
				return fmt.Errorf("%w: disallowed redirect target: %w", ErrInvalidPluginURL, err)
			}
			if nextFilename := path.Base(req.URL.Path); lib.IsProtectedPluginName(nextFilename) {
				return fmt.Errorf("%w: redirect target %q cannot be installed or overwritten through the Management Agent", ErrProtectedPlugin, nextFilename)
			}
			return nil
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", nil, fmt.Errorf("%w: build manifest request: %w", ErrInvalidPluginURL, err)
	}

	resp, err := client.Do(req) // #nosec G704 -- URL and all redirects are validated HTTPS URLs dialed over a pinned-IP SSRF-safe transport.
	if err != nil {
		// Drop the URL from the error: a redirect target can carry a signed query.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return "", nil, fmt.Errorf("download plugin manifest: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return "", nil, fmt.Errorf("download plugin manifest: unexpected HTTP status %d", resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, plugininventory.ManifestLimit+1))
	if err != nil {
		return "", nil, fmt.Errorf("read plugin manifest: %w", err)
	}
	if len(data) > plugininventory.ManifestLimit {
		return "", nil, fmt.Errorf("plugin manifest exceeds maximum size of %d bytes", plugininventory.ManifestLimit)
	}

	// os.MkdirTemp creates the directory with mode 0700 (owner-only access).
	tmpDir, err := os.MkdirTemp("", "uma-plugin-install-*")
	if err != nil {
		return "", nil, fmt.Errorf("create temp directory for plugin manifest: %w", err)
	}

	localPath := filepath.Join(tmpDir, filename)
	if err := os.WriteFile(localPath, data, 0o600); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", nil, fmt.Errorf("write plugin manifest: %w", err)
	}

	cleanup := func() {
		_ = os.RemoveAll(tmpDir)
	}
	return localPath, cleanup, nil
}

func (s *PluginLifecycleService) resolveAndValidateDialIPs(ctx context.Context, host string) ([]netip.Addr, error) {
	if literal, err := netip.ParseAddr(host); err == nil {
		if err := lib.ValidatePluginInstallIP(literal); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidPluginURL, err)
		}
		return []netip.Addr{literal.Unmap()}, nil
	}

	ips, err := s.lookupIP(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to resolve plugin install host %q: %w", ErrInvalidPluginURL, host, err)
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("%w: plugin install host %q resolved to no IP addresses", ErrInvalidPluginURL, host)
	}

	// Fail closed: reject the host if ANY resolved address is disallowed.
	pinned := make([]netip.Addr, 0, len(ips))
	for _, ip := range ips {
		addr, ok := netip.AddrFromSlice(ip)
		if !ok {
			return nil, fmt.Errorf("%w: host %q resolved to invalid IP address", ErrInvalidPluginURL, host)
		}
		if err := lib.ValidatePluginInstallIP(addr); err != nil {
			return nil, fmt.Errorf("%w: host %q resolved to disallowed IP address", ErrInvalidPluginURL, host)
		}
		pinned = append(pinned, addr.Unmap())
	}
	return pinned, nil
}
