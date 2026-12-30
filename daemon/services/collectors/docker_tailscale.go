package collectors

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	cerrdefs "github.com/containerd/errdefs"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

const (
	tailscaleHostnameLabel = "net.unraid.docker.tailscale.hostname"
	tailscaleWebUILabel    = "net.unraid.docker.tailscale.webui"
	tailscaleStateDirEnv   = "TAILSCALE_STATE_DIR="

	tailscaleCacheTTL       = 60 * time.Second
	tailscaleExecTimeout    = 3 * time.Second
	tailscaleMaxConcurrency = 4
	maxTailscaleStdoutBytes = 1 << 20 // 1 MiB stdout cap
	maxTailscaleStreamBytes = 2 << 20 // 2 MiB total multiplexed stream cap
	maxTailscaleFieldLen    = 256
	maxTailscaleSliceLen    = 64
	maxTailscaleDNSLen      = 253
)

// abandonedExecError reports a failed probe whose process may still be running in
// the container: Docker cannot kill an exec.
type abandonedExecError struct {
	execID string
	err    error
}

func (e *abandonedExecError) Error() string { return e.err.Error() }
func (e *abandonedExecError) Unwrap() error { return e.err }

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
	abandoned      map[string]string // container ID -> exec ID of a timed-out probe
	ttl            time.Duration
	execTimeout    time.Duration
	maxConcurrency int
	now            func() time.Time
	execFn         tailscaleExecFunc
	execRunning    func(ctx context.Context, cli *client.Client, execID string) bool
}

func newTailscaleProber() *tailscaleProber {
	return &tailscaleProber{
		cache:          make(map[string]tailscaleCacheEntry),
		abandoned:      make(map[string]string),
		ttl:            tailscaleCacheTTL,
		execTimeout:    tailscaleExecTimeout,
		maxConcurrency: tailscaleMaxConcurrency,
		now:            time.Now,
		execFn:         execTailscaleStatus,
		execRunning:    tailscaleExecRunning,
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

	p.forgetFinishedProbes(ctx, cli, activeIDs)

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
			defer func() {
				if r := recover(); r != nil {
					logger.LogPanicWithStack("Docker Tailscale probe", r)
				}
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

// forgetFinishedProbes drops abandoned probes of containers that are no longer
// probed. A paused container keeps its entry because its processes still exist.
func (p *tailscaleProber) forgetFinishedProbes(ctx context.Context, cli *client.Client, activeIDs map[string]struct{}) {
	p.mu.Lock()
	inactive := maps.Clone(p.abandoned)
	p.mu.Unlock()
	maps.DeleteFunc(inactive, func(id, _ string) bool {
		_, active := activeIDs[id]
		return active
	})
	if len(inactive) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, tailscaleExecTimeout)
	defer cancel()
	for id, execID := range inactive {
		if p.execRunning(ctx, cli, execID) {
			continue
		}
		p.mu.Lock()
		if p.abandoned[id] == execID {
			delete(p.abandoned, id)
		}
		p.mu.Unlock()
	}
}

func (p *tailscaleProber) probeOne(ctx context.Context, cli *client.Client, target tailscaleProbeTarget) (*dto.ContainerTailscaleStatus, bool) {
	timeout := p.execTimeout
	if timeout <= 0 {
		timeout = tailscaleExecTimeout
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	id := target.cont.FullID
	p.mu.Lock()
	execID := p.abandoned[id]
	p.mu.Unlock()
	if execID != "" && p.execRunning(execCtx, cli, execID) {
		logger.Debug("Docker Tailscale probe skipped for container %s: the previous one is still running", target.cont.ID)
		return &dto.ContainerTailscaleStatus{Online: false}, false
	}

	out, err := p.execFn(execCtx, cli, id)
	var abandonedErr *abandonedExecError
	p.mu.Lock()
	if errors.As(err, &abandonedErr) {
		p.abandoned[id] = abandonedErr.execID
	} else {
		delete(p.abandoned, id)
	}
	p.mu.Unlock()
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

// tailscaleExecRunning reports whether an exec's process may still run. Docker
// forgets an exec when its container restarts; any other inspect error leaves the
// state unknown, so the process counts as running.
func tailscaleExecRunning(ctx context.Context, cli *client.Client, execID string) bool {
	res, err := cli.ExecInspect(ctx, execID, client.ExecInspectOptions{})
	if err != nil {
		return !cerrdefs.IsNotFound(err)
	}
	return res.Running
}

func execTailscaleStatus(ctx context.Context, cli *client.Client, containerID string) (out []byte, err error) {
	if cli == nil {
		return nil, errors.New("docker client is nil")
	}

	execResp, err := cli.ExecCreate(ctx, containerID, client.ExecCreateOptions{
		Cmd:          []string{"tailscale", "status", "--json", "--peers=false"},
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
	// From here on the process may outlive a failed probe.
	defer func() {
		if err != nil {
			err = &abandonedExecError{execID: execResp.ID, err: err}
		}
	}()

	attachResp, err := cli.ExecAttach(ctx, execResp.ID, client.ExecAttachOptions{
		TTY: false,
	})
	if err != nil {
		return nil, fmt.Errorf("attach tailscale exec: %w", err)
	}
	defer attachResp.Close()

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

	backendState := sanitizeTailscaleField(raw.BackendState, maxTailscaleFieldLen)
	needsAuth := strings.TrimSpace(raw.AuthURL) != "" ||
		strings.EqualFold(backendState, "NeedsLogin") ||
		strings.EqualFold(backendState, "NeedsMachineAuth")

	status := &dto.ContainerTailscaleStatus{
		Version:      sanitizeTailscaleField(raw.Version, maxTailscaleFieldLen),
		BackendState: backendState,
		NeedsAuth:    needsAuth,
	}

	rawDNSName := ""
	rawHostName := ""
	if raw.Self != nil {
		rawDNSName = raw.Self.DNSName
		rawHostName = raw.Self.HostName
		status.Online = raw.Self.Online && (backendState == "" || strings.EqualFold(backendState, "Running"))
		status.Hostname = sanitizeTailscaleField(raw.Self.HostName, maxTailscaleFieldLen)
		status.DNSName = strings.TrimSuffix(sanitizeTailscaleField(raw.Self.DNSName, maxTailscaleFieldLen), ".")
		status.Relay = sanitizeTailscaleField(raw.Self.Relay, maxTailscaleFieldLen)
		status.IsExitNode = raw.Self.ExitNodeOption || raw.Self.ExitNode
		status.TailscaleIPs = sanitizeTailscaleIPs(raw.Self.TailscaleIPs)
		status.PrimaryRoutes = sanitizeTailscalePrefixes(raw.Self.PrimaryRoutes)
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
		status.TailscaleIPs = sanitizeTailscaleIPs(raw.TailscaleIPs)
	}
	if status.Hostname == "" {
		status.Hostname = sanitizeTailscaleField(labels[tailscaleHostnameLabel], maxTailscaleFieldLen)
	}
	if strings.TrimSpace(rawHostName) == "" {
		rawHostName = labels[tailscaleHostnameLabel]
	}

	if raw.ExitNodeStatus != nil {
		exitStatus := &dto.ContainerTailscaleExitNodeStatus{
			ID:           sanitizeTailscaleField(raw.ExitNodeStatus.ID, maxTailscaleFieldLen),
			Online:       raw.ExitNodeStatus.Online,
			TailscaleIPs: sanitizeTailscaleExitNodeIPs(raw.ExitNodeStatus.TailscaleIPs),
		}
		status.ExitNodeStatus = exitStatus
	}

	magicDNSSuffix := raw.MagicDNSSuffix
	if strings.TrimSpace(magicDNSSuffix) == "" && raw.CurrentTailnet != nil {
		magicDNSSuffix = raw.CurrentTailnet.MagicDNSSuffix
	}
	status.WebUIURL = resolveTailscaleWebUIURL(labels[tailscaleWebUILabel], rawDNSName, rawHostName, magicDNSSuffix)

	return status, nil
}

// sanitizeTailscaleField trims whitespace, removes Unicode control characters,
// and bounds the resulting UTF-8 string to maxBytes without splitting runes.
func sanitizeTailscaleField(raw string, maxBytes int) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, trimmed)
	cleaned = strings.TrimSpace(cleaned)
	if len(cleaned) <= maxBytes {
		return cleaned
	}
	// Truncate on a valid UTF-8 rune boundary.
	end := maxBytes
	for end > 0 && !utf8.RuneStart(cleaned[end]) {
		end--
	}
	return cleaned[:end]
}

func sanitizeTailscaleIPs(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	var out []string
	for _, entry := range raw {
		if len(out) >= maxTailscaleSliceLen {
			break
		}
		trimmed := strings.TrimSpace(entry)
		if addr, err := netip.ParseAddr(trimmed); err == nil {
			out = append(out, addr.String())
		}
	}
	return out
}

func sanitizeTailscalePrefixes(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	var out []string
	for _, entry := range raw {
		if len(out) >= maxTailscaleSliceLen {
			break
		}
		trimmed := strings.TrimSpace(entry)
		if prefix, err := netip.ParsePrefix(trimmed); err == nil {
			out = append(out, prefix.String())
		}
	}
	return out
}

func sanitizeTailscaleExitNodeIPs(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	var out []string
	for _, entry := range raw {
		if len(out) >= maxTailscaleSliceLen {
			break
		}
		trimmed := strings.TrimSpace(entry)
		if prefix, err := netip.ParsePrefix(trimmed); err == nil {
			out = append(out, prefix.String())
		} else if addr, err := netip.ParseAddr(trimmed); err == nil {
			out = append(out, addr.String())
		}
	}
	return out
}

// isValidTailscaleDNSName validates a DNS hostname or MagicDNS suffix strictly
// as RFC-1123 dot-separated labels (ASCII alphanumeric and '-', no leading or
// trailing '.'/'-', no '..', no '/', '?', '#', '@', ':', '\', whitespace, or
// control characters).
func isValidTailscaleDNSName(s string) bool {
	if s == "" || len(s) > maxTailscaleDNSLen {
		return false
	}
	if strings.HasPrefix(s, ".") || strings.HasSuffix(s, ".") || strings.Contains(s, "..") {
		return false
	}
	for label := range strings.SplitSeq(s, ".") {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			ch := label[i]
			isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')
			if !isAlphaNum && ch != '-' {
				return false
			}
		}
	}
	return true
}

// resolveTailscaleWebUIURL expands Unraid's Tailscale WebUI label placeholders
// ([hostname], [magicdns]) after strictly validating DNS substitution inputs,
// and validates the resulting URL with validateContainerHTTPURL.
func resolveTailscaleWebUIURL(rawLabel, dnsName, hostname, magicDNSSuffix string) string {
	value := strings.Trim(rawLabel, " ")
	if value == "" {
		return ""
	}

	dnsName = strings.TrimSuffix(strings.Trim(dnsName, " "), ".")
	hostname = strings.Trim(hostname, " ")
	magicDNSSuffix = strings.Trim(strings.Trim(magicDNSSuffix, " "), ".")

	if strings.Contains(value, "[hostname][magicdns]") {
		var fqdn string
		switch {
		case dnsName != "":
			if !isValidTailscaleDNSName(dnsName) {
				return ""
			}
			fqdn = dnsName
		case hostname != "" && magicDNSSuffix != "":
			if !isValidTailscaleDNSName(hostname) || !isValidTailscaleDNSName(magicDNSSuffix) {
				return ""
			}
			fqdn = hostname + "." + magicDNSSuffix
		default:
			return ""
		}
		value = strings.ReplaceAll(value, "[hostname][magicdns]", fqdn)
	}
	if strings.Contains(value, "[hostname]") {
		if !isValidTailscaleDNSName(hostname) {
			return ""
		}
		value = strings.ReplaceAll(value, "[hostname]", hostname)
	}
	if strings.Contains(value, "[magicdns]") {
		if !isValidTailscaleDNSName(magicDNSSuffix) {
			return ""
		}
		value = strings.ReplaceAll(value, "[magicdns]", "."+magicDNSSuffix)
	}

	return validateContainerHTTPURL(value)
}
