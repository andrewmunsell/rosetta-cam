package rosettacam_test

import (
	"strings"
	"testing"

	rc "rosettacam"
)

func TestValidID(t *testing.T) {
	for _, s := range []string{"1", "Back_Yard-3", strings.Repeat("x", 64)} {
		if !rc.ValidID(s) {
			t.Errorf("rejected %q", s)
		}
	}
	for _, s := range []string{"", ".", "../escape", "-flag", "a/b", "hello world", "id\n", strings.Repeat("x", 65)} {
		if rc.ValidID(s) {
			t.Errorf("accepted %q", s)
		}
	}
}
