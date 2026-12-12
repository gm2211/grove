package install

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// Tailscale's variants, as grove tells them apart. Each updates a different way (see
// roothelperv3.go for the two the root helper updates).
const (
	// TailscaleStandalone is the standalone macOS app (io.tailscale.ipn.macsys): Tailscale's own
	// Developer ID signed pkg, which grove setup installs through the tailscale-app cask.
	TailscaleStandalone = "standalone"
	// TailscaleAppStore is the Mac App Store build (io.tailscale.ipn.macos): only the App Store
	// updates it.
	TailscaleAppStore = "appstore"
	// TailscaleHomebrew is Homebrew's open-source tailscaled, run as a root LaunchDaemon
	// (homebrew.mxcl.tailscale).
	TailscaleHomebrew = "homebrew"
	// TailscaleLinux is a Linux package install (apt, dnf, ...).
	TailscaleLinux = "linux"
	// TailscaleOther is anything else (a tarball, a build from source, install-system-daemon).
	TailscaleOther = "other"
)

const (
	tailscaleAppInfoPlist  = TailscaleAppStoreBundle + "/Contents/Info.plist"
	tailscaleAppMASReceipt = TailscaleAppStoreBundle + "/Contents/_MASReceipt"
	tailscaleStandaloneID  = "io.tailscale.ipn.macsys"
	tailscaleAppStoreID    = "io.tailscale.ipn.macos"
	// TailscaleHomebrewLabel is the LaunchDaemon `sudo brew services start tailscale` installs.
	TailscaleHomebrewLabel = "homebrew.mxcl.tailscale"
)

// tailscalePkgsJSON is Tailscale's package index: the latest stable version of each package.
var tailscalePkgsJSON = "https://pkgs.tailscale.com/stable/?mode=json&os="

// tailscaleVersionRE is a release version: what grove accepts from anywhere before comparing it,
// building a URL from it or showing it.
var tailscaleVersionRE = regexp.MustCompile(`^[0-9]{1,4}\.[0-9]{1,4}\.[0-9]{1,4}$`)

// ValidTailscaleVersion reports whether v is a plain release version (1.106.5).
func ValidTailscaleVersion(v string) bool { return tailscaleVersionRE.MatchString(v) }

// TailscaleShortVersion is the release part of a Tailscale long version
// ("1.106.4-t88274021a-g0d21e28df" is 1.106.4), or "" when it has none.
func TailscaleShortVersion(long string) string {
	v, _, _ := strings.Cut(strings.TrimSpace(long), "-")
	if !ValidTailscaleVersion(v) {
		return ""
	}
	return v
}

// TailscaleInfo is what this machine's Tailscale says about itself, read without root.
type TailscaleInfo struct {
	Variant string
	// Version is the running daemon's release version (status --json's Version).
	Version string
	// Installed is the version on disk when it is not the one running (an app installed but not
	// relaunched yet), else "".
	Installed string
	// Node is this machine's MagicDNS name, without the trailing dot.
	Node         string
	BackendState string
	// AutoUpdate is Tailscale's own auto-update preference (AutoUpdate.Apply): "on", "off", or ""
	// when it can't be read.
	AutoUpdate string
	// ControlLatest is the latest version Tailscale's coordination server tells this node about
	// (ClientVersion.LatestVersion), when it says one. Homebrew's build says nothing (it reports
	// RunningLatest whatever it runs), so the package index is what grove compares against.
	ControlLatest string
}

// tailscaleInspect is where InspectTailscale looks; tests replace it.
type tailscaleInspect struct {
	goos   string
	exists func(string) bool
	cli    func() (string, error)
}

func defaultTailscaleInspect() tailscaleInspect {
	return tailscaleInspect{goos: runtime.GOOS, exists: defaultPathExists, cli: func() (string, error) { return FindTailscale(nil, nil) }}
}

// TailscaleVariant names this machine's Tailscale variant from the files it installs.
func TailscaleVariant(ctx context.Context, r Runner) string {
	return defaultTailscaleInspect().variant(ctx, r, "")
}

func (ti tailscaleInspect) variant(ctx context.Context, r Runner, cli string) string {
	if ti.goos == "linux" {
		return TailscaleLinux
	}
	if ti.goos != "darwin" {
		return TailscaleOther
	}
	if ti.exists(TailscaleAppStoreBundle) {
		if ti.exists(tailscaleAppMASReceipt) {
			return TailscaleAppStore
		}
		id, _, err := r.Run(ctx, "/usr/bin/plutil", "-extract", "CFBundleIdentifier", "raw", "-o", "-", tailscaleAppInfoPlist)
		switch strings.TrimSpace(id) {
		case tailscaleStandaloneID:
			return TailscaleStandalone
		case tailscaleAppStoreID:
			return TailscaleAppStore
		}
		if err == nil {
			return TailscaleOther
		}
	}
	if InHomebrewCellar(resolveLink(cli)) || ti.exists("/Library/LaunchDaemons/"+TailscaleHomebrewLabel+".plist") {
		return TailscaleHomebrew
	}
	return TailscaleOther
}

func resolveLink(p string) string {
	if p == "" {
		return ""
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// InspectTailscale reads this machine's Tailscale: variant, running version, node name, backend
// state and its own auto-update preference. Nothing it runs needs root.
func InspectTailscale(ctx context.Context, r Runner) (TailscaleInfo, error) {
	return defaultTailscaleInspect().inspect(ctx, r)
}

func (ti tailscaleInspect) inspect(ctx context.Context, r Runner) (TailscaleInfo, error) {
	cli, err := ti.cli()
	if err != nil {
		info := TailscaleInfo{Variant: ti.variant(ctx, r, "")}
		return info, err
	}
	info := TailscaleInfo{Variant: ti.variant(ctx, r, cli)}
	out, _, err := r.Run(ctx, cli, "status", "--json", "--peers=false")
	if err != nil {
		return info, fmt.Errorf("tailscale status: %w", err)
	}
	var st struct {
		Version      string
		BackendState string
		Self         struct{ DNSName string }
		// ClientVersion is nil on builds the coordination server tells nothing.
		ClientVersion *struct {
			LatestVersion string
		}
	}
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		return info, fmt.Errorf("parse tailscale status: %w", err)
	}
	info.Version = TailscaleShortVersion(st.Version)
	info.BackendState = st.BackendState
	info.Node = strings.TrimSuffix(st.Self.DNSName, ".")
	if st.ClientVersion != nil && ValidTailscaleVersion(st.ClientVersion.LatestVersion) {
		info.ControlLatest = st.ClientVersion.LatestVersion
	}
	if prefs, _, err := r.Run(ctx, cli, "debug", "prefs"); err == nil {
		var p struct {
			AutoUpdate struct{ Apply *bool }
		}
		if json.Unmarshal([]byte(prefs), &p) == nil {
			info.AutoUpdate = "off"
			if p.AutoUpdate.Apply != nil && *p.AutoUpdate.Apply {
				info.AutoUpdate = "on"
			}
		}
	}
	if info.Variant == TailscaleStandalone {
		if v, _, err := r.Run(ctx, "/usr/bin/plutil", "-extract", "CFBundleShortVersionString", "raw", "-o", "-", tailscaleAppInfoPlist); err == nil {
			if v = strings.TrimSpace(v); ValidTailscaleVersion(v) && v != info.Version {
				info.Installed = v
			}
		}
	}
	return info, nil
}

// tailscalePackages is the part of pkgs.tailscale.com's index grove reads.
type tailscalePackages struct {
	Version         string
	MacZipsVersion  string
	TarballsVersion string
}

// TailscaleLatestURL is the index LatestTailscale reads for goos.
func TailscaleLatestURL(goos string) string { return tailscalePkgsJSON + goos }

// tailscaleHTTP fetches Tailscale's package index and packages; tests replace it.
var tailscaleHTTP = &http.Client{
	Timeout: 30 * time.Second,
	// Never follow a redirect: every URL grove fetches from Tailscale is on pkgs.tailscale.com.
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// LatestTailscale is the latest stable Tailscale release for goos, from Tailscale's own package
// index: the macOS pkg's version on darwin, the tarballs' on Linux, else the track's.
func LatestTailscale(ctx context.Context, goos string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, TailscaleLatestURL(goos), nil)
	if err != nil {
		return "", err
	}
	resp, err := tailscaleHTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("look up the latest Tailscale: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("look up the latest Tailscale: pkgs.tailscale.com answered %s", resp.Status)
	}
	var p tailscalePackages
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&p); err != nil {
		return "", fmt.Errorf("look up the latest Tailscale: %w", err)
	}
	v := p.Version
	switch goos {
	case "darwin":
		if p.MacZipsVersion != "" {
			v = p.MacZipsVersion
		}
	case "linux":
		if p.TarballsVersion != "" {
			v = p.TarballsVersion
		}
	}
	if !ValidTailscaleVersion(v) {
		return "", errors.New("look up the latest Tailscale: pkgs.tailscale.com named no release version")
	}
	return v, nil
}

// RootHelperUpdatesTailscale reports whether a root helper that reads Tailscale update requests
// (version 3) is installed for opts' worker user.
func RootHelperUpdatesTailscale(opts Options) bool {
	cfg, ok := RootHelperFor(opts)
	if !ok {
		return false
	}
	st, err := ReadRootHelperStatus()
	if err != nil || st.User != cfg.User {
		return false
	}
	for _, v := range st.Accepts {
		if v == rootHelperVersionV3 {
			return true
		}
	}
	return false
}

// RootHelperLacksTailscale reports whether a root helper is installed for opts' worker user but
// predates Tailscale updates, so one admin reinstall (`grove doctor --fix`) would add them.
func RootHelperLacksTailscale(opts Options) bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	if _, ok := RootHelperFor(opts); !ok {
		return false
	}
	return !RootHelperUpdatesTailscale(opts)
}

// RootHelperWantedForTailscale reports whether this Mac runs a Tailscale the root helper updates
// but has no helper that does, so `grove doctor --fix` should install the current one.
func RootHelperWantedForTailscale(ctx context.Context, r Runner, opts Options) bool {
	if runtime.GOOS != "darwin" || RootHelperUpdatesTailscale(opts) {
		return false
	}
	return TailscaleUpdateBlocked(TailscaleVariant(ctx, r)) == ""
}

// TailscaleUpdateBlocked says whether the root helper can update variant, and why not when it can't.
func TailscaleUpdateBlocked(variant string) string {
	switch variant {
	case TailscaleStandalone, TailscaleHomebrew:
		return ""
	case TailscaleAppStore:
		return "the Mac App Store build updates only through the App Store; turn on automatic updates in the App Store's settings on that Mac, or switch it to the standalone app"
	case "":
		return "Tailscale was not found"
	default:
		return "grove updates the standalone macOS app and Homebrew's tailscaled only"
	}
}
