package install

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const goodPkgSignature = `Package "Tailscale-1.106.5-macos.pkg":
   Status: signed by a developer certificate issued by Apple for distribution
   Notarization: trusted by the Apple notary service
   Signed with a trusted timestamp on: 2026-12-10 18:00:00 +0000
   Certificate Chain:
    1. Developer ID Installer: Tailscale Inc. (W5364U7YZB)
       Expires: 2031-01-01 00:00:00 +0000
    2. Developer ID Certification Authority
    3. Apple Root CA
`

// hookRunner is a FakeRunner that can act on a call (Homebrew re-pointing a link, the installer
// changing the app's version).
type hookRunner struct {
	*FakeRunner
	hook func(c Call) (string, string, error, bool)
}

func (h *hookRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	if h.hook != nil {
		if out, se, err, ok := h.hook(Call{Name: name, Args: args}); ok {
			h.Calls = append(h.Calls, Call{Name: name, Args: args})
			return out, se, err
		}
	}
	return h.FakeRunner.Run(ctx, name, args...)
}

// tailscaleHelperEnv is helperEnv plus a fake /Applications, LaunchDaemons, Homebrew prefix and
// pkgs.tailscale.com.
func tailscaleHelperEnv(t *testing.T, latest string) (uid uint32, r *hookRunner, pkgHits *int) {
	t.Helper()
	uid, pf := helperEnv(t)
	dir := t.TempDir()
	oldApp, oldPrefixes, oldBase, oldLatest, oldDaemons, oldWaitD, oldOwner := rootHelperTailscaleApp, rootHelperBrewPrefixes, tailscalePkgBase, rootHelperLatestTailscale, rootHelperDaemonsDir, rootHelperDaemonWait, rootHelperOwnerName
	t.Cleanup(func() {
		rootHelperTailscaleApp, rootHelperBrewPrefixes, tailscalePkgBase, rootHelperLatestTailscale, rootHelperDaemonsDir, rootHelperDaemonWait, rootHelperOwnerName = oldApp, oldPrefixes, oldBase, oldLatest, oldDaemons, oldWaitD, oldOwner
	})
	rootHelperTailscaleApp = filepath.Join(dir, "Applications", "Tailscale.app")
	rootHelperBrewPrefixes = []string{filepath.Join(dir, "homebrew")}
	rootHelperDaemonsDir = filepath.Join(dir, "LaunchDaemons")
	rootHelperDaemonWait = 50 * time.Millisecond
	rootHelperOwnerName = func(uint32) (string, error) { return "gm2211", nil }
	oldChown := rootHelperChown
	t.Cleanup(func() { rootHelperChown = oldChown })
	rootHelperChown = func(string, int, int) error { return nil } // tests stand in for root
	if err := os.MkdirAll(rootHelperDaemonsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stable/Tailscale-"+latest+"-macos.pkg" {
			hits++
			_, _ = w.Write([]byte("xar! pretend pkg"))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	tailscalePkgBase = srv.URL + "/stable/"
	rootHelperLatestTailscale = func(context.Context) (string, error) { return latest, nil }
	return uid, &hookRunner{FakeRunner: pf.FakeRunner}, &hits
}

func writeTailscaleRequest(t *testing.T, uid uint32, id string) {
	t.Helper()
	b, _ := json.Marshal(RootHelperTailscaleRequest{Version: 3, ID: id})
	if err := os.WriteFile(rootHelperTailscaleRequest(), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if os.Getuid() == 0 {
		if err := os.Chown(rootHelperTailscaleRequest(), int(uid), 0); err != nil {
			t.Fatal(err)
		}
	}
}

func makeStandaloneApp(t *testing.T, r *hookRunner, version *string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(rootHelperTailscaleApp, "Contents"), 0o755); err != nil {
		t.Fatal(err)
	}
	plist := filepath.Join(rootHelperTailscaleApp, "Contents", "Info.plist")
	r.Script("/usr/bin/plutil -extract CFBundleIdentifier raw -o - "+plist, FakeResult{Stdout: "io.tailscale.ipn.macsys\n"})
	prev := r.hook
	r.hook = func(c Call) (string, string, error, bool) {
		if c.String() == "/usr/bin/plutil -extract CFBundleShortVersionString raw -o - "+plist {
			return *version + "\n", "", nil, true
		}
		if prev != nil {
			return prev(c)
		}
		return "", "", nil, false
	}
}

func TestRootHelperTailscale_StandaloneInstallsTheSignedLatestPkg(t *testing.T) {
	uid, r, hits := tailscaleHelperEnv(t, "1.106.5")
	version := "1.106.4"
	makeStandaloneApp(t, r, &version)
	prev := r.hook
	var installedPkg string
	r.hook = func(c Call) (string, string, error, bool) {
		switch {
		case c.Name == "/usr/sbin/pkgutil":
			return goodPkgSignature, "", nil, true
		case c.Name == "/usr/sbin/installer":
			installedPkg = c.Args[1]
			if b, err := os.ReadFile(installedPkg); err != nil || string(b) != "xar! pretend pkg" {
				t.Errorf("installer got %q (%v), not the downloaded pkg", b, err)
			}
			version = "1.106.5"
			return "", "", nil, true
		}
		return prev(c)
	}
	id := NewTailscaleRequestID()
	writeTailscaleRequest(t, uid, id)
	st := applyStatus(t, r)
	ts := st.Tailscale
	if ts == nil || ts.RequestID != id || !ts.Done || ts.Error != "" || ts.Variant != TailscaleStandalone || ts.From != "1.106.4" || ts.To != "1.106.5" {
		t.Fatalf("status = %+v", ts)
	}
	if *hits != 1 || !strings.HasPrefix(installedPkg, rootHelperTailscaleDir()) {
		t.Fatalf("pkg downloads %d, installed %q", *hits, installedPkg)
	}
	if _, err := os.Stat(installedPkg); !os.IsNotExist(err) {
		t.Fatalf("the pkg was left behind: %v", err)
	}
	if !containsInt(st.Accepts, 3) {
		t.Fatalf("accepts = %v", st.Accepts)
	}
	// The helper runs again five minutes later: an answered id is not run again.
	installedPkg = ""
	st = applyStatus(t, r)
	if installedPkg != "" || *hits != 1 || st.Tailscale.RequestID != id || st.Tailscale.To != "1.106.5" {
		t.Fatalf("re-ran an answered request: installed %q, hits %d, %+v", installedPkg, *hits, st.Tailscale)
	}
}

func TestRootHelperTailscale_NeverDowngradesOrReinstalls(t *testing.T) {
	uid, r, hits := tailscaleHelperEnv(t, "1.106.4")
	version := "1.106.5" // newer than what the index says is the latest
	makeStandaloneApp(t, r, &version)
	writeTailscaleRequest(t, uid, NewTailscaleRequestID())
	st := applyStatus(t, r)
	if st.Tailscale.Error != "" || st.Tailscale.From != "1.106.5" || st.Tailscale.To != "1.106.5" || *hits != 0 {
		t.Fatalf("status = %+v, downloads %d", st.Tailscale, *hits)
	}
	for _, c := range r.Calls {
		if c.Name == "/usr/sbin/installer" {
			t.Fatal("ran the installer with nothing newer")
		}
	}
}

func TestRootHelperTailscale_RefusesTheAppStoreBuild(t *testing.T) {
	uid, r, _ := tailscaleHelperEnv(t, "1.106.5")
	if err := os.MkdirAll(filepath.Join(rootHelperTailscaleApp, "Contents", "_MASReceipt"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTailscaleRequest(t, uid, NewTailscaleRequestID())
	st := applyStatus(t, r)
	if st.Tailscale.Variant != TailscaleAppStore || !strings.Contains(st.Tailscale.Error, "App Store") {
		t.Fatalf("status = %+v", st.Tailscale)
	}
}

func TestRootHelperTailscale_RefusesABadRequest(t *testing.T) {
	for name, body := range map[string]string{
		"bad id":        `{"version":3,"id":"../../etc"}`,
		"names version": `{"version":3,"id":"0123456789abcdef0123456789abcdef","tailscaleVersion":"1.0.0"}`,
		"names a url":   `{"version":3,"id":"0123456789abcdef0123456789abcdef","url":"https://evil.example/x.pkg"}`,
		"wrong version": `{"version":2,"id":"0123456789abcdef0123456789abcdef"}`,
	} {
		t.Run(name, func(t *testing.T) {
			uid, r, hits := tailscaleHelperEnv(t, "1.106.5")
			version := "1.106.4"
			makeStandaloneApp(t, r, &version)
			if err := os.WriteFile(rootHelperTailscaleRequest(), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if os.Getuid() == 0 {
				_ = os.Chown(rootHelperTailscaleRequest(), int(uid), 0)
			}
			st := applyStatus(t, r)
			if st.Tailscale == nil || !strings.Contains(st.Tailscale.Error, "request refused") || *hits != 0 {
				t.Fatalf("status = %+v", st.Tailscale)
			}
		})
	}
}

// homebrewEnv lays out a Homebrew prefix with tailscale 1.106.4 linked, and Homebrew's daemon.
func homebrewEnv(t *testing.T, r *hookRunner) (prefix string) {
	t.Helper()
	prefix = rootHelperBrewPrefixes[0]
	for _, d := range []string{"bin", "opt", "Cellar/tailscale/1.106.4/bin"} {
		if err := os.MkdirAll(filepath.Join(prefix, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(prefix, "bin", "brew"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../Cellar/tailscale/1.106.4", filepath.Join(prefix, "opt", "tailscale")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootHelperDaemonsDir, TailscaleHomebrewLabel+".plist"), []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.Script("/bin/launchctl print system/"+TailscaleHomebrewLabel, FakeResult{Stdout: "state = running\n"})
	if os.Getuid() == 0 {
		// The prefix belongs to an admin, never root.
		if err := os.Chown(prefix, 4243, 0); err != nil {
			t.Fatal(err)
		}
	}
	return prefix
}

func brewUpgradeLine(prefix string) string {
	return "/usr/bin/sudo -u gm2211 -H -- /usr/bin/env HOMEBREW_NO_INSTALL_CLEANUP=1 HOMEBREW_NO_ENV_HINTS=1 PATH=" +
		filepath.Join(prefix, "bin") + ":/usr/bin:/bin:/usr/sbin:/sbin " + filepath.Join(prefix, "bin", "brew") + " upgrade --formula tailscale"
}

func TestRootHelperTailscale_HomebrewUpgradesAsThePrefixOwnerAndRestarts(t *testing.T) {
	uid, r, _ := tailscaleHelperEnv(t, "1.106.5")
	prefix := homebrewEnv(t, r)
	r.hook = func(c Call) (string, string, error, bool) {
		if c.String() == brewUpgradeLine(prefix) {
			_ = os.MkdirAll(filepath.Join(prefix, "Cellar/tailscale/1.106.5/bin"), 0o755)
			_ = os.Remove(filepath.Join(prefix, "opt", "tailscale"))
			_ = os.Symlink("../Cellar/tailscale/1.106.5", filepath.Join(prefix, "opt", "tailscale"))
			return "", "", nil, true
		}
		return "", "", nil, false
	}
	writeTailscaleRequest(t, uid, NewTailscaleRequestID())
	st := applyStatus(t, r)
	if ts := st.Tailscale; ts.Error != "" || ts.Variant != TailscaleHomebrew || ts.From != "1.106.4" || ts.To != "1.106.5" {
		t.Fatalf("status = %+v", ts)
	}
	if !r.CalledWith("/bin/launchctl kickstart -k system/" + TailscaleHomebrewLabel) {
		t.Fatalf("tailscaled not restarted: %v", r.Calls)
	}
	for _, c := range r.Calls {
		// Root never runs the prefix's code itself: only through sudo -u <owner>.
		if strings.HasPrefix(c.Name, prefix) {
			t.Fatalf("ran %s as root", c)
		}
	}
}

func TestRootHelperTailscale_HomebrewGoesBackWhenTheNewDaemonDoesNotStart(t *testing.T) {
	uid, r, _ := tailscaleHelperEnv(t, "1.106.5")
	prefix := homebrewEnv(t, r)
	optLink := filepath.Join(prefix, "opt", "tailscale")
	kicks := 0
	r.hook = func(c Call) (string, string, error, bool) {
		switch c.String() {
		case brewUpgradeLine(prefix):
			_ = os.Remove(optLink)
			_ = os.Symlink("../Cellar/tailscale/1.106.5", optLink)
			return "", "", nil, true
		case "/bin/launchctl kickstart -k system/" + TailscaleHomebrewLabel:
			kicks++
			return "", "", nil, true
		case "/bin/launchctl print system/" + TailscaleHomebrewLabel:
			if link, _ := os.Readlink(optLink); strings.HasSuffix(link, "1.106.5") {
				return "state = spawn scheduled\n", "", nil, true
			}
			return "state = running\n", "", nil, true
		case "/usr/bin/sudo -u gm2211 -- /bin/ln -sfn ../Cellar/tailscale/1.106.4 " + optLink:
			_ = os.Remove(optLink)
			_ = os.Symlink("../Cellar/tailscale/1.106.4", optLink)
			return "", "", nil, true
		}
		return "", "", nil, false
	}
	writeTailscaleRequest(t, uid, NewTailscaleRequestID())
	st := applyStatus(t, r)
	ts := st.Tailscale
	if !strings.Contains(ts.Error, "went back to 1.106.4") || ts.To != "1.106.4" || kicks != 2 {
		t.Fatalf("status = %+v, kicks %d", ts, kicks)
	}
	if link, _ := os.Readlink(optLink); link != "../Cellar/tailscale/1.106.4" {
		t.Fatalf("opt link = %s", link)
	}
}

func TestRootHelperTailscale_HomebrewNothingNewerIsNoRestart(t *testing.T) {
	uid, r, _ := tailscaleHelperEnv(t, "1.106.5")
	homebrewEnv(t, r)
	writeTailscaleRequest(t, uid, NewTailscaleRequestID())
	st := applyStatus(t, r)
	if st.Tailscale.Error != "" || st.Tailscale.To != "1.106.4" {
		t.Fatalf("status = %+v", st.Tailscale)
	}
	if r.CalledWith("/bin/launchctl kickstart -k system/" + TailscaleHomebrewLabel) {
		t.Fatal("restarted tailscaled with nothing new")
	}
}

func TestSubmitRootHelperTailscale_WaitsForItsOwnAnswer(t *testing.T) {
	_, r, _ := tailscaleHelperEnv(t, "1.106.5")
	version := "1.106.4"
	makeStandaloneApp(t, r, &version)
	prev := r.hook
	r.hook = func(c Call) (string, string, error, bool) {
		switch c.Name {
		case "/usr/sbin/pkgutil":
			return goodPkgSignature, "", nil, true
		case "/usr/sbin/installer":
			version = "1.106.5"
			return "", "", nil, true
		}
		return prev(c)
	}
	// A status from before (another id) must not be taken for the answer.
	_ = applyStatus(t, r)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			if _, err := os.Stat(rootHelperTailscaleRequest()); err == nil {
				if os.Getuid() == 0 {
					_ = os.Chown(rootHelperTailscaleRequest(), 4242, 0)
				}
				_ = RootHelperApply(context.Background(), r, "test", ioDiscard{})
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	st, err := submitTailscaleForTest(t)
	<-done
	if err != nil || st.To != "1.106.5" {
		t.Fatalf("submit = %+v, %v", st, err)
	}
}

type ioDiscard struct{}

func (ioDiscard) Write(p []byte) (int, error) { return len(p), nil }

// submitTailscaleForTest submits without the user-side helper check (which reads the real
// directory service for the worker user).
func submitTailscaleForTest(t *testing.T) (RootHelperTailscaleStatus, error) {
	t.Helper()
	id := NewTailscaleRequestID()
	b, _ := json.Marshal(RootHelperTailscaleRequest{Version: 3, ID: id})
	if err := writeRootHelperInboxFile(rootHelperTailscaleRequest(), b); err != nil {
		return RootHelperTailscaleStatus{}, err
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if st, err := ReadRootHelperStatus(); err == nil && st.Tailscale != nil && st.Tailscale.RequestID == id && st.Tailscale.Done {
			if st.Tailscale.Error != "" {
				return *st.Tailscale, errors.New(st.Tailscale.Error)
			}
			return *st.Tailscale, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return RootHelperTailscaleStatus{}, errors.New("no answer")
}
