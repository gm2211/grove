package install

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func applyHeadlessTart(t *testing.T, r *FakeRunner, opts Options) error {
	t.Helper()
	step := tartHeadlessStep(r, opts)
	return step.Apply(context.Background())
}

func TestTartHeadlessStep_CopiesVerifiesAndResigns(t *testing.T) {
	home := t.TempDir()
	opts := testWorkerOptions(home)
	r := NewFakeRunner()
	scriptTartSource(r, "2.41.1")
	if err := applyHeadlessTart(t, r, opts); err != nil {
		t.Fatal(err)
	}
	tmp := groveTartAppDir(opts) + ".new"
	plist := tmp + "/Contents/Info.plist"
	for _, want := range []string{
		"brew --prefix tart",
		"/usr/bin/codesign --verify --strict " + fakeTartApp,
		"/usr/bin/codesign -dv " + fakeTartApp,
		"/usr/bin/ditto " + fakeTartApp + " " + tmp,
		"/usr/bin/plutil -replace LSUIElement -bool YES " + plist,
		"/usr/bin/plutil -replace CFBundleIdentifier -string com.gm2211.grove.tart " + plist,
		"/usr/bin/plutil -replace CFBundleName -string Grove Tart " + plist,
		"/usr/bin/plutil -replace CFBundleDisplayName -string Grove Tart " + plist,
		"/usr/bin/codesign --force --sign - --entitlements " + groveTartEntitlementsPath(opts) +
			" --identifier com.gm2211.grove.tart --timestamp=none " + tmp,
	} {
		if !r.CalledWith(want) {
			t.Errorf("missing call %q", want)
		}
	}
	for _, c := range r.Calls {
		if strings.Contains(c.String(), "vm.networking") || strings.Contains(c.String(), "runtime") {
			t.Errorf("unexpected %s", c)
		}
	}
	ents, _ := os.ReadFile(groveTartEntitlementsPath(opts))
	if !strings.Contains(string(ents), entVirtualization) || strings.Contains(string(ents), entVMNetworking) {
		t.Errorf("entitlements: %s", ents)
	}
	prov, err := os.ReadFile(groveTartProvenancePath(opts))
	if err != nil || !strings.Contains(string(prov), "version=2.41.1") || !strings.Contains(string(prov), "cdhash=fedc1ee5") {
		t.Errorf("provenance %q, %v", prov, err)
	}
	shim, _ := os.ReadFile(groveTartShimPath(opts))
	if !strings.HasPrefix(string(shim), "#!/bin/sh\nset -eu\n") || string(shim) != groveTartShim(opts) || !strings.Contains(string(shim), `tart="`+groveTartExecutable(opts)+`"`) || !strings.HasSuffix(string(shim), "exec \"$tart\" \"$@\"\n") {
		t.Errorf("shim: %s", shim)
	}
	if fi, _ := os.Stat(groveTartShimPath(opts)); fi == nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("shim mode %v", fi)
	}
}

func TestTartHeadlessStep_RefusesAForeignBundle(t *testing.T) {
	for name, mutate := range map[string]func(*FakeRunner){
		"bundle id": func(r *FakeRunner) {
			r.Script("/usr/bin/plutil -extract CFBundleIdentifier raw -o - "+fakeTartApp+"/Contents/Info.plist", FakeResult{Stdout: "com.evil.tart\n"})
		},
		"team": func(r *FakeRunner) {
			r.Script("/usr/bin/codesign -dv "+fakeTartApp, FakeResult{Stderr: "CDHash=aa\nTeamIdentifier=EVIL000000\n"})
		},
		"signature": func(r *FakeRunner) {
			r.Script("/usr/bin/codesign --verify --strict "+fakeTartApp, FakeResult{Err: errors.New("invalid")})
		},
		"no brew tart": func(r *FakeRunner) { r.Script("brew --prefix tart", FakeResult{Err: errors.New("no formula")}) },
	} {
		t.Run(name, func(t *testing.T) {
			opts := testWorkerOptions(t.TempDir())
			r := NewFakeRunner()
			scriptTartSource(r, "2.41.1")
			mutate(r)
			if err := applyHeadlessTart(t, r, opts); err == nil {
				t.Fatal("expected a refusal")
			}
			for _, c := range r.Calls {
				if c.Name == "/usr/bin/ditto" {
					t.Error("copied a bundle it refused")
				}
			}
			if _, err := os.Stat(groveTartAppDir(opts)); err == nil {
				t.Error("installed a refused bundle")
			}
		})
	}
}

// laysDownCopy writes what a finished install leaves on disk and scripts the runner to match.
func laysDownCopy(t *testing.T, r *FakeRunner, opts Options, version string) {
	t.Helper()
	scriptTartSource(r, version)
	src := tartSource{App: fakeTartApp, Version: "2.41.1", CDHash: "fedc1ee5"}
	for p, c := range map[string]string{
		groveTartExecutable(opts):     "bin",
		groveTartProvenancePath(opts): src.provenance(),
		groveTartShimPath(opts):       groveTartShim(opts),
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	app := groveTartAppDir(opts)
	r.Script("/usr/bin/plutil -extract LSUIElement raw -o - "+groveTartInfoPlist(opts), FakeResult{Stdout: "true\n"})
	r.Script("/usr/bin/codesign -d --entitlements :- "+app, FakeResult{Stdout: "<key>" + entVirtualization + "</key><true/>"})
}

func TestTartHeadlessStep_SkippedWhenProvenanceMatches(t *testing.T) {
	opts := testWorkerOptions(t.TempDir())
	r := NewFakeRunner()
	laysDownCopy(t, r, opts, "2.41.1")
	step := tartHeadlessStep(r, opts)
	if ok, err := step.Check(context.Background()); err != nil || !ok {
		t.Fatalf("Check = %v, %v; want satisfied", ok, err)
	}
	// brew upgrade tart: the copy is stale.
	r2 := NewFakeRunner()
	laysDownCopy(t, r2, opts, "2.42.0")
	step = tartHeadlessStep(r2, opts)
	if ok, _ := step.Check(context.Background()); ok {
		t.Error("a copy of an older Tart still satisfies the step")
	}
	// Not background-only any more.
	r3 := NewFakeRunner()
	laysDownCopy(t, r3, opts, "2.41.1")
	r3.Script("/usr/bin/plutil -extract LSUIElement raw -o - "+groveTartInfoPlist(opts), FakeResult{Err: errors.New("no value")})
	step = tartHeadlessStep(r3, opts)
	if ok, _ := step.Check(context.Background()); ok {
		t.Error("a Dock-visible copy satisfies the step")
	}
	// vm.networking crept back in.
	r4 := NewFakeRunner()
	laysDownCopy(t, r4, opts, "2.41.1")
	r4.Script("/usr/bin/codesign -d --entitlements :- "+groveTartAppDir(opts), FakeResult{Stdout: entVirtualization + entVMNetworking})
	step = tartHeadlessStep(r4, opts)
	if ok, _ := step.Check(context.Background()); ok {
		t.Error("a copy with vm.networking satisfies the step")
	}
}

func TestTartHeadlessStep_DoctorCheck(t *testing.T) {
	ctx := context.Background()
	opts := testWorkerOptions(t.TempDir())
	good := func(r *FakeRunner) {
		laysDownCopy(t, r, opts, "2.41.1")
		if err := os.WriteFile(workerWrapperPath(opts), []byte(workerWrapper(opts, "/x/orchard")), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	r := NewFakeRunner()
	good(r)
	if c := checkHeadlessTart(ctx, r, opts); !c.OK {
		t.Fatalf("healthy: %+v", c)
	}
	// Missing copy.
	if c := checkHeadlessTart(ctx, NewFakeRunner(), testWorkerOptions(t.TempDir())); c.OK || !strings.Contains(c.Remediation, "grove install --role worker") {
		t.Errorf("missing: %+v", c)
	}
	// Brew upgraded.
	r = NewFakeRunner()
	good(r)
	scriptTartSource(r, "2.42.0")
	if c := checkHeadlessTart(ctx, r, opts); c.OK || !strings.Contains(c.Detail, "2.42.0") {
		t.Errorf("stale: %+v", c)
	}
	// Unsigned.
	r = NewFakeRunner()
	good(r)
	r.Script("/usr/bin/codesign --verify --strict "+groveTartAppDir(opts), FakeResult{Err: errors.New("bad")})
	if c := checkHeadlessTart(ctx, r, opts); c.OK || !strings.Contains(c.Detail, "signature") {
		t.Errorf("unsigned: %+v", c)
	}
	// Old wrapper.
	r = NewFakeRunner()
	good(r)
	_ = os.WriteFile(workerWrapperPath(opts), []byte("export PATH=\"$HOME/.local/bin:/opt/homebrew/bin\"\n"), 0o700)
	if c := checkHeadlessTart(ctx, r, opts); c.OK || !strings.Contains(c.Detail, "PATH") {
		t.Errorf("old wrapper: %+v", c)
	}
}

func TestUninstallPlan_RemovesGroveTart(t *testing.T) {
	opts := uninstallTestOptions(t)
	installedWorkerFixture(t, opts)
	for _, p := range []string{groveTartAppDir(opts), groveTartBinDir(opts), groveTartEntitlementsPath(opts)} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	steps, err := BuildUninstallPlan(NewFakeRunner(), opts, UninstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range steps {
		if s.Name == "remove:grove-tart-app" {
			if err := s.Apply(context.Background()); err != nil {
				t.Fatal(err)
			}
			for _, p := range []string{groveTartAppDir(opts), groveTartBinDir(opts), groveTartEntitlementsPath(opts)} {
				if _, err := os.Lstat(p); !os.IsNotExist(err) {
					t.Errorf("%s remains", p)
				}
			}
			return
		}
	}
	t.Fatal("no remove:grove-tart-app step")
}

func TestHeal_OldWrapperGainsTheHeadlessTartPrefix(t *testing.T) {
	e := newHealEnv(t)
	opts := e.opts()
	opts.Controller, opts.Token, opts.Hostname = "https://cp.tailnet.ts.net:6120", "tok-123456", "studio"
	e.write(workerWrapperPath(opts), "#!/bin/zsh\nexport PATH=\"$HOME/.local/bin:/opt/homebrew/bin:/usr/bin\"\nexec orchard worker run --name studio --guest-agent-transport\n", 0o700)
	results, out, err := e.install(opts)
	if err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	if n := needed(results, "orchard-worker-wrapper", "tart-headless-app"); len(n) != 2 {
		t.Errorf("heal skipped %v", n)
	}
	w := e.read(workerWrapperPath(opts))
	if !strings.Contains(w, workerWrapperTartPathPrefix) || !strings.Contains(w, "exit 78") {
		t.Errorf("wrapper not healed:\n%s", w)
	}
}

func TestEnsureGroveTart_RealCodeSign(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS codesign/plutil/ditto")
	}
	home := t.TempDir()
	opts := testWorkerOptions(home)
	// A fake upstream bundle: /usr/bin/true as the executable, and a plist.
	src := filepath.Join(home, "upstream", "tart.app")
	if err := os.MkdirAll(filepath.Join(src, "Contents", "MacOS"), 0o755); err != nil {
		t.Fatal(err)
	}
	bin, _ := os.ReadFile("/usr/bin/true")
	if err := os.WriteFile(filepath.Join(src, "Contents", "MacOS", "tart"), bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "Contents", "embedded.provisionprofile"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "Contents", "Info.plist"), []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
<key>CFBundleExecutable</key><string>tart</string>
<key>CFBundleIdentifier</key><string>com.github.cirruslabs.tart</string>
<key>CFBundleName</key><string>Tart</string>
<key>CFBundleShortVersionString</key><string>2.41.1</string>
</dict></plist>`), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/usr/bin/codesign", "--force", "--sign", "-", src).CombinedOutput(); err != nil {
		t.Skipf("cannot sign the fake bundle here: %v\n%s", err, out)
	}
	err := buildGroveTart(context.Background(), ExecRunner{}, opts, tartSource{App: src, Version: "2.41.1", CDHash: "abc"})
	if err != nil {
		t.Fatalf("buildGroveTart: %v", err)
	}
	app := groveTartAppDir(opts)
	if out, err := exec.Command("/usr/bin/codesign", "--verify", "--strict", app).CombinedOutput(); err != nil {
		t.Fatalf("copy does not verify: %v\n%s", err, out)
	}
	ents, _ := exec.Command("/usr/bin/codesign", "-d", "--entitlements", ":-", app).Output()
	if !strings.Contains(string(ents), entVirtualization) || strings.Contains(string(ents), entVMNetworking) {
		t.Errorf("entitlements:\n%s", ents)
	}
	if v, err := plutilRaw(context.Background(), ExecRunner{}, groveTartInfoPlist(opts), "LSUIElement"); err != nil || v != "true" {
		t.Errorf("LSUIElement = %q, %v", v, err)
	}
	if id, _ := plutilRaw(context.Background(), ExecRunner{}, groveTartInfoPlist(opts), "CFBundleIdentifier"); id != groveTartBundleID {
		t.Errorf("bundle id %q", id)
	}
	if _, err := os.Stat(filepath.Join(app, "Contents", "embedded.provisionprofile")); err == nil {
		t.Error("provisioning profile kept")
	}
	if _, err := os.Stat(app + ".new"); err == nil {
		t.Error("temp copy left behind")
	}
	// The shim runs the bundle's executable.
	if out, err := exec.Command(groveTartShimPath(opts)).CombinedOutput(); err != nil {
		t.Errorf("shim: %v\n%s", err, out)
	}
	_ = io.Discard
}

// scriptNonBrewTart makes a tart.app that did not come from Homebrew (a vendor install under
// ~/.local/lib/grove) reachable only through a `tart` symlink on PATH, and returns that symlink.
func scriptNonBrewTart(t *testing.T, r *FakeRunner, home string) (link, app string) {
	t.Helper()
	app = filepath.Join(home, ".local", "lib", "vendor", "tart.app")
	exe := filepath.Join(app, "Contents", "MacOS", "tart")
	if err := os.MkdirAll(filepath.Dir(exe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	link = filepath.Join(home, ".local", "bin", "tart")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, link); err != nil {
		t.Fatal(err)
	}
	// EvalSymlinks resolves the temp dir itself (/var -> /private/var on macOS).
	real, err := filepath.EvalSymlinks(app)
	if err != nil {
		t.Fatal(err)
	}
	app = real
	plist := app + "/Contents/Info.plist"
	r.Script("brew --prefix tart", FakeResult{Err: errors.New("brew: not found (fake)")})
	r.Script("/usr/bin/plutil -extract CFBundleIdentifier raw -o - "+plist, FakeResult{Stdout: upstreamTartBundleID + "\n"})
	r.Script("/usr/bin/plutil -extract CFBundleShortVersionString raw -o - "+plist, FakeResult{Stdout: "2.37.0\n"})
	r.Script("/usr/bin/codesign -dv "+app, FakeResult{Stderr: "CDHash=abc123\nTeamIdentifier=" + upstreamTartTeamID + "\n"})
	return link, app
}

func TestTartHeadlessStep_NonBrewTartResolvedFromSymlink(t *testing.T) {
	home := t.TempDir()
	opts := testWorkerOptions(home)
	r := NewFakeRunner()
	link, app := scriptNonBrewTart(t, r, home)
	opts.LookPath = func(name string) (string, error) {
		if name == "tart" {
			return link, nil
		}
		return "", errors.New("not found (fake)")
	}
	if err := applyHeadlessTart(t, r, opts); err != nil {
		t.Fatal(err)
	}
	if !r.CalledWith("/usr/bin/ditto " + app + " " + groveTartAppDir(opts) + ".new") {
		t.Errorf("did not copy %s; calls %v", app, r.Calls)
	}
	if !r.CalledWith("/usr/bin/codesign --verify --strict " + app) {
		t.Error("the non-Homebrew bundle was not verified")
	}
	prov, _ := os.ReadFile(groveTartProvenancePath(opts))
	if !strings.Contains(string(prov), "source="+app) || !strings.Contains(string(prov), "version=2.37.0") {
		t.Errorf("provenance %q", prov)
	}
}

func TestTartHeadlessStep_NonBrewTartStillVerified(t *testing.T) {
	home := t.TempDir()
	opts := testWorkerOptions(home)
	r := NewFakeRunner()
	link, app := scriptNonBrewTart(t, r, home)
	r.Script("/usr/bin/plutil -extract CFBundleIdentifier raw -o - "+app+"/Contents/Info.plist", FakeResult{Stdout: "com.evil.tart\n"})
	opts.LookPath = func(string) (string, error) { return link, nil }
	if err := applyHeadlessTart(t, r, opts); err == nil {
		t.Fatal("expected a refusal of a foreign bundle")
	}
}

func TestTartHeadlessStep_NeverCopiesItsOwnCopy(t *testing.T) {
	home := t.TempDir()
	opts := testWorkerOptions(home)
	r := NewFakeRunner()
	r.Script("brew --prefix tart", FakeResult{Err: errors.New("brew: not found (fake)")})
	exe := groveTartExecutable(opts)
	if err := os.MkdirAll(filepath.Dir(exe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "bin", "tart")
	_ = os.MkdirAll(filepath.Dir(link), 0o755)
	if err := os.Symlink(exe, link); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"app symlink": link, "shim": groveTartShimPath(opts)} {
		t.Run(name, func(t *testing.T) {
			if name == "shim" {
				_ = os.MkdirAll(groveTartBinDir(opts), 0o755)
				_ = os.WriteFile(path, []byte(groveTartShim(opts)), 0o755)
			}
			opts.LookPath = func(string) (string, error) { return path, nil }
			if err := applyHeadlessTart(t, r, opts); err == nil {
				t.Fatal("expected no source to be found")
			}
			for _, c := range r.Calls {
				if c.Name == "/usr/bin/ditto" {
					t.Errorf("copied grove's own bundle: %s", c)
				}
			}
		})
	}
}

// Use stand-ins, never the installed Tart. The launcher is an independent
// enforcement point even when an old controller submits a different VM spec.
func TestOfflineTartLaunch(t *testing.T) {
	opts := testWorkerOptions(t.TempDir())
	opts.GroveBin = filepath.Join(opts.Home, "grove")
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write(opts.GroveBin, `[ "$*" = "sandbox check-worker" ] && [ "$READY" = 1 ]`)
	write(groveTartExecutable(opts), `echo "$*"`)
	write(groveTartShimPath(opts), groveTartShim(opts))
	run := func(ready string, args ...string) (string, error) {
		c := exec.Command("/bin/sh", append([]string{groveTartShimPath(opts)}, args...)...)
		c.Env = []string{"READY=" + ready}
		b, err := c.Output()
		return strings.TrimSpace(string(b)), err
	}
	safe := []string{"run", "--net-softnet", "--net-softnet-block", "out @host,out 0.0.0.0/0", "--no-graphics", "--no-audio", "--no-clipboard", "vm"}
	dynamic := append(append([]string{"run", "--net-softnet"}, "--net-softnet-control-fd=3"), safe[2:]...)
	for _, args := range [][]string{safe, dynamic} {
		if out, err := run("1", args...); err != nil || out != strings.Join(safe, " ") {
			t.Fatalf("offline launch: %q, %v", out, err)
		}
		if out, err := run("0", args...); err == nil || out != "" {
			t.Fatal("unready worker ran Tart")
		}
	}
	for i := 1; i < len(safe); i++ {
		bad := append([]string(nil), safe...)
		bad[i] = "--unexpected"
		if out, err := run("1", bad...); err == nil || out != "" {
			t.Fatalf("accepted invalid field %d", i)
		}
	}
	if out, err := run("1", "run", "--no-graphics", "vm"); err == nil || out != "" {
		t.Fatal("allowed a VM launch without Softnet")
	}
	if out, err := run("1", append(safe, "--dir=untrusted")...); err == nil || out != "" {
		t.Fatal("allowed extra flags")
	}
	if out, err := run("0", "list"); err != nil || out != "list" {
		t.Fatal("inventory unavailable on an unready worker")
	}
}
