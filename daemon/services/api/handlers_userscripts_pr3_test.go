package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandleUserScriptExecuteValidationFailClosed(t *testing.T) {
	server, _ := setupTestServer()

	cases := []struct {
		name   string
		target string
		body   string
		want   int
	}{
		{
			name:   "invalid script name returns 400",
			target: "/api/v1/user-scripts/bad;script/execute",
			body:   `{"wait":true}`,
			want:   http.StatusBadRequest,
		},
		{
			name:   "unknown field fails closed with 400",
			target: "/api/v1/user-scripts/testscript/execute",
			body:   `{"wait":true,"unexpected":true}`,
			want:   http.StatusBadRequest,
		},
		{
			name:   "trailing JSON fails closed with 400",
			target: "/api/v1/user-scripts/testscript/execute",
			body:   `{"wait":true}{"extra":1}`,
			want:   http.StatusBadRequest,
		},
		{
			name:   "NUL byte in args returns 400",
			target: "/api/v1/user-scripts/testscript/execute",
			body:   `{"wait":true,"args":["ok","bad\u0000arg"]}`,
			want:   http.StatusBadRequest,
		},
		{
			name:   "too many args returns 400",
			target: "/api/v1/user-scripts/testscript/execute",
			body:   `{"wait":true,"args":["` + strings.Join(make([]string, 65), `","`) + `"]}`,
			want:   http.StatusBadRequest,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.target, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			server.router.ServeHTTP(rr, req)
			if rr.Code != tc.want {
				t.Fatalf("status = %d, want %d (body=%s)", rr.Code, tc.want, rr.Body.String())
			}
		})
	}
}
