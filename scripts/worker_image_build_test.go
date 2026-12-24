package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// build-worker-nomad.sh builds with the Go it pins whatever Go the Mac has: it asks that Go for the
// pinned toolchain, checked against sum.golang.org whatever the Mac's own Go settings say, and stops
// before downloading anything when it gets another.
func TestBuildWorkerNomad_UsesItsPinnedGo(t *testing.T) {
	for _, tool := range []string{"bash", "shasum"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	script, err := os.ReadFile("build-worker-nomad.sh")
	if err != nil {
		t.Fatal(err)
	}
	const patch = "images/macos-worker/patches/nomad-darwin-single-perflevel.patch"
	patchText, err := os.ReadFile("../" + patch)
	if err != nil {
		t.Fatal(err)
	}
	for _, fetches := range []bool{true, false} {
		dir := t.TempDir()
		version := "go1.99.0"
		if fetches {
			version = "${GOTOOLCHAIN:-go1.99.0}"
		}
		for path, body := range map[string]string{
			"scripts/build-worker-nomad.sh": string(script),
			patch:                           string(patchText),
			"fake/uname":                    "#!/bin/sh\n[ \"$1\" = -s ] && echo Darwin || echo arm64\n",
			"fake/go":                       "#!/bin/sh\ncase \"$2\" in\nGOVERSION) echo \"" + version + "\" ;;\nGOOS) echo darwin ;;\nGOARCH) echo arm64 ;;\nesac\n",
			"fake/curl":                     "#!/bin/sh\necho \"downloads with $GOTOOLCHAIN from $GOPROXY checked by $GOSUMDB, GOENV=$GOENV, skipping [$GONOSUMDB$GOPRIVATE$GOINSECURE$GOFLAGS]\" >&2\nexit 22\n",
		} {
			path = filepath.Join(dir, path)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("bash", filepath.Join(dir, "scripts/build-worker-nomad.sh"))
		cmd.Env = append(os.Environ(), "PATH="+filepath.Join(dir, "fake")+":"+os.Getenv("PATH"), "TMPDIR="+dir,
			"GOPROXY=direct", "GOSUMDB=off", "GONOSUMDB=*", "GOPRIVATE=*", "GOINSECURE=*", "GOFLAGS=-insecure")
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("the fake download can't have built anything:\n%s", out)
		}
		if got := strings.Contains(string(out), "downloads with go1."); got != fetches {
			t.Errorf("Go fetches the pinned toolchain = %v, but reached the download = %v:\n%s", fetches, got, out)
		}
		const checked = "from https://proxy.golang.org checked by sum.golang.org, GOENV=off, skipping []"
		if fetches && !strings.Contains(string(out), checked) {
			t.Errorf("this Mac's Go settings reach the toolchain's download:\n%s", out)
		}
		if !fetches && !strings.Contains(string(out), "found go1.99.0") {
			t.Errorf("the refusal doesn't name the Go it found:\n%s", out)
		}
	}
}

// Both host-side passes over a stopped VM's disk mount it with noowners. Without it macOS hides the
// files only the guest's root may read, and the scan says clean without having read them.
func TestTartVMScan_ReadsRootOnlyFiles(t *testing.T) {
	mount := regexp.MustCompile(`(?m)^/sbin/mount_apfs -o (\S+) `)
	for name, want := range map[string]string{
		"scan-tart-vm.sh":  "rdonly,nobrowse,noowners",
		"scrub-tart-vm.sh": "nobrowse,noowners",
	} {
		text, err := os.ReadFile("../images/scan/" + name)
		if err != nil {
			t.Fatal(err)
		}
		found := mount.FindAllStringSubmatch(string(text), -1)
		if len(found) != 1 || found[0][1] != want {
			t.Errorf("%s mounts %v, want one mount with %s", name, found, want)
		}
	}
}
