package diagnostics

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

func TestDiagnosticsBundleRedactsAuthTokensAndExcludesHashes(t *testing.T) {
	const (
		legacyAPIToken   = "legacy-api-token-supersecret-987654321"
		mcpConnectSecret = "mcp_connect_secret_0123456789abcdef0123456789" // pragma: allowlist secret
	)

	// Store tokens in the same temp directory used for LogsDir to prove even a
	// co-located tokens.json is never swept into the diagnostic archive.
	workDir := t.TempDir()
	store := domain.NewTokenStore(workDir)
	if err := store.Load(); err != nil {
		t.Fatalf("store.Load(): %v", err)
	}

	roTok, err := store.Create(domain.CreateTokenInput{Name: "grafana", Role: domain.AuthRoleReadOnly})
	if err != nil {
		t.Fatalf("Create(read_only): %v", err)
	}
	opTok, err := store.Create(domain.CreateTokenInput{
		Name:    "home-assistant",
		Role:    domain.AuthRoleOperator,
		Domains: []string{"docker", "vm"},
	})
	if err != nil {
		t.Fatalf("Create(operator): %v", err)
	}
	adminTok, err := store.Create(domain.CreateTokenInput{Name: "ops-admin", Role: domain.AuthRoleAdmin})
	if err != nil {
		t.Fatalf("Create(admin): %v", err)
	}

	tokens := []*domain.CreatedToken{roTok, opTok, adminTok}
	hashes := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		sum := sha256.Sum256([]byte(tok.Token))
		hashes = append(hashes, hex.EncodeToString(sum[:]))
	}

	// Confirm tokens.json on disk actually contains the SHA-256 hashes (non-vacuous).
	diskBytes, err := os.ReadFile(filepath.Join(workDir, domain.AuthTokensConfigFile))
	if err != nil {
		t.Fatalf("read tokens.json: %v", err)
	}
	for _, h := range hashes {
		if !strings.Contains(string(diskBytes), h) {
			t.Fatalf("expected tokens.json to contain hash %s", h)
		}
	}

	// Populate diagnostic.jsonl with messages and context carrying bearer/standalone tokens and token_hash.
	diagEntries := []dto.DiagnosticLogEntry{
		{
			Timestamp: time.Now().UTC().Format(time.RFC3339),
			Level:     "INFO",
			Service:   "api",
			Message:   "Rejected Authorization: Bearer " + roTok.Token + " on numa_node0=online",
			Context: map[string]any{
				"token":      opTok.Token,
				"api_token":  legacyAPIToken,
				"token_hash": hashes[0],
				"detail":     "standalone " + adminTok.Token + " in context string",
			},
		},
		{
			Timestamp: time.Now().UTC().Format(time.RFC3339),
			Level:     "WARNING",
			Service:   "auth",
			Message:   "Legacy credential Bearer " + legacyAPIToken + " and standalone " + opTok.Token,
		},
	}
	var diagLines bytes.Buffer
	for _, entry := range diagEntries {
		line, err := json.Marshal(entry)
		if err != nil {
			t.Fatalf("marshal diagnostic entry: %v", err)
		}
		diagLines.Write(line)
		diagLines.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(workDir, "diagnostic.jsonl"), diagLines.Bytes(), 0o600); err != nil {
		t.Fatalf("write diagnostic.jsonl: %v", err)
	}

	// Populate agent log with bearer headers and standalone uma_ tokens.
	agentLog := strings.Join([]string{
		"2026-12-30 INFO server started on numa_node0=online",
		"2026-12-30 DEBUG Authorization: Bearer " + adminTok.Token,
		"2026-12-30 DEBUG Authorization: Bearer " + legacyAPIToken,
		"2026-12-30 DEBUG accidental path token=" + roTok.Token + " and " + opTok.Token,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(workDir, "unraid-management-agent.log"), []byte(agentLog), 0o600); err != nil {
		t.Fatalf("write agent log: %v", err)
	}

	appCtx := &domain.Context{
		Config: domain.Config{
			Version:          "2026.12.30",
			Port:             8043,
			APIToken:         legacyAPIToken,
			MCPConnectSecret: mcpConnectSecret,
		},
		Hub:     domain.NewEventBus(16),
		LogsDir: workDir,
	}

	svc := NewBundleService(appCtx)
	bundle, err := svc.CollectDiagnostics(context.Background())
	if err != nil {
		t.Fatalf("CollectDiagnostics(): %v", err)
	}

	var archiveBuf bytes.Buffer
	if err := WriteArchive(&archiveBuf, bundle); err != nil {
		t.Fatalf("WriteArchive(): %v", err)
	}

	zr, err := zip.NewReader(bytes.NewReader(archiveBuf.Bytes()), int64(archiveBuf.Len()))
	if err != nil {
		t.Fatalf("zip.NewReader(): %v", err)
	}

	forbidden := []struct {
		label string
		value string
	}{
		{"legacy API_TOKEN", legacyAPIToken},
		{"MCP_CONNECT_SECRET", mcpConnectSecret},
		{"read_only plaintext token", roTok.Token},
		{"operator plaintext token", opTok.Token},
		{"admin plaintext token", adminTok.Token},
		{"read_only SHA-256 hash", hashes[0]},
		{"operator SHA-256 hash", hashes[1]},
		{"admin SHA-256 hash", hashes[2]},
	}

	sawDiagLog := false
	sawAgentLog := false
	sawNumaPreserved := false

	for _, f := range zr.File {
		if strings.Contains(strings.ToLower(f.Name), "tokens.json") {
			t.Errorf("diagnostics archive must never include tokens.json, found %q", f.Name)
		}

		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open zip entry %s: %v", f.Name, err)
		}
		data, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("read zip entry %s: %v", f.Name, err)
		}
		content := string(data)

		if f.Name == "logs/diagnostic.jsonl" {
			sawDiagLog = true
		}
		if f.Name == "logs/agent.log" {
			sawAgentLog = true
		}
		if strings.Contains(content, "numa_node0=online") {
			sawNumaPreserved = true
		}

		for _, item := range forbidden {
			if strings.Contains(content, item.value) {
				t.Errorf("zip entry %q leaked %s", f.Name, item.label)
			}
		}
	}

	if !sawDiagLog {
		t.Error("expected logs/diagnostic.jsonl in archive")
	}
	if !sawAgentLog {
		t.Error("expected logs/agent.log in archive")
	}
	if !sawNumaPreserved {
		t.Error("expected non-secret numa_node0=online content to be preserved in redacted logs")
	}
}
