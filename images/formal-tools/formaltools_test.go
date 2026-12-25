package formaltools

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func pins(t *testing.T, tool string) map[string]string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("pins", tool+".env"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
		if key, value, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(line, "#") {
			out[key] = value
		}
	}
	return out
}

func allTools(t *testing.T) []string {
	t.Helper()
	script, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^all_tools="([a-z -]+)"$`).FindSubmatch(script)
	if m == nil {
		t.Fatal("install.sh has no all_tools")
	}
	return strings.Fields(string(m[1]))
}

// Everything install.sh downloads is named by a version and a SHA-256, for every platform an image
// is built for, and npm's packages by the lock file's integrity hashes.
func TestFormalTools_EveryDownloadIsPinned(t *testing.T) {
	hash := regexp.MustCompile(`^[0-9a-f]{64}$`)
	onePerPlatform := []string{"SHA256_linux_amd64", "SHA256_linux_arm64", "SHA256_darwin_arm64"}
	keys := map[string][]string{
		"specify": {"SHA256"}, "apalache": {"SHA256"}, "tla": {"SHA256"},
		"lean": onePerPlatform, "ael": onePerPlatform, "quint-evaluator": onePerPlatform,
		"dafny": append([]string{"Z3_SHA256_linux_arm64"}, onePerPlatform...),
		"verus": append([]string{"RUSTUP_SHA256_linux_amd64", "RUSTUP_SHA256_linux_arm64", "RUSTUP_SHA256_darwin_arm64"}, onePerPlatform...),
	}
	for _, tool := range allTools(t) {
		if tool == "npm" {
			continue
		}
		want, ok := keys[tool]
		if !ok {
			t.Errorf("no pins expected for %s: add it here", tool)
		}
		got := pins(t, tool)
		if got["VERSION"] == "" {
			t.Errorf("%s has no VERSION", tool)
		}
		for _, key := range want {
			if !hash.MatchString(got[key]) {
				t.Errorf("%s: %s = %q, want a SHA-256", tool, key, got[key])
			}
		}
	}
	lock, err := os.ReadFile("npm/package-lock.json")
	if err != nil {
		t.Fatal(err)
	}
	resolved := strings.Count(string(lock), `"resolved": "https://registry.npmjs.org/`)
	if resolved == 0 || resolved != strings.Count(string(lock), `"resolved":`) || resolved != strings.Count(string(lock), `"integrity": "sha512-`) {
		t.Errorf("package-lock.json has a package from elsewhere or without an integrity hash")
	}
}

// The packages an advisory made grove force past what the tools ask for (package.json "overrides")
// stay at or above the fixed version in every copy the lock file installs.
func TestFormalTools_LockHasNoKnownVulnerableCopy(t *testing.T) {
	body, err := os.ReadFile("npm/package-lock.json")
	if err != nil {
		t.Fatal(err)
	}
	var lock struct {
		Packages map[string]struct{ Version string }
	}
	if err := json.Unmarshal(body, &lock); err != nil {
		t.Fatal(err)
	}
	fixed := map[string][3]int{"cross-spawn": {7, 1, 1}, "minimatch": {11, 0, 10}}
	seen := map[string]bool{}
	for path, p := range lock.Packages {
		name := path[strings.LastIndex(path, "/")+1:]
		want, ok := fixed[name]
		if !ok {
			continue
		}
		seen[name] = true
		var got [3]int
		if _, err := fmt.Sscanf(p.Version, "%d.%d.%d", &got[0], &got[1], &got[2]); err != nil {
			t.Fatalf("%s: version %q: %v", path, p.Version, err)
		}
		if slices.Compare(got[:], want[:]) < 0 {
			t.Errorf("%s is %s, vulnerable below %v", path, p.Version, want)
		}
	}
	if len(seen) != len(fixed) {
		t.Errorf("found only %v in the lock file: drop what is no longer installed", seen)
	}
}

// Both images install every tool and then prove each one runs.
func TestFormalTools_ImagesInstallAndVerifyEveryTool(t *testing.T) {
	docker, err := os.ReadFile("../runner/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	installed := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^RUN /opt/grove/formal-src/install\.sh (.+)$`).FindAllStringSubmatch(string(docker), -1) {
		for _, tool := range strings.Fields(m[1]) {
			installed[tool] = true
		}
	}
	for _, tool := range allTools(t) {
		if !installed[tool] {
			t.Errorf("images/runner/Dockerfile does not install %s", tool)
		}
	}
	packer, err := os.ReadFile("../macos-worker/macos-worker.pkr.hcl")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(packer), "/tmp/grove-formal-tools/install.sh all") {
		t.Error("the macOS image does not install every tool")
	}
	for name, body := range map[string]string{"runner": string(docker), "macos-worker": string(packer)} {
		if !strings.Contains(body, "/verify.sh") {
			t.Errorf("%s never runs verify.sh", name)
		}
	}
}

// installer is install.sh with pins of its own and a curl that serves one local file.
type installer struct {
	t                  *testing.T
	dir, prefix, serve string
}

func newInstaller(t *testing.T) *installer {
	t.Helper()
	if runtime.GOOS == "darwin" && runtime.GOARCH != "arm64" {
		t.Skip("no pins for this platform")
	}
	dir := t.TempDir()
	in := &installer{t: t, dir: dir, prefix: filepath.Join(dir, "prefix"), serve: filepath.Join(dir, "served")}
	script, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	in.write("src/install.sh", string(script))
	// The URL is the last argument; -o names the file.
	in.write("fake/curl", "#!/bin/sh\nwhile [ $# -gt 1 ]; do [ \"$1\" != -o ] || out=$2; shift; done\necho \"$1\" >>"+in.dir+"/fetched\nexec cp "+in.serve+" \"$out\"\n")
	return in
}

func (in *installer) write(name, body string) {
	in.t.Helper()
	path := filepath.Join(in.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		in.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		in.t.Fatal(err)
	}
}

func (in *installer) pin(version, content string) {
	sum := sha256.Sum256([]byte(content))
	in.write("src/pins/tla.env", "VERSION="+version+"\nSHA256="+hex.EncodeToString(sum[:])+"\n")
}

func (in *installer) run() (string, error) {
	cmd := exec.Command("bash", filepath.Join(in.dir, "src/install.sh"), "tla")
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(in.dir, "fake")+":"+os.Getenv("PATH"),
		"GROVE_FORMAL_PREFIX="+in.prefix, "GROVE_FORMAL_BIN="+filepath.Join(in.dir, "bin"))
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (in *installer) current() string {
	body, _ := os.ReadFile(filepath.Join(in.prefix, "tla/current/tla2tools.jar"))
	return string(body)
}

// A download that isn't the pinned bytes installs nothing and leaves the version that was there; the
// right bytes replace it; an installed version is not downloaded again.
func TestInstall_OnlyPinnedBytesReplaceATool(t *testing.T) {
	in := newInstaller(t)
	in.write("served", "one")
	in.pin("1", "one")
	if out, err := in.run(); err != nil || in.current() != "one" {
		t.Fatalf("first install: %v, current %q\n%s", err, in.current(), out)
	}

	in.pin("2", "two")
	in.write("served", "not two")
	out, err := in.run()
	if err == nil || !strings.Contains(out, "the pin says") {
		t.Fatalf("a wrong download was accepted: %v\n%s", err, out)
	}
	if in.current() != "one" {
		t.Fatalf("after a refused update current is %q, want the old version", in.current())
	}

	in.write("served", "two")
	if out, err := in.run(); err != nil || in.current() != "two" {
		t.Fatalf("update: %v, current %q\n%s", err, in.current(), out)
	}
	if _, err := os.Stat(filepath.Join(in.prefix, "tla/1")); !os.IsNotExist(err) {
		t.Errorf("the replaced version is still there: %v", err)
	}

	before, _ := os.ReadFile(filepath.Join(in.dir, "fetched"))
	if out, err := in.run(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if after, _ := os.ReadFile(filepath.Join(in.dir, "fetched")); string(after) != string(before) {
		t.Errorf("an installed version was downloaded again:\n%s", after)
	}
}

// update.py pins an archive only when its linux/amd64 hash is the one Specify's release names.
func TestUpdate_RefusesAnArchiveSpecifyDoesNotName(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	dir := t.TempDir()
	body, err := os.ReadFile("update.py")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "pins"), 0o755); err != nil {
		t.Fatal(err)
	}
	pin := filepath.Join(dir, "pins/tla.env")
	for path, text := range map[string]string{filepath.Join(dir, "update.py"): string(body), pin: "# why\nVERSION=1\nSHA256=aa\n"} {
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	repin := func(named string) (string, error) {
		cmd := exec.Command("python3", "-B", "-c", `import sys
sys.path.insert(0, sys.argv[1])
import update
update.download_hash = lambda url: "bb"
update.repin("tla", "2", {"SHA256": "https://example.invalid/x"}, ("SHA256", sys.argv[2]))`, dir, named)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := repin("cc"); err == nil || !strings.Contains(out, "Specify names cc") {
		t.Fatalf("a mismatched archive was pinned: %v\n%s", err, out)
	}
	if got, _ := os.ReadFile(pin); string(got) != "# why\nVERSION=1\nSHA256=aa\n" {
		t.Fatalf("a refused archive changed the pins:\n%s", got)
	}
	if out, err := repin("bb"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got, _ := os.ReadFile(pin); string(got) != "# why\nVERSION=2\nSHA256=bb\n" {
		t.Fatalf("pins = %s", got)
	}
}
