package lib

import (
	"strings"
	"testing"
)

func TestValidateUserScriptArgs(t *testing.T) {
	totalExceed := make([]string, 9)
	for i := range totalExceed {
		totalExceed[i] = strings.Repeat("x", 4000)
	}

	cases := []struct {
		name    string
		args    []string
		wantErr bool
	}{
		{name: "nil args", args: nil, wantErr: false},
		{name: "empty slice", args: []string{}, wantErr: false},
		{
			name:    "shell metacharacters and spaces allowed verbatim",
			args:    []string{"hello world", "--flag='quoted'", "$(whoami); rm -rf /", "`id`", "café-🚀", ""},
			wantErr: false,
		},
		{name: "exceeds count limit", args: make([]string, MaxUserScriptArgCount+1), wantErr: true},
		{name: "exceeds single arg byte limit", args: []string{strings.Repeat("a", MaxUserScriptArgBytes+1)}, wantErr: true},
		{name: "contains NUL byte", args: []string{"bad\x00arg"}, wantErr: true},
		{name: "invalid UTF-8 bytes", args: []string{string([]byte{0xff, 0xfe, 0xfd})}, wantErr: true},
		{name: "exceeds total bytes limit", args: totalExceed, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateUserScriptArgs(tc.args)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateUserScriptArgs() err = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}
