package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// grove updates itself where its binary is this user's own file (a release tarball copied in
// place, e.g. ~/.local/bin/grove): it downloads the newer release's archive, verifies it against
// that release's checksums.txt and against its build provenance attestation (internal/provenance:
// only an archive grove's release workflow built from main), checks that the new binary runs and
// reports the expected version,
// keeps the old one beside it as grove.<old>.bak, and renames the new one over it. A Homebrew
// install is left to `brew upgrade` (the Cellar belongs to whoever runs brew), and a development
// build never updates.

// groveLatestURL redirects to the latest release's page, .../releases/tag/vX.Y.Z: no API, no
// token, no rate limit worth the name.
const groveLatestURL = "https://github.com/gm2211/grove/releases/latest"

var releaseTagRE = regexp.MustCompile(`/releases/tag/(v\d+\.\d+\.\d+)$`)

// LatestGroveRelease returns the newest released version, as "vX.Y.Z".
func LatestGroveRelease(ctx context.Context, r Runner) (string, error) {
	stdout, _, err := r.Run(ctx, "curl", "-fsSL", "--proto", "=https", "--tlsv1.2", "-o", "/dev/null", "-w", "%{url_effective}", groveLatestURL)
	if err != nil {
		return "", fmt.Errorf("look up the latest grove release: %w", err)
	}
	m := releaseTagRE.FindStringSubmatch(strings.TrimSpace(stdout))
	if m == nil {
		return "", fmt.Errorf("look up the latest grove release: %s led to %q, not a release", groveLatestURL, strings.TrimSpace(stdout))
	}
	return m[1], nil
}

// parseVersion reads "vX.Y.Z" or "X.Y.Z"; anything else (dev, a -next snapshot) is not a release.
func parseVersion(v string) (out [3]int, ok bool) {
	parts := strings.Split(strings.TrimPrefix(strings.TrimSpace(v), "v"), ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// NewerVersion reports whether release version candidate is newer than current. False when either
// isn't a plain release version: a development build is never replaced.
func NewerVersion(candidate, current string) bool {
	a, okA := parseVersion(candidate)
	b, okB := parseVersion(current)
	if !okA || !okB {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

// ErrHomebrew is what SelfUpdatable wraps for a binary that is Homebrew's to upgrade.
var ErrHomebrew = errors.New("Homebrew's")

// InHomebrewCellar reports whether exe (symlinks resolved) is a file of an installed Homebrew
// formula: <prefix>/Cellar/<formula>/<version>/…. Homebrew installs every formula there and links
// it from <prefix>/bin, so a resolved path says it reliably. A path that merely has "homebrew" in
// it (a user named homebrew, a copy someone put under /opt/homebrew by hand) is not Homebrew's.
func InHomebrewCellar(exe string) bool {
	parts := strings.Split(filepath.ToSlash(filepath.Clean(exe)), "/")
	for i, part := range parts {
		// Cellar, formula, version and at least the file itself.
		if part == "Cellar" && i > 0 && len(parts)-i >= 4 {
			return true
		}
	}
	return false
}

// SelfUpdatable says why the grove binary at exe (symlinks resolved) can't be replaced by this
// user, or returns nil. A Homebrew binary's error wraps ErrHomebrew.
func SelfUpdatable(exe string) error {
	if InHomebrewCellar(exe) {
		return fmt.Errorf("%s is %w; upgrade it with `brew upgrade grove`", exe, ErrHomebrew)
	}
	info, err := os.Lstat(exe)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", exe)
	}
	probe, err := os.CreateTemp(filepath.Dir(exe), ".grove-update-probe-")
	if err != nil {
		return fmt.Errorf("%s: its directory is not writable by this user", exe)
	}
	probe.Close()
	os.Remove(probe.Name())
	return nil
}

// UserGroveBin is where grove keeps a copy of itself that this user owns, ~/.local/bin/grove: the
// copy a self-update installs when the running grove is Homebrew's and this user can't upgrade
// Homebrew (a worker user like argos, with the brew prefix owned by an admin). Once it exists, the
// worker's daemons or agents are rendered to run it (groveExecutable), so later updates replace it
// in place.
func UserGroveBin(opts Options) string {
	return filepath.Join(opts.homeDir(), ".local", "bin", "grove")
}

// userOwnedRegularFile reports whether path is a regular file (not a link) owned by uid.
func userOwnedRegularFile(path string, uid int) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == uid
}

// HomebrewTakeoverTarget says whether a Homebrew grove's update can go to UserGroveBin instead:
// the directory can be made and written by this user, and anything already there is this user's
// own regular file.
func HomebrewTakeoverTarget(opts Options) (string, error) {
	dest := UserGroveBin(opts)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return "", fmt.Errorf("make %s: %w", filepath.Dir(dest), err)
	}
	if _, err := os.Lstat(dest); err == nil {
		if !userOwnedRegularFile(dest, os.Getuid()) {
			return "", fmt.Errorf("%s exists and is not this user's own regular file", dest)
		}
		return dest, SelfUpdatable(dest)
	}
	probe, err := os.CreateTemp(filepath.Dir(dest), ".grove-update-probe-")
	if err != nil {
		return "", fmt.Errorf("%s: its directory is not writable by this user", dest)
	}
	probe.Close()
	os.Remove(probe.Name())
	return dest, nil
}

// InstalledGroveVersion asks the binary at exe for its version ("X.Y.Z", as `grove --version`
// prints it).
func InstalledGroveVersion(ctx context.Context, r Runner, exe string) (string, error) {
	stdout, _, err := r.Run(ctx, exe, "--version")
	if err != nil {
		return "", err
	}
	fields := strings.Fields(stdout)
	if len(fields) == 0 {
		return "", errors.New("no version printed")
	}
	return strings.TrimPrefix(fields[len(fields)-1], "v"), nil
}

// SelfUpdate replaces the grove binary at exe with release target ("vX.Y.Z") for opts' platform.
// Nothing is installed unless the archive matches the release's checksums.txt, GitHub holds a
// build provenance attestation showing grove's release workflow built it from main
// (fetchReleaseAsset), the extracted binary reports target as its version, and it accepts this
// machine's settings (Preflight). The replaced binary is kept as <exe>.<its version>.bak.
func SelfUpdate(ctx context.Context, r Runner, opts Options, exe, target string, out io.Writer) error {
	if _, err := os.Lstat(exe); errors.Is(err, os.ErrNotExist) && exe == UserGroveBin(opts) {
		// A first install of this user's own copy (HomebrewTakeoverTarget checked the directory).
	} else if err := SelfUpdatable(exe); err != nil {
		return err
	}
	want := strings.TrimPrefix(target, "v")
	if _, ok := parseVersion(want); !ok {
		return fmt.Errorf("%q is not a release version", target)
	}
	rel := opts
	rel.GroveVersion = want
	fmt.Fprintf(out, "downloading grove %s\n", want)
	staged, d, err := fetchReleaseAsset(ctx, r, rel, fmt.Sprintf("grove_%s_%s.tar.gz", opts.goos(), opts.goarch()))
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "grove %s: checksum and build provenance verified\n", want)
	defer os.Remove(staged)

	tmp, err := os.MkdirTemp(filepath.Dir(exe), ".grove-update-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if _, _, err := r.Run(ctx, "tar", "-xzf", staged, "-C", tmp, "grove"); err != nil {
		return fmt.Errorf("extract %s: %w", d.File, err)
	}
	fresh := filepath.Join(tmp, "grove")
	if _, _, err := r.Run(ctx, "chmod", "755", fresh); err != nil {
		return err
	}
	got, err := InstalledGroveVersion(ctx, r, fresh)
	if err != nil {
		return fmt.Errorf("the downloaded grove does not run: %w", err)
	}
	if got != want {
		return fmt.Errorf("the downloaded grove reports version %s, want %s", got, want)
	}
	if err := Preflight(ctx, r, fresh); err != nil {
		return fmt.Errorf("grove %s is not installed, this machine keeps the one it has: %w", want, err)
	}

	if old, err := InstalledGroveVersion(ctx, r, exe); err == nil && old != "" {
		backup := exe + "." + old + ".bak"
		if _, _, err := r.Run(ctx, "cp", "-pf", exe, backup); err != nil {
			return fmt.Errorf("keep the current grove as %s: %w", backup, err)
		}
	}
	if _, _, err := r.Run(ctx, "mv", "-f", fresh, exe); err != nil {
		return fmt.Errorf("install grove %s to %s: %w", want, exe, err)
	}
	fmt.Fprintf(out, "grove %s installed at %s\n", want, exe)
	return nil
}

// preflightTimeout bounds a new grove's own check of this machine's settings: it only reads files.
const preflightTimeout = time.Minute

// Preflight has the grove at bin check that it can run with this machine's settings (`grove
// preflight`), before it replaces or restarts a grove that does. A bin that can't answer fails.
func Preflight(ctx context.Context, r Runner, bin string) error {
	ctx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()
	if _, stderr, err := r.Run(ctx, bin, "preflight"); err != nil {
		return fmt.Errorf("it does not accept this machine's settings: %w: %s", err, strings.TrimSpace(stderr))
	}
	return nil
}

// WorkerInstalledHere reports whether this user has a worker installed (its Orchard wrapper
// exists), i.e. whether an updated grove should re-run the worker install.
func WorkerInstalledHere(opts Options) bool {
	_, err := os.Stat(filepath.Join(opts.ConfigDir(), workerWrapperName))
	return err == nil
}

// UnattendedEnv, set in the environment of an install that nobody is watching (the one a
// self-update runs), keeps it to re-rendering what grove owns: it never bootstraps Homebrew.
const UnattendedEnv = "GROVE_UNATTENDED"

// UnattendedPath is the PATH for such an install: the caller's, with the places Homebrew and a
// user-local grove live put first. A LaunchAgent or LaunchDaemon gets only
// /usr/bin:/bin:/usr/sbin:/sbin, where neither brew nor tailscale is.
func UnattendedPath(current, home string) string {
	dirs := []string{"/opt/homebrew/bin", "/usr/local/bin", "/home/linuxbrew/.linuxbrew/bin"}
	if home != "" {
		dirs = append(dirs, filepath.Join(home, ".local", "bin"))
	}
	seen := map[string]bool{}
	var out []string
	for _, d := range append(dirs, filepath.SplitList(current)...) {
		if d != "" && !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	return strings.Join(out, string(os.PathListSeparator))
}
