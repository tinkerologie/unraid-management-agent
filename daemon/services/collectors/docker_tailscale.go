package collectors

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

const (
	tailscaleHostnameLabel = "net.unraid.docker.tailscale.hostname"
	tailscaleWebUILabel    = "net.unraid.docker.tailscale.webui"
	tailscaleStateDirEnv   = "TAILSCALE_STATE_DIR="
	maxTailscaleURLLength  = 2048

	tailscaleCacheTTL       = 60 * time.Second
	tailscaleExecTimeout    = 3 * time.Second
	tailscaleMaxConcurrency = 4
	maxTailscaleStdoutBytes = 1 << 20 // 1 MiB stdout cap
	maxTailscaleStreamBytes = 2 << 20 // 2 MiB total multiplexed stream cap
)

var errTailscaleOutputTooLarge = errors.New("tailscale status output exceeds size limit")

// isTailscaleEnabled reports whether a container is configured with Unraid 7.x
// Tailscale integration based on Unraid Tailscale labels or a non-empty
// TAILSCALE_STATE_DIR environment variable.
func isTailscaleEnabled(labels map[string]string, env []string) bool {
	if strings.TrimSpace(labels[tailscaleHostnameLabel]) != "" ||
		strings.TrimSpace(labels[tailscaleWebUILabel]) != "" {
		return true
	}
	for _, entry := range env {
		if val, ok := strings.CutPrefix(entry, tailscaleStateDirEnv); ok && strings.TrimSpace(val) != "" {
			return true
		}
	}
	return false
}

type tailscaleCacheEntry struct {
	status    *dto.ContainerTailscaleStatus
	fetchedAt time.Time
}

type tailscaleProbeTarget struct {
	cont   *dto.ContainerInfo
	labels map[string]string
}

type tailscaleExecFunc func(ctx context.Context, cli *client.Client, containerID string) ([]byte, error)

// tailscaleProber probes running Tailscale-enabled Docker containers locally
// via Docker SDK exec with per-container caching, tight timeouts, and bounded
// concurrency.
type tailscaleProber struct {
	mu             sync.Mutex
	cache          map[string]tailscaleCacheEntry
	ttl            time.Duration
	execTimeout    time.Duration
	maxConcurrency int
	now            func() time.Time
	execFn         tailscaleExecFunc
}

func newTailscaleProber() *tailscaleProber {
	return &tailscaleProber{
		cache:          make(map[string]tailscaleCacheEntry),
		ttl:            tailscaleCacheTTL,
		execTimeout:    tailscaleExecTimeout,
		maxConcurrency: tailscaleMaxConcurrency,
		now:            time.Now,
		execFn:         execTailscaleStatus,
	}
}

func (p *tailscaleProber) probeAll(ctx context.Context, cli *client.Client, targets []tailscaleProbeTarget) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	activeIDs := make(map[string]struct{}, len(targets))
	for _, t := range targets {
		activeIDs[t.cont.FullID] = struct{}{}
	}

	now := p.now()
	var toProbe []tailscaleProbeTarget

	p.mu.Lock()
	for id := range p.cache {
		if _, ok := activeIDs[id]; !ok {
			delete(p.cache, id)
		}
	}
	for _, t := range targets {
		if entry, ok := p.cache[t.cont.FullID]; ok && now.Sub(entry.fetchedAt) < p.ttl {
			t.cont.Tailscale = cloneTailscaleStatus(entry.status)
			continue
		}
		toProbe = append(toProbe, t)
	}
	p.mu.Unlock()

	if len(toProbe) == 0 {
		return nil
	}

	maxConc := max(p.maxConcurrency, 1)
	sem := make(chan struct{}, maxConc)
	results := make([]*dto.ContainerTailscaleStatus, len(toProbe))
	var wg sync.WaitGroup

	for i, target := range toProbe {
		select {
		case <-ctx.Done():
			wg.Wait()
			return ctx.Err()
		case sem <- struct{}{}:
		}

		wg.Add(1)
		go func(idx int, tgt tailscaleProbeTarget) {
			defer func() {
				<-sem
				wg.Done()
			}()

			status, ok := p.probeOne(ctx, cli, tgt)
			if ctx.Err() != nil {
				return
			}
			if ok {
				p.mu.Lock()
				p.cache[tgt.cont.FullID] = tailscaleCacheEntry{
					status:    cloneTailscaleStatus(status),
					fetchedAt: p.now(),
				}
				p.mu.Unlock()
			}
			results[idx] = status
		}(i, target)
	}

	wg.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}

	for i, target := range toProbe {
		if results[i] != nil {
			target.cont.Tailscale = results[i]
		}
	}
	return nil
}

func (p *tailscaleProber) probeOne(ctx context.Context, cli *client.Client, target tailscaleProbeTarget) (*dto.ContainerTailscaleStatus, bool) {
	timeout := p.execTimeout
	if timeout <= 0 {
		timeout = tailscaleExecTimeout
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	out, err := p.execFn(execCtx, cli, target.cont.FullID)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false
		}
		logger.Debug("Docker Tailscale probe failed for container %s: %v", target.cont.ID, err)
		return &dto.ContainerTailscaleStatus{Online: false}, false
	}

	status, err := parseTailscaleStatus(out, target.labels, p.now())
	if err != nil {
		logger.Debug("Docker Tailscale status parse failed for container %s: %v", target.cont.ID, err)
		return &dto.ContainerTailscaleStatus{Online: false}, false
	}
	return status, true
}

type boundedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.limit {
		return 0, errTailscaleOutputTooLarge
	}
	return b.buf.Write(p)
}

func execTailscaleStatus(ctx context.Context, cli *client.Client, containerID string) ([]byte, error) {
	if cli == nil {
		return nil, errors.New("docker client is nil")
	}

	execResp, err := cli.ExecCreate(ctx, containerID, client.ExecCreateOptions{
		Cmd:          []string{"tailscale", "status", "--json"},
		AttachStdout: true,
		AttachStderr: true,
		TTY:          false,
	})
	if err != nil {
		return nil, fmt.Errorf("create tailscale exec: %w", err)
	}
	if execResp.ID == "" {
		return nil, errors.New("empty exec ID from docker")
	}

	attachResp, err := cli.ExecAttach(ctx, execResp.ID, client.ExecAttachOptions{
		TTY: false,
	})
	if err != nil {
		return nil, fmt.Errorf("attach tailscale exec: %w", err)
	}
	defer attachResp.Close()

	if deadline, ok := ctx.Deadline(); ok && attachResp.Conn != nil {
		_ = attachResp.Conn.SetReadDeadline(deadline)
	}
	stopCancel := context.AfterFunc(ctx, func() {
		attachResp.Close()
	})
	defer stopCancel()

	stdout := &boundedBuffer{limit: maxTailscaleStdoutBytes}
	limitedStream := &io.LimitedReader{R: attachResp.Reader, N: maxTailscaleStreamBytes + 1}
	if _, err := stdcopy.StdCopy(stdout, io.Discard, limitedStream); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("tailscale exec cancelled: %w", ctxErr)
		}
		return nil, fmt.Errorf("read tailscale exec stream: %w", err)
	}
	if limitedStream.N <= 0 {
		return nil, errTailscaleOutputTooLarge
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("tailscale exec cancelled: %w", ctxErr)
	}
	return stdout.buf.Bytes(), nil
}

func cloneTailscaleStatus(src *dto.ContainerTailscaleStatus) *dto.ContainerTailscaleStatus {
	if src == nil {
		return nil
	}
	cp := *src
	if src.TailscaleIPs != nil {
		cp.TailscaleIPs = append([]string(nil), src.TailscaleIPs...)
	}
	if src.PrimaryRoutes != nil {
		cp.PrimaryRoutes = append([]string(nil), src.PrimaryRoutes...)
	}
	if src.ExitNodeStatus != nil {
		exitCopy := *src.ExitNodeStatus
		if src.ExitNodeStatus.TailscaleIPs != nil {
			exitCopy.TailscaleIPs = append([]string(nil), src.ExitNodeStatus.TailscaleIPs...)
		}
		cp.ExitNodeStatus = &exitCopy
	}
	if src.KeyExpiry != nil {
		t := *src.KeyExpiry
		cp.KeyExpiry = &t
	}
	if src.KeyExpiryDays != nil {
		d := *src.KeyExpiryDays
		cp.KeyExpiryDays = &d
	}
	return &cp
}

// tailscaleRawStatus mirrors the subset of `tailscale status --json`
// (tailscale.com/ipn/ipnstate.Status) consumed locally by the daemon.
type tailscaleRawStatus struct {
	Version        string                   `json:"Version"`
	BackendState   string                   `json:"BackendState"`
	AuthURL        string                   `json:"AuthURL"`
	MagicDNSSuffix string                   `json:"MagicDNSSuffix"`
	TailscaleIPs   []string                 `json:"TailscaleIPs"`
	CurrentTailnet *tailscaleRawTailnet     `json:"CurrentTailnet"`
	Self           *tailscaleRawPeerStatus  `json:"Self"`
	ExitNodeStatus *tailscaleRawExitNodeRef `json:"ExitNodeStatus"`
}

type tailscaleRawTailnet struct {
	MagicDNSSuffix string `json:"MagicDNSSuffix"`
}

type tailscaleRawPeerStatus struct {
	Online         bool       `json:"Online"`
	HostName       string     `json:"HostName"`
	DNSName        string     `json:"DNSName"`
	Relay          string     `json:"Relay"`
	TailscaleIPs   []string   `json:"TailscaleIPs"`
	PrimaryRoutes  []string   `json:"PrimaryRoutes"`
	ExitNode       bool       `json:"ExitNode"`
	ExitNodeOption bool       `json:"ExitNodeOption"`
	Expired        bool       `json:"Expired"`
	KeyExpiry      *time.Time `json:"KeyExpiry"`
}

type tailscaleRawExitNodeRef struct {
	ID           string   `json:"ID"`
	Online       bool     `json:"Online"`
	TailscaleIPs []string `json:"TailscaleIPs"`
}

// parseTailscaleStatus converts raw `tailscale status --json` stdout into a
// sanitized local-only ContainerTailscaleStatus. Raw AuthURL values are never
// retained or emitted; NeedsAuth is set instead.
func parseTailscaleStatus(data []byte, labels map[string]string, now time.Time) (*dto.ContainerTailscaleStatus, error) {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return nil, fmt.Errorf("empty tailscale status output")
	}

	var raw tailscaleRawStatus
	if err := json.Unmarshal([]byte(trimmed), &raw); err != nil {
		return nil, fmt.Errorf("decode tailscale status JSON: %w", err)
	}

	backendState := strings.TrimSpace(raw.BackendState)
	needsAuth := strings.TrimSpace(raw.AuthURL) != "" ||
		strings.EqualFold(backendState, "NeedsLogin") ||
		strings.EqualFold(backendState, "NeedsMachineAuth")

	status := &dto.ContainerTailscaleStatus{
		Version:      strings.TrimSpace(raw.Version),
		BackendState: backendState,
		NeedsAuth:    needsAuth,
	}

	if raw.Self != nil {
		status.Online = raw.Self.Online && (backendState == "" || strings.EqualFold(backendState, "Running"))
		status.Hostname = strings.TrimSpace(raw.Self.HostName)
		status.DNSName = strings.TrimSuffix(strings.TrimSpace(raw.Self.DNSName), ".")
		status.Relay = strings.TrimSpace(raw.Self.Relay)
		status.IsExitNode = raw.Self.ExitNodeOption || raw.Self.ExitNode
		if len(raw.Self.TailscaleIPs) > 0 {
			status.TailscaleIPs = append([]string(nil), raw.Self.TailscaleIPs...)
		}
		if len(raw.Self.PrimaryRoutes) > 0 {
			status.PrimaryRoutes = append([]string(nil), raw.Self.PrimaryRoutes...)
		}
		status.KeyExpired = raw.Self.Expired
		if raw.Self.KeyExpiry != nil && !raw.Self.KeyExpiry.IsZero() {
			expiry := raw.Self.KeyExpiry.UTC()
			status.KeyExpiry = &expiry
			remaining := expiry.Sub(now)
			if remaining <= 0 {
				status.KeyExpired = true
				zero := 0
				status.KeyExpiryDays = &zero
			} else {
				days := int(remaining / (24 * time.Hour))
				status.KeyExpiryDays = &days
			}
		}
	}

	if len(status.TailscaleIPs) == 0 && len(raw.TailscaleIPs) > 0 {
		status.TailscaleIPs = append([]string(nil), raw.TailscaleIPs...)
	}
	if status.Hostname == "" {
		status.Hostname = strings.TrimSpace(labels[tailscaleHostnameLabel])
	}

	if raw.ExitNodeStatus != nil {
		exitStatus := &dto.ContainerTailscaleExitNodeStatus{
			ID:     strings.TrimSpace(raw.ExitNodeStatus.ID),
			Online: raw.ExitNodeStatus.Online,
		}
		if len(raw.ExitNodeStatus.TailscaleIPs) > 0 {
			exitStatus.TailscaleIPs = append([]string(nil), raw.ExitNodeStatus.TailscaleIPs...)
		}
		status.ExitNodeStatus = exitStatus
	}

	magicDNSSuffix := strings.TrimSpace(raw.MagicDNSSuffix)
	if magicDNSSuffix == "" && raw.CurrentTailnet != nil {
		magicDNSSuffix = strings.TrimSpace(raw.CurrentTailnet.MagicDNSSuffix)
	}
	status.WebUIURL = resolveTailscaleWebUIURL(labels[tailscaleWebUILabel], status.DNSName, status.Hostname, magicDNSSuffix)

	return status, nil
}

// resolveTailscaleWebUIURL expands Unraid's Tailscale WebUI label placeholders
// ([hostname], [magicdns]) and validates that the resulting URL uses http or
// https with a non-empty host and no embedded credentials.
func resolveTailscaleWebUIURL(rawLabel, dnsName, hostname, magicDNSSuffix string) string {
	value := strings.Trim(rawLabel, " ")
	if value == "" {
		return ""
	}

	dnsName = strings.TrimSuffix(strings.TrimSpace(dnsName), ".")
	hostname = strings.TrimSpace(hostname)
	magicDNSSuffix = strings.Trim(strings.TrimSpace(magicDNSSuffix), ".")

	if strings.Contains(value, "[hostname][magicdns]") {
		fqdn := dnsName
		if fqdn == "" && hostname != "" && magicDNSSuffix != "" {
			fqdn = hostname + "." + magicDNSSuffix
		}
		if fqdn != "" {
			value = strings.ReplaceAll(value, "[hostname][magicdns]", fqdn)
		}
	}
	if strings.Contains(value, "[hostname]") && hostname != "" {
		value = strings.ReplaceAll(value, "[hostname]", hostname)
	}
	if strings.Contains(value, "[magicdns]") && magicDNSSuffix != "" {
		value = strings.ReplaceAll(value, "[magicdns]", "."+magicDNSSuffix)
	}

	return validateTailscaleWebUIURL(value)
}

func validateTailscaleWebUIURL(raw string) string {
	value := strings.Trim(raw, " ")
	if value == "" || len(value) > maxTailscaleURLLength ||
		strings.IndexFunc(value, unicode.IsControl) >= 0 ||
		strings.IndexFunc(value, unicode.IsSpace) >= 0 {
		return ""
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.User != nil || parsed.Opaque != "" {
		return ""
	}
	host := parsed.Hostname()
	if host == "" || strings.ContainsAny(host, "[]") {
		return ""
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	return value
}
