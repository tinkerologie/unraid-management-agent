package controllers

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
)

func encodeDockerLogFrame(streamType byte, payload string) []byte {
	hdr := make([]byte, 8)
	hdr[0] = streamType
	binary.BigEndian.PutUint32(hdr[4:8], uint32(len(payload)))
	return append(hdr, []byte(payload)...)
}

type fakeLogsEngine struct {
	tty        bool
	notFound   bool
	rawPayload []byte
	lastQuery  string
}

func (e *fakeLogsEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "/_ping") || r.URL.Path == "/version" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ApiVersion": "1.48"})
		return
	}
	if strings.HasSuffix(r.URL.Path, "/json") {
		w.Header().Set("Content-Type", "application/json")
		if e.notFound {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "No such container"})
			return
		}
		_ = json.NewEncoder(w).Encode(container.InspectResponse{
			ID:     "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789", // pragma: allowlist secret
			Name:   "/logger",
			Config: &container.Config{Tty: e.tty},
		})
		return
	}
	if strings.HasSuffix(r.URL.Path, "/logs") {
		e.lastQuery = r.URL.RawQuery
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(e.rawPayload)
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

func TestContainerLogsWindowPaginationAndFiltering(t *testing.T) {
	lines := []string{
		"2026-05-01T10:00:00.000000000Z early ignored",
		"2026-05-01T10:00:01.000000001Z req=abc first match",
		"2026-05-01T10:00:01.000000001Z req=zzz non match",
		"2026-05-01T10:00:01.000000001Z req=abc second same-ns match",
		"2026-05-01T10:00:01.000000001Z req=abc third same-ns match",
		"2026-05-01T10:00:02.500000000Z req=abc fourth match",
		"2026-05-01T10:00:05.000000000Z req=abc outside until",
	}
	var stream []byte
	for _, l := range lines {
		stream = append(stream, encodeDockerLogFrame(1, l+"\n")...)
	}

	engine := &fakeLogsEngine{rawPayload: stream}
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", srv.URL)

	dc := NewDockerController()
	baseOpts := ContainerLogsWindowOptions{
		Since:    "2026-05-01T10:00:00.500Z",
		Until:    "2026-05-01T10:00:03Z",
		Contains: "req=abc",
		Limit:    2,
	}

	// Page 1: lines 1 and 2
	page1, err := dc.ContainerLogsWindow(context.Background(), "logger", baseOpts)
	if err != nil {
		t.Fatalf("page1 failed: %v", err)
	}
	if !page1.Truncated || page1.NextCursor == "" || page1.LineCount != 2 {
		t.Fatalf("unexpected page1 metadata: %+v", page1)
	}
	wantP1 := "req=abc first match\nreq=abc second same-ns match\n"
	if page1.Logs != wantP1 {
		t.Fatalf("page1.Logs = %q, want %q", page1.Logs, wantP1)
	}

	// Page 2: continues on exact same nanosecond timestamp without duplicate or gap
	p2Opts := baseOpts
	p2Opts.Cursor = page1.NextCursor
	p2Opts.Timestamps = true
	page2, err := dc.ContainerLogsWindow(context.Background(), "logger", p2Opts)
	if err != nil {
		t.Fatalf("page2 failed: %v", err)
	}
	if page2.Truncated || page2.NextCursor != "" || page2.LineCount != 2 {
		t.Fatalf("unexpected page2 metadata: %+v", page2)
	}
	wantP2 := "2026-05-01T10:00:01.000000001Z req=abc third same-ns match\n2026-05-01T10:00:02.500000000Z req=abc fourth match\n"
	if page2.Logs != wantP2 {
		t.Fatalf("page2.Logs = %q, want %q", page2.Logs, wantP2)
	}

	// Cursor strictly after until returns empty cleanly
	pastCursor, err := encodeLogCursor(page2.Timestamp, 0)
	if err != nil {
		t.Fatal(err)
	}
	pastOpts := baseOpts
	pastOpts.Cursor = pastCursor
	emptyPage, err := dc.ContainerLogsWindow(context.Background(), "logger", pastOpts)
	if err != nil || emptyPage.LineCount != 0 || emptyPage.Logs != "" {
		t.Fatalf("expected empty page for cursor > until, got %+v err=%v", emptyPage, err)
	}
}

func TestContainerLogsWindowReadCapPreservesCursorAndExcludesPartialLine(t *testing.T) {
	fullPayload := "2026-05-01T10:00:01Z first other\n" +
		"2026-05-01T10:00:02Z needle match\n" +
		"2026-05-01T10:00:03Z incomplete-needle-line\n"
	// Set cap so it cuts inside the 3rd line after line 2's newline.
	cutAt := int64(strings.Index(fullPayload, "2026-05-01T10:00:03Z") + 10)

	engine := &fakeLogsEngine{tty: true, rawPayload: []byte(fullPayload)}
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", srv.URL)

	dc := NewDockerController()
	dc.logWindowMaxBytes = cutAt

	res, err := dc.ContainerLogsWindow(context.Background(), "logger", ContainerLogsWindowOptions{
		Contains: "needle",
		Limit:    10,
	})
	if err != nil {
		t.Fatalf("ContainerLogsWindow failed: %v", err)
	}
	if !res.Truncated || res.NextCursor == "" {
		t.Fatalf("expected Truncated=true and non-empty NextCursor when read cap hit, got %+v", res)
	}
	if res.LineCount != 1 || res.Logs != "needle match\n" {
		t.Fatalf("partial clipped line should be excluded, got %+v", res)
	}

	// Page 2 with full buffer continues smoothly to the complete 3rd line without duplicates.
	dc.logWindowMaxBytes = 0
	page2, err := dc.ContainerLogsWindow(context.Background(), "logger", ContainerLogsWindowOptions{
		Contains: "needle",
		Cursor:   res.NextCursor,
		Limit:    10,
	})
	if err != nil {
		t.Fatalf("page2 failed: %v", err)
	}
	if page2.Truncated || page2.NextCursor != "" || page2.LineCount != 1 || page2.Logs != "incomplete-needle-line\n" {
		t.Fatalf("unexpected page2 after read cap: %+v", page2)
	}

	// Non-advancing read cap at same timestamp must fail rather than returning the same cursor forever.
	dc.logWindowMaxBytes = int64(len("2026-05-01T10:00:01Z needle only\n"))
	engine.rawPayload = []byte("2026-05-01T10:00:01Z needle only\n2026-05-01T10:00:01Z trailing-overflow\n")
	p1Stall, err := dc.ContainerLogsWindow(context.Background(), "logger", ContainerLogsWindowOptions{
		Contains: "needle",
		Limit:    10,
	})
	if err != nil || p1Stall.NextCursor == "" {
		t.Fatalf("expected initial capped cursor, got %+v err=%v", p1Stall, err)
	}
	if _, err := dc.ContainerLogsWindow(context.Background(), "logger", ContainerLogsWindowOptions{
		Contains: "needle",
		Cursor:   p1Stall.NextCursor,
		Limit:    10,
	}); err == nil || !strings.Contains(err.Error(), "before advancing past cursor") {
		t.Fatalf("expected non-advancing cursor error, got %v", err)
	}
}

func TestContainerLogsWindowCancelledContext(t *testing.T) {
	engine := &fakeLogsEngine{tty: true, rawPayload: []byte("2026-05-01T10:00:01Z ok\n")}
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", srv.URL)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := NewDockerController().ContainerLogsWindow(ctx, "logger", ContainerLogsWindowOptions{Limit: 10}); err == nil {
		t.Fatal("expected error for canceled context")
	}
}

func TestContainerLogsWindowTTYAndEdgeValidation(t *testing.T) {
	ttyPayload := "2026-05-01T10:00:01Z line1\ncontinuation\n"
	engine := &fakeLogsEngine{tty: true, rawPayload: []byte(ttyPayload)}
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", srv.URL)

	dc := NewDockerController()
	res, err := dc.ContainerLogsWindow(context.Background(), "logger", ContainerLogsWindowOptions{Limit: 99999})
	if err != nil {
		t.Fatalf("TTY logs failed: %v", err)
	}
	if res.LineCount != 2 || res.Logs != "line1\ncontinuation\n" {
		t.Fatalf("unexpected TTY result: %+v", res)
	}

	badCases := []struct {
		ref  string
		opts ContainerLogsWindowOptions
	}{
		{"../bad", ContainerLogsWindowOptions{Limit: 10}},
		{"logger", ContainerLogsWindowOptions{Contains: strings.Repeat("x", 513)}},
		{"logger", ContainerLogsWindowOptions{Since: "not-a-timestamp"}},
		{"logger", ContainerLogsWindowOptions{Until: "not-a-timestamp"}},
		{"logger", ContainerLogsWindowOptions{Since: "2026-05-01T12:00:00Z", Until: "2026-05-01T11:00:00Z"}},
		{"logger", ContainerLogsWindowOptions{Cursor: "%%%bad-base64%%%"}},
	}
	for _, tc := range badCases {
		if _, err := dc.ContainerLogsWindow(context.Background(), tc.ref, tc.opts); err == nil {
			t.Errorf("expected validation error for ref=%q opts=%+v", tc.ref, tc.opts)
		}
	}

	engine.notFound = true
	if _, err := dc.ContainerLogsWindow(context.Background(), "missing", ContainerLogsWindowOptions{Limit: 10}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not found error, got %v", err)
	}

	badCursors := []string{
		strings.Repeat("a", 513),
		base64.RawURLEncoding.EncodeToString([]byte(`{"ts":"2026-05-01T10:00:00Z","skip":0,"extra":1}`)),
		base64.RawURLEncoding.EncodeToString([]byte(`{"ts":"2026-05-01T10:00:00Z","skip":0}{}`)),
		base64.RawURLEncoding.EncodeToString([]byte(`{"ts":"","skip":-1}`)),
		base64.RawURLEncoding.EncodeToString([]byte(`{"ts":"not-a-ts","skip":0}`)),
	}
	for _, c := range badCursors {
		if _, _, err := decodeLogCursor(c); err == nil {
			t.Errorf("decodeLogCursor(%q) expected error", c)
		}
	}
}

func TestDecodeDockerLogsRemovesRepeatedTimestamps(t *testing.T) {
	const ts1, ts2 = "2026-07-04T10:00:00.000000001Z ", "2026-07-04T10:00:00.000000002Z "
	part := strings.Repeat("x", dockerPartialLineBytes)
	frames := func(payloads ...string) []byte {
		var raw []byte
		for _, p := range payloads {
			raw = append(raw, encodeDockerLogFrame(1, p)...)
		}
		return raw
	}
	split := frames(ts1+part, ts2+part, ts2+"tail\n", ts2+"next\n")

	tests := []struct {
		name            string
		raw             []byte
		tty, timestamps bool
		want            string
	}{
		{"split line keeps its first timestamp", split, false, true, ts1 + part + part + "tail\n" + ts2 + "next\n"},
		{"without timestamps the text is untouched", frames(part, ts2+"tail\n"), false, false, part + ts2 + "tail\n"},
		{
			"another stream does not end the line",
			slices.Concat(encodeDockerLogFrame(1, ts1+part), encodeDockerLogFrame(2, ts2+"err\n"), encodeDockerLogFrame(1, ts2+"tail\n")),
			false, true, ts1 + part + ts2 + "err\n" + "tail\n",
		},
		{"tty", []byte(ts1 + part + ts1 + "tail\n" + ts2 + "next\n"), true, true, ts1 + part + "tail\n" + ts2 + "next\n"},
		{"tty without timestamps", []byte(ts1 + part + ts1), true, false, ts1 + part + ts1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := decodeDockerLogs(tt.raw, tt.tty, tt.timestamps); got != tt.want {
				t.Errorf("got %d bytes, want %d", len(got), len(tt.want))
			}
		})
	}
}
