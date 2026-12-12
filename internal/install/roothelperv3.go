package install

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Root helper request version 3: update this Mac's Tailscale, now.
//
// A request carries one thing, a random id, so the helper can tell a new request from the one it
// already answered. Everything else is the helper's own to find out, as root, from fixed paths:
// which Tailscale this Mac runs, which version is the latest, and where it comes from. The
// worker user can only make the helper do, sooner, what Tailscale's own updater or Homebrew would
// do anyway:
//
//	standalone app  download Tailscale-<latest>-macos.pkg from pkgs.tailscale.com (the version
//	                from pkgs.tailscale.com's own index, never newer-or-older from the request),
//	                check that Apple's pkgutil says it is signed with Tailscale Inc.'s Developer ID
//	                Installer certificate (team W5364U7YZB) and notarized, then `installer` it.
//	                That is the same pkg, installed the same way, as the tailscale-app cask and
//	                the app's own Sparkle updater. Never a downgrade: only a newer version.
//	Homebrew        `brew upgrade --formula tailscale` as the Homebrew prefix's owner (never root:
//	                Homebrew refuses root, and root must not run the prefix's code), then restart
//	                the homebrew.mxcl.tailscale LaunchDaemon that already runs the formula's
//	                tailscaled as root at boot. If the new tailscaled does not start, the helper
//	                points the formula back at the old version (kept: no cleanup) and restarts it.
//	App Store       refused: only the App Store updates it.
//
// The trust in what gets installed is Tailscale's signature (or Homebrew's, as at every boot), never
// the worker user's: a worker user may hold a GitHub login that can put commits on grove's main, so
// the helper never installs grove releases, but it cannot sign a pkg as Tailscale.
//
// The update runs on this Mac, inside the helper, so a tailnet that drops while tailscaled
// restarts strands nothing: the helper finishes, checks the daemon came back, and writes its
// status; the worker's broker reports it on its next poll.

const rootHelperVersionV3 = 3

// tailscaleInstallerCert is Tailscale Inc.'s Developer ID Installer certificate, the pkg's leaf.
const tailscaleInstallerCert = "Developer ID Installer: Tailscale Inc. (W5364U7YZB)"

// rootHelperTailscaleTimeout bounds one update: a download, an install, a restart.
const rootHelperTailscaleTimeout = 20 * time.Minute

// rootHelperMaxPkg bounds the pkg download (Tailscale's is ~60 MB).
const rootHelperMaxPkg = 1 << 30

// Package variables so tests can stand in for root's world.
var (
	rootHelperTailscaleApp = TailscaleAppStoreBundle
	rootHelperBrewPrefixes = []string{"/opt/homebrew", "/usr/local"}
	tailscalePkgBase       = "https://pkgs.tailscale.com/stable/"
	// rootHelperLatestTailscale is the helper's own look-up of the latest release.
	rootHelperLatestTailscale = func(ctx context.Context) (string, error) { return LatestTailscale(ctx, "darwin") }
	rootHelperDaemonWait      = 60 * time.Second
	rootHelperOwnerName       = func(uid uint32) (string, error) {
		u, err := user.LookupId(strconv.FormatUint(uint64(uid), 10))
		if err != nil {
			return "", err
		}
		return u.Username, nil
	}
)

var tailscaleRequestIDRE = regexp.MustCompile(`^[0-9a-f]{32}$`)

func rootHelperTailscaleRequest() string { return filepath.Join(rootHelperInbox(), "tailscale.json") }
func rootHelperTailscaleDir() string     { return filepath.Join(rootHelperState(), "tailscale") }

// RootHelperTailscaleRequest is a version 3 request: update Tailscale. Unknown fields are refused.
type RootHelperTailscaleRequest struct {
	Version int    `json:"version"`
	ID      string `json:"id"`
}

// RootHelperTailscaleStatus is what the helper did with the last version 3 request. It names the
// request by its id and holds versions and a one-line error, never request text.
type RootHelperTailscaleStatus struct {
	RequestID string    `json:"requestID"`
	Done      bool      `json:"done"`
	Variant   string    `json:"variant,omitempty"`
	From      string    `json:"from,omitempty"`
	To        string    `json:"to,omitempty"`
	Error     string    `json:"error,omitempty"`
	At        time.Time `json:"at,omitzero"`
}

// --- the user's side ---

// NewTailscaleRequestID is a fresh request id.
func NewTailscaleRequestID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// SubmitRootHelperTailscale asks the helper to update Tailscale and waits for its answer, up to
// wait. It returns the helper's status for the request.
func SubmitRootHelperTailscale(ctx context.Context, opts Options, id string, wait time.Duration) (RootHelperTailscaleStatus, error) {
	if !RootHelperUpdatesTailscale(opts) {
		return RootHelperTailscaleStatus{}, errors.New("this Mac's root helper predates Tailscale updates; `grove doctor --fix` on it installs the current one (one admin password)")
	}
	b, err := json.Marshal(RootHelperTailscaleRequest{Version: rootHelperVersionV3, ID: id})
	if err != nil {
		return RootHelperTailscaleStatus{}, err
	}
	if err := writeRootHelperInboxFile(rootHelperTailscaleRequest(), b); err != nil {
		return RootHelperTailscaleStatus{}, err
	}
	deadline := time.Now().Add(wait)
	for {
		if st, err := ReadRootHelperStatus(); err == nil && st.Tailscale != nil && st.Tailscale.RequestID == id && st.Tailscale.Done {
			if st.Tailscale.Error != "" {
				return *st.Tailscale, errors.New(st.Tailscale.Error)
			}
			return *st.Tailscale, nil
		}
		if time.Now().After(deadline) {
			return RootHelperTailscaleStatus{}, fmt.Errorf("%s has not finished the Tailscale update in %s", RootHelperLabel, wait)
		}
		select {
		case <-ctx.Done():
			return RootHelperTailscaleStatus{}, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// --- root's side ---

// readRootHelperTailscale reads inbox/tailscale.json under the same rules as request.json.
func readRootHelperTailscale(cfg RootHelperConfig) (*RootHelperTailscaleRequest, error) {
	b, err := readRootHelperInboxFile(cfg, rootHelperTailscaleRequest())
	if err != nil {
		return nil, err
	}
	var req RootHelperTailscaleRequest
	if err := strictJSON(b, &req); err != nil {
		return nil, fmt.Errorf("tailscale.json: %v", err)
	}
	if req.Version != rootHelperVersionV3 {
		return nil, fmt.Errorf("tailscale.json: version %d is not 3", req.Version)
	}
	if !tailscaleRequestIDRE.MatchString(req.ID) {
		return nil, errors.New("tailscale.json: id is not 32 lowercase hex digits")
	}
	return &req, nil
}

// rootHelperTailscalePending is the Tailscale request the helper has yet to answer, or nil. A
// request whose id the last status already answered is not run again (the helper runs every five
// minutes, and an update is not a state to keep re-applying).
func rootHelperTailscalePending(cfg RootHelperConfig, prev *RootHelperTailscaleStatus) (*RootHelperTailscaleRequest, *RootHelperTailscaleStatus) {
	req, err := readRootHelperTailscale(cfg)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, prev
	case err != nil:
		return nil, &RootHelperTailscaleStatus{Done: true, Error: "request refused: " + err.Error(), At: time.Now().UTC()}
	case prev != nil && prev.RequestID == req.ID && prev.Done:
		return nil, prev
	}
	return req, nil
}

// rootHelperUpdateTailscale updates this Mac's Tailscale, as root, from what it finds on disk.
func rootHelperUpdateTailscale(ctx context.Context, r Runner, cfg RootHelperConfig, id string) *RootHelperTailscaleStatus {
	ctx, cancel := context.WithTimeout(ctx, rootHelperTailscaleTimeout)
	defer cancel()
	st := &RootHelperTailscaleStatus{RequestID: id, Done: true}
	defer func() { st.At = time.Now().UTC() }()
	switch {
	case homebrewTailscaleLoaded(ctx, r):
		st.Variant = TailscaleHomebrew
		st.From, st.To, st.Error = errString(updateHomebrewTailscale(ctx, r, cfg))
	case dirExists(filepath.Join(rootHelperTailscaleApp, "Contents", "_MASReceipt")):
		st.Variant, st.Error = TailscaleAppStore, TailscaleUpdateBlocked(TailscaleAppStore)
	case dirExists(rootHelperTailscaleApp):
		st.Variant = TailscaleStandalone
		st.From, st.To, st.Error = errString(updateStandaloneTailscale(ctx, r))
	default:
		st.Error = "no Tailscale the helper updates was found (the standalone app in /Applications, or Homebrew's " + TailscaleHomebrewLabel + ")"
	}
	return st
}

func errString(from, to string, err error) (string, string, string) {
	if err != nil {
		return from, to, err.Error()
	}
	return from, to, ""
}

func dirExists(p string) bool {
	info, err := os.Lstat(p)
	return err == nil && info.IsDir()
}

// standaloneVersion is the installed app's version and bundle id, read from its Info.plist.
func standaloneVersion(ctx context.Context, r Runner) (string, error) {
	plist := filepath.Join(rootHelperTailscaleApp, "Contents", "Info.plist")
	id, _, err := r.Run(ctx, "/usr/bin/plutil", "-extract", "CFBundleIdentifier", "raw", "-o", "-", plist)
	if err != nil || strings.TrimSpace(id) != tailscaleStandaloneID {
		return "", fmt.Errorf("%s is not the standalone Tailscale app (%s)", rootHelperTailscaleApp, tailscaleStandaloneID)
	}
	v, _, err := r.Run(ctx, "/usr/bin/plutil", "-extract", "CFBundleShortVersionString", "raw", "-o", "-", plist)
	v = strings.TrimSpace(v)
	if err != nil || !ValidTailscaleVersion(v) {
		return "", errors.New("cannot read the installed Tailscale app's version")
	}
	return v, nil
}

func updateStandaloneTailscale(ctx context.Context, r Runner) (from, to string, err error) {
	from, err = standaloneVersion(ctx, r)
	if err != nil {
		return "", "", err
	}
	latest, err := rootHelperLatestTailscale(ctx)
	if err != nil {
		return from, "", err
	}
	if !NewerVersion(latest, from) {
		return from, from, nil // already the latest: nothing to do
	}
	dir := rootHelperTailscaleDir()
	if err := tailscalePkgDir(dir); err != nil {
		return from, "", err
	}
	pkg := filepath.Join(dir, "Tailscale-"+latest+"-macos.pkg")
	defer os.Remove(pkg)
	if err := downloadTailscalePkg(ctx, tailscalePkgBase+"Tailscale-"+latest+"-macos.pkg", pkg); err != nil {
		return from, "", err
	}
	if err := verifyTailscalePkg(ctx, r, pkg); err != nil {
		return from, "", err
	}
	if _, stderr, err := r.Run(ctx, "/usr/sbin/installer", "-pkg", pkg, "-target", "/"); err != nil {
		return from, "", fmt.Errorf("installer: %v: %s", err, oneLine(stderr))
	}
	to, err = standaloneVersion(ctx, r)
	if err != nil {
		return from, "", err
	}
	if to != latest {
		return from, to, fmt.Errorf("the installer finished but the app reports %s, not %s", to, latest)
	}
	return from, to, nil
}

// downloadTailscalePkg fetches url into dst, a new file in root's directory, capped.
func downloadTailscalePkg(ctx context.Context, url, dst string) error {
	_ = os.Remove(dst)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := tailscaleHTTP.Do(req)
	if err != nil {
		return fmt.Errorf("download the Tailscale pkg: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download the Tailscale pkg: pkgs.tailscale.com answered %s", resp.Status)
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(resp.Body, rootHelperMaxPkg+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("download the Tailscale pkg: %w", err)
	}
	if n > rootHelperMaxPkg {
		return errors.New("download the Tailscale pkg: it is larger than any Tailscale pkg")
	}
	return nil
}

// verifyTailscalePkg accepts pkg only when Apple's pkgutil says it is signed for distribution with
// Tailscale Inc.'s Developer ID Installer certificate as the leaf, chained to Apple's root, and
// notarized.
func verifyTailscalePkg(ctx context.Context, r Runner, pkg string) error {
	out, _, err := r.Run(ctx, "/usr/sbin/pkgutil", "--check-signature", pkg)
	if err != nil {
		return fmt.Errorf("the downloaded pkg's signature does not check out: %v", err)
	}
	var leaf, root string
	status, notarized := false, false
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "Status: signed by a developer certificate issued by Apple for distribution":
			status = true
		case line == "Notarization: trusted by the Apple notary service":
			notarized = true
		case strings.HasPrefix(line, "1. "):
			leaf = strings.TrimPrefix(line, "1. ")
		case strings.HasPrefix(line, "3. "):
			root = strings.TrimPrefix(line, "3. ")
		}
	}
	switch {
	case !status:
		return errors.New("the downloaded pkg is not signed with an Apple-issued distribution certificate")
	case !notarized:
		return errors.New("the downloaded pkg is not notarized by Apple")
	case leaf != tailscaleInstallerCert:
		return fmt.Errorf("the downloaded pkg is not signed by %s", tailscaleInstallerCert)
	case root != "Apple Root CA":
		return errors.New("the downloaded pkg's certificate does not chain to Apple Root CA")
	}
	return nil
}

func oneLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return cleanLine(s)
}

func cleanLine(s string) string {
	if len(s) > 300 {
		s = s[:300]
	}
	return strings.Map(func(c rune) rune {
		if c < 0x20 || c == 0x7f {
			return ' '
		}
		return c
	}, s)
}

// homebrewTailscaleLoaded reports whether Homebrew's tailscaled LaunchDaemon is installed (a
// root-owned plist) and loaded in the system domain.
func homebrewTailscaleLoaded(ctx context.Context, r Runner) bool {
	info, err := os.Lstat(filepath.Join(daemonsDir(), TailscaleHomebrewLabel+".plist"))
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || !rootHelperOwnerOK(st) {
		return false
	}
	_, _, err = r.Run(ctx, "/bin/launchctl", "print", "system/"+TailscaleHomebrewLabel)
	return err == nil
}

// homebrewTailscale is the Homebrew prefix whose tailscale formula is installed, and its owner.
func homebrewTailscale() (prefix string, owner uint32, err error) {
	for _, p := range rootHelperBrewPrefixes {
		if _, err := os.Lstat(filepath.Join(p, "opt", "tailscale")); err != nil {
			continue
		}
		if _, err := os.Lstat(filepath.Join(p, "bin", "brew")); err != nil {
			continue
		}
		info, err := os.Lstat(p)
		if err != nil || !info.IsDir() {
			continue
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Uid == 0 {
			return "", 0, fmt.Errorf("%s belongs to root; Homebrew never runs as root", p)
		}
		return p, st.Uid, nil
	}
	return "", 0, errors.New("no Homebrew prefix with the tailscale formula was found")
}

var kegVersionRE = regexp.MustCompile(`^([0-9]{1,4}\.[0-9]{1,4}\.[0-9]{1,4})(_[0-9]{1,4})?$`)

// homebrewTailscaleKeg is the keg <prefix>/opt/tailscale points at, and its release version.
func homebrewTailscaleKeg(prefix string) (keg, version string, err error) {
	link, err := os.Readlink(filepath.Join(prefix, "opt", "tailscale"))
	if err != nil {
		return "", "", fmt.Errorf("read %s/opt/tailscale: %w", prefix, err)
	}
	keg = filepath.Base(link)
	m := kegVersionRE.FindStringSubmatch(keg)
	if m == nil || filepath.Base(filepath.Dir(link)) != "tailscale" {
		return "", "", fmt.Errorf("%s/opt/tailscale does not point at a tailscale keg", prefix)
	}
	return keg, m[1], nil
}

func updateHomebrewTailscale(ctx context.Context, r Runner, cfg RootHelperConfig) (from, to string, err error) {
	prefix, uid, err := homebrewTailscale()
	if err != nil {
		return "", "", err
	}
	owner, err := rootHelperOwnerName(uid)
	if err != nil {
		return "", "", fmt.Errorf("cannot name the owner of %s: %w", prefix, err)
	}
	oldKeg, from, err := homebrewTailscaleKeg(prefix)
	if err != nil {
		return "", "", err
	}
	// As the prefix's owner, with sudo's clean environment plus the two settings that keep the old
	// keg (the way back) and the output short.
	_, stderr, err := r.Run(ctx, "/usr/bin/sudo", "-u", owner, "-H", "--", "/usr/bin/env",
		"HOMEBREW_NO_INSTALL_CLEANUP=1", "HOMEBREW_NO_ENV_HINTS=1",
		"PATH="+filepath.Join(prefix, "bin")+":/usr/bin:/bin:/usr/sbin:/sbin",
		filepath.Join(prefix, "bin", "brew"), "upgrade", "--formula", "tailscale")
	if err != nil {
		return from, "", fmt.Errorf("brew upgrade tailscale (as %s): %v: %s", owner, err, oneLine(stderr))
	}
	newKeg, to, err := homebrewTailscaleKeg(prefix)
	if err != nil {
		return from, "", err
	}
	if newKeg == oldKeg {
		return from, to, nil // Homebrew has nothing newer yet
	}
	if err := restartHomebrewTailscale(ctx, r); err == nil {
		return from, to, nil
	} else {
		// The way back: the formula's old keg, kept by HOMEBREW_NO_INSTALL_CLEANUP.
		optLink := filepath.Join(prefix, "opt", "tailscale")
		if _, _, lerr := r.Run(ctx, "/usr/bin/sudo", "-u", owner, "--", "/bin/ln", "-sfn", "../Cellar/tailscale/"+oldKeg, optLink); lerr != nil {
			return from, to, fmt.Errorf("the new tailscaled %s did not start (%v), and pointing %s back at %s failed: %v", to, err, optLink, oldKeg, lerr)
		}
		if rerr := restartHomebrewTailscale(ctx, r); rerr != nil {
			return from, to, fmt.Errorf("the new tailscaled %s did not start (%v); went back to %s, which did not start either: %v", to, err, from, rerr)
		}
		return from, from, fmt.Errorf("the new tailscaled %s did not start (%v); went back to %s", to, err, from)
	}
}

// restartHomebrewTailscale restarts Homebrew's tailscaled and waits for launchd to say it runs.
func restartHomebrewTailscale(ctx context.Context, r Runner) error {
	if _, stderr, err := r.Run(ctx, "/bin/launchctl", "kickstart", "-k", "system/"+TailscaleHomebrewLabel); err != nil {
		return fmt.Errorf("launchctl kickstart: %v: %s", err, oneLine(stderr))
	}
	deadline := time.Now().Add(rootHelperDaemonWait)
	for {
		// Give the new process a moment: a binary that crashes at start shows "running" briefly.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(rootHelperPoll * 5):
		}
		out, _, err := r.Run(ctx, "/bin/launchctl", "print", "system/"+TailscaleHomebrewLabel)
		if err == nil && strings.Contains(out, "state = running") {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("launchd does not show it running")
		}
	}
}

// writeRootHelperInboxFile puts b at path in the helper's inbox (a new file renamed into place).
func writeRootHelperInboxFile(path string, b []byte) error {
	tmp, err := os.CreateTemp(rootHelperInbox(), ".request-*")
	if err != nil {
		return fmt.Errorf("write a request for %s: %w", RootHelperLabel, err)
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

// tailscalePkgDir makes the root-only directory the pkg is downloaded into (rootDir, with the
// chown through rootHelperChown so tests can stand in for root).
func tailscalePkgDir(dir string) error {
	if info, err := os.Lstat(dir); err == nil && !info.IsDir() {
		return fmt.Errorf("%s exists and is not a directory", dir)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := rootHelperChown(dir, 0, 0); err != nil {
		return err
	}
	return os.Chmod(dir, 0o700)
}
