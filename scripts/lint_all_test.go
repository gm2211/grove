package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLintAllMarkersAndFailureExit(t *testing.T) {
	body, err := os.ReadFile("lint-all.sh")
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	for _, lang := range []string{"go", "typescript", "javascript", "python"} {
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
	for _, name := range []string{"golangci-lint", "ruff"} {
		path := filepath.Join(bin, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Version probe succeeds; the lint invocation fails.
	npx := "#!/bin/sh\ncase \"$*\" in\n*--version*) exit 0 ;;\n*) exit 1 ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(bin, "npx"), []byte(npx), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/bash", "lint-all.sh")
	cmd.Env = append(os.Environ(), "PATH="+bin)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected nonzero exit, output:\n%s", out)
	}
	if !strings.Contains(string(out), "golangci-lint findings") || !strings.Contains(string(out), "ruff findings") || !strings.Contains(string(out), "eslint findings") {
		t.Fatalf("missing finding lines:\n%s", out)
	}

	for _, name := range []string{"golangci-lint", "npx", "ruff"} {
		path := filepath.Join(bin, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ok := exec.Command("/bin/bash", "lint-all.sh")
	ok.Env = append(os.Environ(), "PATH="+bin)
	out, err = ok.CombinedOutput()
	if err != nil {
		t.Fatalf("clean linters should exit 0: %v\n%s", err, out)
	}
}
