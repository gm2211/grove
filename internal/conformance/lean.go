package conformance

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Lean is the executable built from spec/lean. CI sets GROVE_SPEC_BIN for
// conformance checks. The ordinary Go suite can run without a Lean install.
type Lean string

func LeanBinary(t *testing.T) Lean {
	t.Helper()
	path := os.Getenv("GROVE_SPEC_BIN")
	if path == "" {
		t.Skip("set GROVE_SPEC_BIN to the absolute path of .lake/build/bin/grove-spec (lake build at the repository root)")
	}
	return Lean(path)
}

// Ask sends every query to the same subprocess. Preserve empty final fields.
func (bin Lean) Ask(t *testing.T, queries []string) []string {
	t.Helper()
	if len(queries) == 0 {
		t.Fatal("empty Lean comparison")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, string(bin))
	cmd.Stdin = strings.NewReader(strings.Join(queries, "\n") + "\n")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("grove-spec: %v", err)
	}
	answers := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(answers) != len(queries) {
		t.Fatalf("grove-spec answered %d of %d queries", len(answers), len(queries))
	}
	return answers
}

// Compare checks all answers, including refusals. Never interpret a malformed
// request or a missing answer as a policy denial.
func (bin Lean) Compare(t *testing.T, queries, want []string) {
	t.Helper()
	if len(queries) != len(want) {
		t.Fatal("missing Go comparison")
	}
	for i, got := range bin.Ask(t, queries) {
		if got == "error" || got != want[i] {
			t.Fatalf("case %d %q: Go=%q Lean=%q", i, queries[i], want[i], got)
		}
	}
	t.Logf("%d Go and Lean results agree", len(queries))
}

func Bit(flag bool) string {
	if flag {
		return "1"
	}
	return "0"
}
