package install

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// xcodeWrapperRun runs the rendered worker wrapper against a stand-in Orchard that prints its
// arguments, with the Xcode version.plist the wrapper reads pointed at plist ("" for none), and
// returns what Orchard was started with.
func xcodeWrapperRun(t *testing.T, plist string) (args string, script string) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("the wrapper reads the Xcode build with macOS's plutil")
	}
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("no zsh")
	}
	home := t.TempDir()
	opts := testWorkerOptions(home)
	opts.Labels = "host=test-worker,arch=arm64,rack=2"
	grove := filepath.Join(home, "grove")
	if err := os.WriteFile(grove, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	opts.GroveBin = grove
	orchard := filepath.Join(home, "orchard")
	if err := os.WriteFile(orchard, []byte("#!/bin/sh\necho \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeSecretFile(credentialPath(opts, workerBootstrapCredentialName), "bootstrap-123\n"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(groveTartBinDir(opts), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(groveTartShimPath(opts), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	script = workerWrapper(opts, orchard)
	if plist == "" {
		plist = filepath.Join(home, "no-such-version.plist")
	}
	run := strings.ReplaceAll(script, workerXcodeVersionPlist, plist)
	path := filepath.Join(home, "wrapper.zsh")
	if err := os.WriteFile(path, []byte(run), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(zsh, path)
	cmd.Env = []string{"HOME=" + home}
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("wrapper: %v\n%s", err, b)
	}
	return string(b), script
}

func writeVersionPlist(t *testing.T, build string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "version.plist")
	body := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>ProductBuildVersion</key><string>` + build + `</string></dict></plist>
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// A Mac with Xcode advertises its build as a second --labels beside the configured ones.
func TestWorkerWrapper_AdvertisesTheXcodeBuild(t *testing.T) {
	args, _ := xcodeWrapperRun(t, writeVersionPlist(t, "17A400"))
	for _, want := range []string{"--labels host=test-worker,arch=arm64,rack=2 ", "--labels xcode=17A400 "} {
		if !strings.Contains(args, want) {
			t.Errorf("orchard was started without %q:\n%s", want, args)
		}
	}
}

// A Mac without Xcode, or with an unreadable build, starts exactly as before: no xcode label.
func TestWorkerWrapper_NoXcodeNoLabel(t *testing.T) {
	for name, plist := range map[string]string{"missing": "", "odd build": writeVersionPlist(t, "17A 400;x")} {
		args, _ := xcodeWrapperRun(t, plist)
		// The GPU label (Apple silicon) and the model folder's are their own --labels and not the
		// subject here.
		if strings.Contains(args, "xcode") || strings.Count(args, "--labels")-strings.Count(args, "--labels gpu=")-strings.Count(args, "--labels private-models=") != 1 {
			t.Errorf("%s: orchard must get only the configured labels:\n%s", name, args)
		}
	}
}

// The identity recovered from the wrapper (kept in the identity record and carried across
// renames) is the configured labels alone: the xcode label is computed at every start.
func TestWorkerWrapper_IdentityKeepsOnlyTheStaticLabels(t *testing.T) {
	opts := testWorkerOptions(t.TempDir())
	opts.Labels = "host=test-worker,arch=arm64,rack=2"
	id, ok := identityFromText(workerWrapper(opts, "/usr/local/bin/orchard"))
	if !ok {
		t.Fatal("no identity in the wrapper")
	}
	if id.Name != "test-worker" || id.Labels != "host=test-worker,arch=arm64,rack=2" || strings.Contains(id.Labels, "xcode") {
		t.Errorf("identity = %+v, want the name and the configured labels only", id)
	}
}

// Repeated --labels flags are one set of labels, as Orchard reads them.
func TestIdentityFromTokens_ReadsRepeatedLabels(t *testing.T) {
	id, ok := identityFromText("orchard worker run --name w --labels a=1 --labels xcode=17A400 https://cp")
	if !ok || id.Labels != "a=1,xcode=17A400" {
		t.Errorf("identity = %+v, ok %v", id, ok)
	}
}
