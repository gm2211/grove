package cli

import (
	"io"
	"strings"
	"testing"
)

// An unanswered question is no: on 2026-12-06 an agent ran `grove doctor` from a shell whose
// stdin looked like a terminal but held nothing, and doctor took the empty read as the default
// yes and re-ran the worker install.
func TestAskYes_EOFIsNo(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"", false},  // EOF, nobody answered
		{"\n", true}, // Return: the default
		{"y\n", true},
		{"yes", true}, // typed answer, then EOF
		{"n\n", false},
		{"no\n", false},
	}
	for _, c := range cases {
		if got := askYes(strings.NewReader(c.in), io.Discard, "Fix it? [Y/n] "); got != c.want {
			t.Errorf("askYes(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}
