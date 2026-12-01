package lib

import (
	"strings"
	"testing"
)

func TestValidateUserScriptArgs(t *testing.T) {
	if err := ValidateUserScriptArgs(nil); err != nil {
		t.Fatalf("nil args should be valid: %v", err)
	}
	if err := ValidateUserScriptArgs([]string{}); err != nil {
		t.Fatalf("empty args should be valid: %v", err)
	}

	// Metacharacters, spaces, and quotes must all be valid since argv has zero shell expansion.
	valid := []string{"hello world", "--flag='quoted'", "$(whoami); rm -rf /", "`id`", "café-🚀", ""}
	if err := ValidateUserScriptArgs(valid); err != nil {
		t.Fatalf("valid positional args rejected: %v", err)
	}

	tooMany := make([]string, MaxUserScriptArgCount+1)
	if err := ValidateUserScriptArgs(tooMany); err == nil {
		t.Fatal("expected error for > MaxUserScriptArgCount")
	}

	tooLong := []string{strings.Repeat("a", MaxUserScriptArgBytes+1)}
	if err := ValidateUserScriptArgs(tooLong); err == nil {
		t.Fatal("expected error for arg exceeding MaxUserScriptArgBytes")
	}

	if err := ValidateUserScriptArgs([]string{"bad\x00arg"}); err == nil {
		t.Fatal("expected error for NUL byte in arg")
	}

	if err := ValidateUserScriptArgs([]string{string([]byte{0xff, 0xfe, 0xfd})}); err == nil {
		t.Fatal("expected error for invalid UTF-8 arg")
	}

	// Total bytes cap: 9 args of 4000 bytes = 36000 > 32768.
	totalExceed := make([]string, 9)
	for i := range totalExceed {
		totalExceed[i] = strings.Repeat("x", 4000)
	}
	if err := ValidateUserScriptArgs(totalExceed); err == nil {
		t.Fatal("expected error for total args exceeding MaxUserScriptTotalArgsBytes")
	}
}
