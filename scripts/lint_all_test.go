package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestLintAllMarkersAndFailureExit(t *testing.T) {
	body, err := os.ReadFile("lint-all.sh")
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	for _, lang := range []string{"go", "typescript", "javascript", "python", "swift"} {
		begin := "# argos:lint:" + lang + " begin"
		end := "# argos:lint:" + lang + " end"
		if !strings.Contains(text, begin) || !strings.Contains(text, end) {
			t.Fatalf("missing marker fence for %s", lang)
		}
	}
	if !strings.Contains(text, "# argos:lint-all v1") {
		t.Fatal("missing managed header")
	}
	info, err := os.Stat("lint-all.sh")
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&0o111 == 0 {
		t.Fatal("lint-all.sh is not executable")
	}

	bin := t.TempDir()
	write := func(name string, code int) string {
		path := filepath.Join(bin, name)
		body := "#!/bin/sh\nexit " + strconv.Itoa(code) + "\n"
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	run := func(code int) (string, error) {
		gl := write("golangci-lint", code)
		es := write("eslint", code)
		write("ruff", code)
		write("swiftlint", code)
		cmd := exec.Command("/bin/bash", "lint-all.sh")
		cmd.Env = append(os.Environ(), "GROVE_GOLANGCI_LINT="+gl, "GROVE_ESLINT="+es, "PATH="+bin+":/usr/bin:/bin")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	out, err := run(1)
	if err == nil {
		t.Fatalf("expected nonzero exit, output:\n%s", out)
	}
	for _, want := range []string{"golangci-lint findings", "ruff findings", "eslint findings", "swiftlint findings"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q:\n%s", want, out)
		}
	}
	if out, err = run(0); err != nil {
		t.Fatalf("clean linters should exit 0: %v\n%s", err, out)
	}

	// go present but the pinned golangci-lint won't build: a failure, never a silent skip.
	os.Remove(filepath.Join(bin, "golangci-lint"))
	write("go", 1)
	es := write("eslint", 0)
	write("ruff", 0)
	cmd := exec.Command("/bin/bash", "lint-all.sh")
	cmd.Env = append(os.Environ(), "GROVE_GOLANGCI_LINT=", "GROVE_ESLINT="+es, "PATH="+bin+":/usr/bin:/bin")
	b, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(b), "could not build the pinned golangci-lint") {
		t.Fatalf("a pinned golangci-lint that fails to build must fail lint-all: %v\n%s", err, b)
	}
}
