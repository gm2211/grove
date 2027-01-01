package install

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// The worker's daemon runs `tart run` through Orchard. Homebrew's tart.app is a regular foreground
// app, so WindowServer checks every `tart run` into the console user's session and "Tart" flashes
// in their Dock. Grove therefore runs Tart only from its own copy of the bundle with LSUIElement
// set, re-signed ad hoc with just the virtualization entitlement, put first on the worker's PATH
// through an exec shim (a shim, not a symlink: AppKit must resolve the bundle from its real path).
// Bridged networking (com.apple.vm.networking, a restricted entitlement that cannot survive an
// ad-hoc signature) is unavailable in the copy; grove never uses it.
const (
	groveTartAppName  = "Grove Tart.app"
	groveTartBundleID = "com.gm2211.grove.tart"
	groveTartName     = "Grove Tart"

	upstreamTartBundleID = "com.github.cirruslabs.tart"
	upstreamTartTeamID   = "9M2P8L4D89"

	entVirtualization = "com.apple.security.virtualization"
	entVMNetworking   = "com.apple.vm.networking"
)

func groveTartAppDir(opts Options) string {
	return filepath.Join(opts.homeDir(), "Applications", groveTartAppName)
}

func groveTartExecutable(opts Options) string {
	return filepath.Join(groveTartAppDir(opts), "Contents", "MacOS", "tart")
}

func groveTartInfoPlist(opts Options) string {
	return filepath.Join(groveTartAppDir(opts), "Contents", "Info.plist")
}

func groveTartProvenancePath(opts Options) string {
	return filepath.Join(groveTartAppDir(opts), "Contents", "Resources", "grove-tart-source")
}

// groveTartBinDir holds the exec shim the worker wrapper puts first on PATH.
func groveTartBinDir(opts Options) string { return filepath.Join(opts.ConfigDir(), "tart-bin") }

func groveTartShimPath(opts Options) string { return filepath.Join(groveTartBinDir(opts), "tart") }

// GroveTartPath is the tart the worker runs, the Grove Tart shim its wrapper puts first on PATH,
// for the broker to ask about the worker's VMs through the same one.
func GroveTartPath(opts Options) string { return groveTartShimPath(opts) }

func groveTartEntitlementsPath(opts Options) string {
	return filepath.Join(opts.ConfigDir(), "tart-entitlements.plist")
}

// groveTartShim runs the Grove Tart copy. Before Orchard clones a VM it first removes a leftover of
// that very name: Orchard's names carry the VM's UID and restart count, so one already on disk is
// what a worker that stopped mid-create left behind, and `tart clone` would refuse it ("already
// exists"), which fails the VM for good. Any other name is never touched.
//
// Before a pull, or a clone from a registry (an argument with a "/"), it also asks the control plane
// for the image login again: the wrapper asks only when the worker starts, and one failed answer
// would leave every later pull refused until a restart. The login is read in the shell (no pipe,
// here-document or argument carries it, since /bin/sh backs a here-document with a file) and
// exported to that one tart; with no answer, tart gets whatever TART_REGISTRY_* the shim was given.
// `grove broker pull-login` bounds itself to ten seconds. grove is looked up at run time, this
// user's own copy first as groveExecutable has it, so the shim's text doesn't depend on which
// grove rendered it.
func groveTartShim(opts Options) string {
	return fmt.Sprintf(`#!/bin/sh
tart=%q
%sif [ "$#" -eq 3 ] && [ "$1" = clone ]; then
  case "$3" in
    */*) ;;
    orchard-*)
      if [ -d "${TART_HOME:-$HOME/.tart}/vms/$3" ]; then
        "$tart" stop "$3" >/dev/null 2>&1 || true
        "$tart" delete "$3" >&2 || true
      fi
      ;;
  esac
fi
grove_pull=""
case "${1:-}" in
  pull) grove_pull=1 ;;
  clone)
    for grove_arg in "$@"; do
      case "$grove_arg" in */*) grove_pull=1 ;; esac
    done
    ;;
esac
if [ -n "$grove_pull" ]; then
  grove_bin="$HOME/.local/bin/grove"
  [ -x "$grove_bin" ] || grove_bin=$(command -v grove) || grove_bin=""
  grove_login=""
  if [ -n "$grove_bin" ]; then
    grove_login=$("$grove_bin" broker pull-login 2>/dev/null) || grove_login=""
  fi
  grove_nl='
'
  case "$grove_login" in
    ?*"$grove_nl"?*)
      TART_REGISTRY_USERNAME=${grove_login%%%%"$grove_nl"*}
      TART_REGISTRY_PASSWORD=${grove_login#*"$grove_nl"}
      TART_REGISTRY_PASSWORD=${TART_REGISTRY_PASSWORD%%%%"$grove_nl"*}
      export TART_REGISTRY_USERNAME TART_REGISTRY_PASSWORD
      printf '%%s\n' control-plane 2>/dev/null >%s || true
      ;;
  esac
  unset grove_login
fi
exec "$tart" "$@"
`, groveTartExecutable(opts), vmStorageShim(opts), shQuote(registrySourcePath(opts)))
}

func groveTartEntitlements() string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>` + entVirtualization + `</key>
	<true/>
</dict>
</plist>
`
}

// tartSource is the tart.app the copy is made from.
type tartSource struct {
	App     string // the tart.app bundle, symlinks resolved
	Version string
	CDHash  string
}

func (s tartSource) provenance() string {
	return fmt.Sprintf("source=%s\nversion=%s\ncdhash=%s\n", s.App, s.Version, s.CDHash)
}

var (
	cdhashRE = regexp.MustCompile(`(?m)^CDHash=(\S+)`)
	teamRE   = regexp.MustCompile(`(?m)^TeamIdentifier=(\S+)`)
)

func plutilRaw(ctx context.Context, r Runner, plist, key string) (string, error) {
	stdout, _, err := r.Run(ctx, "/usr/bin/plutil", "-extract", key, "raw", "-o", "-", plist)
	return strings.TrimSpace(stdout), err
}

// brewTartApp is Homebrew's tart.app, or "" when Homebrew has no tart prefix. found says whether
// the bundle is really on disk: `brew --prefix tart` prints a path even for a formula that is not
// installed.
func brewTartApp(ctx context.Context, r Runner) (app string, found bool) {
	stdout, _, err := r.Run(ctx, "brew", "--prefix", "tart")
	prefix := strings.TrimSpace(stdout)
	if err != nil || prefix == "" {
		return "", false
	}
	app = filepath.Join(prefix, "libexec", "tart.app")
	if real, err := filepath.EvalSymlinks(app); err == nil {
		return real, true
	}
	return app, false
}

// pathTartApp is the tart.app that the `tart` on PATH resolves into (a symlink to the bundle's
// executable, as a manual or vendor install leaves), or "". Grove's own copy and its shim are
// never a source.
func pathTartApp(opts Options) string {
	bin, err := opts.lookPath()("tart")
	if err != nil || bin == "" {
		return ""
	}
	real, err := filepath.EvalSymlinks(bin)
	if err != nil {
		return ""
	}
	own := []string{groveTartAppDir(opts), groveTartShimPath(opts)}
	for _, o := range own {
		if resolved, err := filepath.EvalSymlinks(o); err == nil {
			own = append(own, resolved)
		}
	}
	inside := func(path string) bool {
		for _, o := range own {
			if path == o || strings.HasPrefix(path, o+string(filepath.Separator)) {
				return true
			}
		}
		return false
	}
	if inside(real) || inside(bin) {
		return ""
	}
	for dir := filepath.Dir(real); dir != "/" && dir != "." && dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if strings.HasSuffix(dir, ".app") {
			if inside(dir) {
				return ""
			}
			return dir
		}
	}
	return ""
}

// installedTartSource locates the tart.app the copy is made from and, when verify is set, refuses
// anything that is not the genuine, validly signed Cirrus Labs bundle. The candidates are Homebrew's
// (`brew --prefix tart`), grove's own install of the release tarball and the bundle the `tart` on
// PATH resolves into, so a worker whose Tart did not come from Homebrew (or whose Homebrew another
// user owns) heals too; of those present, the newest wins (newestTartApp), in that order on a tie.
// Without verify it only reads the version and code-directory hash (the doctor and the
// idempotency check).
func installedTartSource(ctx context.Context, r Runner, opts Options, verify bool) (tartSource, error) {
	brewApp, found := brewTartApp(ctx, r)
	var candidates []string
	add := func(app string) {
		for _, c := range candidates {
			if c == app {
				return
			}
		}
		candidates = append(candidates, app)
	}
	if found {
		add(brewApp)
	}
	if isDir(groveManagedTartApp(opts)) {
		add(resolvedPath(groveManagedTartApp(opts)))
	}
	if p := pathTartApp(opts); p != "" {
		add(p)
	}
	switch {
	case len(candidates) == 0 && brewApp != "":
		candidates = []string{brewApp}
	case len(candidates) == 0:
		return tartSource{}, fmt.Errorf("found no installed tart.app: `brew --prefix tart` has no Homebrew tart, there is none at %s, and no `tart` on PATH resolves into a .app bundle", groveManagedTartApp(opts))
	}
	return inspectTartApp(ctx, r, newestTartApp(ctx, r, candidates), verify)
}

// newestTartApp is the candidate with the highest version, the first one on a tie or when no
// version reads: a Mac can hold an old Tart beside a newer one (an admin's Homebrew that this user
// can't upgrade, and grove's own install of the pinned release), and the copy must be made from the
// newer, since grove's Orchard passes options an old Tart refuses.
func newestTartApp(ctx context.Context, r Runner, candidates []string) string {
	if len(candidates) == 1 {
		return candidates[0]
	}
	version := func(app string) string {
		v, _ := plutilRaw(ctx, r, filepath.Join(app, "Contents", "Info.plist"), "CFBundleShortVersionString")
		return v
	}
	best, bestVersion := candidates[0], version(candidates[0])
	_, bestKnown := parseVersion(bestVersion)
	for _, app := range candidates[1:] {
		v := version(app)
		if _, ok := parseVersion(v); ok && (!bestKnown || NewerVersion(v, bestVersion)) {
			best, bestVersion, bestKnown = app, v, true
		}
	}
	return best
}

// inspectTartApp reads the version and code-directory hash of the tart.app at app and, when verify
// is set, refuses anything that is not the genuine, validly signed Cirrus Labs bundle: the same
// checks whoever installed it (Homebrew, grove's tarball install, a vendor).
func inspectTartApp(ctx context.Context, r Runner, app string, verify bool) (tartSource, error) {
	s := tartSource{App: app}
	plist := filepath.Join(s.App, "Contents", "Info.plist")
	if verify {
		id, err := plutilRaw(ctx, r, plist, "CFBundleIdentifier")
		if err != nil || id != upstreamTartBundleID {
			return s, fmt.Errorf("refusing %s: bundle identifier %q, want %s", s.App, id, upstreamTartBundleID)
		}
		if _, _, err := r.Run(ctx, "/usr/bin/codesign", "--verify", "--strict", s.App); err != nil {
			return s, fmt.Errorf("refusing %s: its code signature does not verify: %w", s.App, err)
		}
	}
	_, stderr, err := r.Run(ctx, "/usr/bin/codesign", "-dv", s.App)
	if err != nil {
		return s, fmt.Errorf("read %s code signature: %w", s.App, err)
	}
	if verify {
		if m := teamRE.FindStringSubmatch(stderr); m == nil || m[1] != upstreamTartTeamID {
			return s, fmt.Errorf("refusing %s: not signed by team %s", s.App, upstreamTartTeamID)
		}
	}
	if m := cdhashRE.FindStringSubmatch(stderr); m != nil {
		s.CDHash = m[1]
	}
	s.Version, _ = plutilRaw(ctx, r, plist, "CFBundleShortVersionString")
	return s, nil
}

// groveTartCopyProblems lists everything wrong with the installed copy and its shim: the app's
// problems (groveTartAppProblems) and a missing or stale shim.
func groveTartCopyProblems(ctx context.Context, r Runner, opts Options, current *tartSource) []string {
	problems := groveTartAppProblems(ctx, r, opts, current)
	if got, err := os.ReadFile(groveTartShimPath(opts)); err != nil || string(got) != groveTartShim(opts) {
		problems = append(problems, groveTartShimPath(opts)+" is missing or stale")
	}
	return problems
}

// groveTartAppProblems lists what is wrong with the app itself, which only a rebuild fixes: missing,
// unsigned, not background-only, wrong entitlements. current, when non-nil, is the installed tart
// the copy must have been made from.
func groveTartAppProblems(ctx context.Context, r Runner, opts Options, current *tartSource) []string {
	app := groveTartAppDir(opts)
	if info, err := os.Stat(groveTartExecutable(opts)); err != nil || !info.Mode().IsRegular() {
		return []string{app + " is missing"}
	}
	var problems []string
	if v, err := plutilRaw(ctx, r, groveTartInfoPlist(opts), "LSUIElement"); err != nil || v != "true" {
		problems = append(problems, "LSUIElement is not true, so Tart would show in the Dock")
	}
	if _, _, err := r.Run(ctx, "/usr/bin/codesign", "--verify", "--strict", app); err != nil {
		problems = append(problems, "its code signature does not verify")
	} else {
		ents, _, _ := r.Run(ctx, "/usr/bin/codesign", "-d", "--entitlements", ":-", app)
		if !strings.Contains(ents, entVirtualization) || strings.Contains(ents, entVMNetworking) {
			problems = append(problems, "its entitlements are not exactly "+entVirtualization)
		}
	}
	if current != nil {
		got, _ := os.ReadFile(groveTartProvenancePath(opts))
		if string(got) != current.provenance() {
			have := "unknown"
			for _, l := range strings.Split(string(got), "\n") {
				if v, ok := strings.CutPrefix(l, "version="); ok {
					have = v
				}
			}
			problems = append(problems, fmt.Sprintf("it was made from Tart %s, the installed tart.app is %s", have, current.Version))
		}
	}
	return problems
}

func tartHeadlessStep(r Runner, opts Options) Step {
	app := groveTartAppDir(opts)
	return Step{
		Name: "tart-headless-app",
		Description: fmt.Sprintf(
			"Make %s: a copy of the installed tart.app (Homebrew's, grove's own install, or the one `tart` on PATH resolves to; verified genuine: bundle id, signature, team %s) with LSUIElement set so `tart run` never flashes in the Dock, re-signed ad hoc with only %s (bridged networking is unavailable in it), and an exec shim %s the worker puts first on PATH. Re-made when that Tart changes; a stale shim alone is rewritten in place, restarting nothing.",
			app, upstreamTartTeamID, entVirtualization, groveTartShimPath(opts)),
		Check: func(ctx context.Context) (bool, error) {
			src, err := installedTartSource(ctx, r, opts, false)
			if err != nil {
				return false, nil
			}
			return len(groveTartCopyProblems(ctx, r, opts, &src)) == 0, nil
		},
		Apply: func(ctx context.Context) error {
			// The worker runs the shim by path on every tart call, so replacing the file is enough:
			// a restart would drop the keychain unlock it holds in memory, and could cut off jobs.
			if cur, err := installedTartSource(ctx, r, opts, false); err == nil && len(groveTartAppProblems(ctx, r, opts, &cur)) == 0 {
				return writeGroveTartShim(opts)
			}
			src, err := installedTartSource(ctx, r, opts, true)
			if err != nil {
				return err
			}
			return buildGroveTart(ctx, r, opts, src)
		},
	}
}

func buildGroveTart(ctx context.Context, r Runner, opts Options, src tartSource) error {
	dest := groveTartAppDir(opts)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	tmp := dest + ".new"
	_ = os.RemoveAll(tmp)
	defer os.RemoveAll(tmp)
	if _, _, err := r.Run(ctx, "/usr/bin/ditto", src.App, tmp); err != nil {
		return fmt.Errorf("copy %s: %w", src.App, err)
	}
	plist := filepath.Join(tmp, "Contents", "Info.plist")
	for _, kv := range [][]string{
		{"LSUIElement", "-bool", "YES"},
		{"CFBundleIdentifier", "-string", groveTartBundleID},
		{"CFBundleName", "-string", groveTartName},
		{"CFBundleDisplayName", "-string", groveTartName},
	} {
		if _, _, err := r.Run(ctx, "/usr/bin/plutil", "-replace", kv[0], kv[1], kv[2], plist); err != nil {
			return fmt.Errorf("set %s in the Tart copy: %w", kv[0], err)
		}
	}
	// com.apple.vm.networking is restricted: only a provisioning profile allows it, and that cannot
	// survive an ad-hoc signature.
	if err := os.Remove(filepath.Join(tmp, "Contents", "embedded.provisionprofile")); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := writeFile(groveTartEntitlementsPath(opts), groveTartEntitlements()); err != nil {
		return err
	}
	// Provenance goes in before signing: a file added afterwards would break the seal.
	prov := filepath.Join(tmp, "Contents", "Resources", "grove-tart-source")
	if err := os.MkdirAll(filepath.Dir(prov), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(prov, []byte(src.provenance()), 0o644); err != nil {
		return err
	}
	if _, _, err := r.Run(ctx, "/usr/bin/codesign", "--force", "--sign", "-",
		"--entitlements", groveTartEntitlementsPath(opts),
		"--identifier", groveTartBundleID, "--timestamp=none", tmp); err != nil {
		return fmt.Errorf("sign the Tart copy: %w", err)
	}
	old := dest + ".old"
	_ = os.RemoveAll(old)
	if _, err := os.Lstat(dest); err == nil {
		if err := os.Rename(dest, old); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Rename(old, dest)
		return fmt.Errorf("install the Tart copy: %w", err)
	}
	_ = os.RemoveAll(old)
	if err := writeGroveTartShim(opts); err != nil {
		return err
	}
	restartDaemon(ctx, r, orchardWorkerLabel)
	return nil
}

// writeGroveTartShim replaces the shim by rename: a running worker may exec it at any moment.
func writeGroveTartShim(opts Options) error {
	// A config.yaml that can't be read is not "the default place": VMs would land on another disk.
	if _, err := VMStorage(opts); err != nil {
		return err
	}
	if err := os.MkdirAll(groveTartBinDir(opts), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(groveTartBinDir(opts), ".tart-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // gone already once renamed
	_, err = f.WriteString(groveTartShim(opts))
	if err = errors.Join(err, f.Chmod(0o755), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), groveTartShimPath(opts))
}

// checkHeadlessTart is the doctor's view of the same copy.
func checkHeadlessTart(ctx context.Context, r Runner, opts Options) CheckResult {
	const name = "headless-tart"
	const fix = "re-run `grove install --role worker` (after `brew upgrade tart`, too): it re-makes the Grove Tart copy"
	var problems []string
	if cur, err := installedTartSource(ctx, r, opts, false); err != nil {
		problems = groveTartCopyProblems(ctx, r, opts, nil)
	} else {
		problems = groveTartCopyProblems(ctx, r, opts, &cur)
	}
	if b, err := os.ReadFile(workerWrapperPath(opts)); err == nil && !strings.Contains(string(b), workerWrapperTartPathPrefix) {
		problems = append(problems, workerWrapperPath(opts)+" does not put the Grove Tart shim first on PATH")
	}
	if len(problems) > 0 {
		return CheckResult{Name: name, OK: false, Detail: "Tart would flash in the Dock: " + strings.Join(problems, "; "), Remediation: fix}
	}
	return CheckResult{Name: name, OK: true, Detail: groveTartAppDir(opts) + " is background-only, signed with only " + entVirtualization}
}
