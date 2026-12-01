package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandleUserScriptExecuteValidationFailClosed(t *testing.T) {
	server, _ := setupTestServer()

	paddedOversize := append([]byte("{}"+strings.Repeat(" ", maxUserScriptRequestBodyBytes-2)), []byte("{bad")...)

	cases := []struct {
		name   string
		target string
		body   []byte
		want   int
	}{
		{
			name:   "invalid script name returns 400",
			target: "/api/v1/user-scripts/bad;script/execute",
			body:   []byte(`{"wait":true}`),
			want:   http.StatusBadRequest,
		},
		{
			name:   "oversized body (>1 MiB) returns 400 before decoding",
			target: "/api/v1/user-scripts/testscript/execute",
			body:   paddedOversize,
			want:   http.StatusBadRequest,
		},
		{
			name:   "invalid UTF-8 bytes in JSON body returns 400",
			target: "/api/v1/user-scripts/testscript/execute",
			body:   []byte("{\"wait\":true,\"args\":[\"\xff\xfe\"]}"),
			want:   http.StatusBadRequest,
		},
		{
			name:   "null element inside args array returns 400 instead of empty string",
			target: "/api/v1/user-scripts/testscript/execute",
			body:   []byte(`{"wait":true,"args":["a",null,"b"]}`),
			want:   http.StatusBadRequest,
		},
		{
			name:   "numeric element inside args array returns 400",
			target: "/api/v1/user-scripts/testscript/execute",
			body:   []byte(`{"wait":true,"args":[123]}`),
			want:   http.StatusBadRequest,
		},
		{
			name:   "unknown field fails closed with 400",
			target: "/api/v1/user-scripts/testscript/execute",
			body:   []byte(`{"wait":true,"unexpected":true}`),
			want:   http.StatusBadRequest,
		},
		{
			name:   "trailing JSON fails closed with 400",
			target: "/api/v1/user-scripts/testscript/execute",
			body:   []byte(`{"wait":true}{"extra":1}`),
			want:   http.StatusBadRequest,
		},
		{
			name:   "NUL byte in args returns 400",
			target: "/api/v1/user-scripts/testscript/execute",
			body:   []byte(`{"wait":true,"args":["ok","bad\u0000arg"]}`),
			want:   http.StatusBadRequest,
		},
		{
			name:   "too many args returns 400",
			target: "/api/v1/user-scripts/testscript/execute",
			body:   []byte(`{"wait":true,"args":["` + strings.Join(make([]string, 65), `","`) + `"]}`),
			want:   http.StatusBadRequest,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.target, bytes.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			server.router.ServeHTTP(rr, req)
			if rr.Code != tc.want {
				t.Fatalf("status = %d, want %d (body=%s)", rr.Code, tc.want, rr.Body.String())
			}
		})
	}
}

func TestDecodeUserScriptExecuteRequestOversizedDirect(t *testing.T) {
	oversized := bytes.Repeat([]byte("a"), maxUserScriptRequestBodyBytes+1)
	if _, err := decodeUserScriptExecuteRequest(bytes.NewReader(oversized)); err == nil || !strings.Contains(err.Error(), "exceeds maximum allowed size") {
		t.Fatalf("expected oversized body error, got %v", err)
	}
}
