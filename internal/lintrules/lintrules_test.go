// Package lintrules tests the rules in .golangci.yml: each must catch what it is there to catch.
package lintrules

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
)

// golangciLint is the linter CI and scripts/check.sh run: GROVE_GOLANGCI_LINT, else on PATH.
func golangciLint(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("GROVE_GOLANGCI_LINT"); p != "" {
		return p
	}
	p, err := exec.LookPath("golangci-lint")
	if err != nil {
		t.Skip("golangci-lint not installed (CI installs it; set GROVE_GOLANGCI_LINT)")
	}
	return p
}

func lint(t *testing.T, pkg string) (out string, failed bool) {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(golangciLint(t), "run", "--config", filepath.Join(root, ".golangci.yml"),
		"--output.text.path=stdout", "--show-stats=false", "./internal/lintrules/testdata/"+pkg)
	cmd.Dir = root
	b, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return string(b), false
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		return string(b), true
	}
	t.Fatalf("golangci-lint: %v\n%s", err, b)
	return "", false
}

// F7: an Orchard VM delete anywhere but fleet.RemoveVM is a lint error, called on orchard.Client,
// on a narrower interface of the caller's own, or taken as a method value; going through
// fleet.RemoveVM is not.
func TestLintRule_ForbidsDeleteVMOutsideRemoveVM(t *testing.T) {
	out, failed := lint(t, "forbidden")
	var lines []string
	for _, m := range regexp.MustCompile(`forbidden\.go:(\d+):\d+: use of .*\(forbidigo\)`).FindAllStringSubmatch(out, -1) {
		lines = append(lines, m[1])
	}
	if !failed || !slices.Equal(lines, []string{"16", "18", "20"}) {
		t.Fatalf("want forbidigo findings on lines 16, 18 and 20, got %v (failed %v):\n%s", lines, failed, out)
	}

	if out, failed := lint(t, "allowed"); failed {
		t.Fatalf("fleet.RemoveVM is the allowed way:\n%s", out)
	}
}
