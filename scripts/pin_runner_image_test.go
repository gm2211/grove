package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// pin-runner-image.sh writes the digest the registry has for that commit's image, and nothing when
// there is none yet.
func TestPinRunnerImage_WritesOnlyAPushedDigest(t *testing.T) {
	for _, tool := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	script, err := os.ReadFile("pin-runner-image.sh")
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile("../internal/dispatch/nomadjobs.go")
	if err != nil {
		t.Fatal(err)
	}
	commit, digest := strings.Repeat("ab", 20), "sha256:"+strings.Repeat("0f", 32)
	for _, pushed := range []bool{true, false} {
		dir := t.TempDir()
		head := "exit 22"
		if pushed {
			head = `printf 'HTTP/2 200\r\nDocker-Content-Digest: ` + digest + `\r\n'`
		}
		target := filepath.Join(dir, "internal/dispatch/nomadjobs.go")
		for path, body := range map[string]string{
			filepath.Join(dir, "scripts/pin-runner-image.sh"): string(script),
			target:                          string(source),
			filepath.Join(dir, "fake/curl"): "#!/bin/sh\ncase \"$*\" in\n*/token?*) echo '{\"token\":\"t\"}' ;;\n*/manifests/sha-" + commit + ") " + head + " ;;\n*) exit 3 ;;\nesac\n",
		} {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("bash", filepath.Join(dir, "scripts/pin-runner-image.sh"), commit)
		cmd.Env = append(os.Environ(), "PATH="+filepath.Join(dir, "fake")+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		got, readErr := os.ReadFile(target)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if !pushed {
			if err == nil || string(got) != string(source) {
				t.Errorf("no image: err %v, file changed %v\n%s", err, string(got) != string(source), out)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		for _, want := range []string{
			`const DefaultRunnerImage = "ghcr.io/gm2211/grove-runner@` + digest + `"`, "// pushed as sha-abababa.",
		} {
			if !strings.Contains(string(got), want) {
				t.Errorf("nomadjobs.go lacks %q", want)
			}
		}
	}
}
