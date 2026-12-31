package collectors

import (
	"errors"
	"testing"
)

// Unraid's rc scripts load ident.cfg with the shell's `source`, so a value
// holding $ or a backtick would run as a command inside the double quotes.
func TestValidateBootConfigValueRejectsShellSubstitution(t *testing.T) {
	for _, value := range []string{"$(touch /tmp/x)", "`id`", "$HOME"} {
		if err := validateBootConfigValue("COMMENT", value); !errors.Is(err, ErrInvalidBootConfigValue) {
			t.Errorf("validateBootConfigValue(%q) = %v, want ErrInvalidBootConfigValue", value, err)
		}
	}
}
