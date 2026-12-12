package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/gm2211/grove/internal/install"
)

// doctor's grove-version row: whether a newer grove release is out, and how this machine gets it.
// It goes through the same verified path as `grove update` and the hourly self-update (checksums,
// build provenance, the new binary's own version): doctor only finds out sooner and asks.

const groveVersionCheck = "grove-version"

// updateRoute is how this machine's grove gets a newer release.
type updateRoute int

const (
	routeReplace updateRoute = iota // this user's own binary: replaced in place
	routeBrew                       // Homebrew's, and this user can run `brew upgrade`
	routeOwnCopy                    // Homebrew's, this user can't upgrade it, a worker runs here: this user's own copy
	routeByHand                     // nothing grove may do from this account
)

// Seams for tests.
var (
	doctorUpdater       = newUpdater
	doctorLatestRelease = install.LatestGroveRelease
	doctorBrew          = homebrewFor
	doctorWorkerHere    = func() bool { return install.WorkerInstalledHere(install.Options{}) }
	doctorExec          = syscall.Exec
)

// routeFor says how u's binary is updated, and for routeByHand, what the person does instead.
func routeFor(u *updater) (route updateRoute, brew, todo string) {
	err := install.SelfUpdatable(u.exe)
	switch {
	case err == nil:
		return routeReplace, "", ""
	case !errors.Is(err, install.ErrHomebrew):
		return routeByHand, "", fmt.Sprintf("%v; run `grove update` as the account that owns it", err)
	}
	if brew := doctorBrew(u.exe); brew != "" {
		return routeBrew, brew, ""
	}
	if doctorWorkerHere() {
		if err := u.useOwnCopy(); err == nil {
			return routeOwnCopy, "", ""
		}
	}
	return routeByHand, "", "this grove is Homebrew's and this account can't upgrade it: run `brew upgrade grove` as the account that owns Homebrew"
}

// homebrewFor returns the brew that owns the Homebrew grove at exe, when this user may upgrade it
// (it can write the formula's Cellar directory and the prefix's bin), or "".
func homebrewFor(exe string) string {
	parts := strings.Split(filepath.ToSlash(filepath.Clean(exe)), "/")
	for i, part := range parts {
		if part != "Cellar" || i == 0 || len(parts)-i < 4 {
			continue
		}
		prefix := filepath.FromSlash(strings.Join(parts[:i], "/"))
		brew := filepath.Join(prefix, "bin", "brew")
		if unix.Access(brew, unix.X_OK) != nil ||
			unix.Access(filepath.Join(prefix, "Cellar", parts[i+1]), unix.W_OK) != nil ||
			unix.Access(filepath.Join(prefix, "bin"), unix.W_OK) != nil {
			return ""
		}
		return brew
	}
	return ""
}

// currentGrove is the newest grove this user already has: this process, the binary on disk, the
// path it was started as (Homebrew's link, which `brew upgrade` repoints) and, when updates go to
// this user's own copy, that copy.
func currentGrove(ctx context.Context, u *updater) string {
	cur := strings.TrimPrefix(Version, "v")
	for _, exe := range []string{u.exe, u.invoked, u.dest} {
		if exe == "" {
			continue
		}
		if v, err := install.InstalledGroveVersion(ctx, u.runner, exe); err == nil && install.NewerVersion(v, cur) {
			cur = v
		}
	}
	return cur
}

// groveVersionResult is doctor's grove-version row, or nil for a development build (which never
// updates).
func groveVersionResult(ctx context.Context) *install.CheckResult {
	if !install.NewerVersion("v999999.0.0", Version) {
		return nil
	}
	u, err := doctorUpdater()
	if err != nil {
		return &install.CheckResult{Name: groveVersionCheck, OK: true, Warn: true, Detail: "couldn't check for a newer grove: " + err.Error()}
	}
	route, _, todo := routeFor(u)
	cur := currentGrove(ctx, u)
	latest, err := doctorLatestRelease(ctx, u.runner)
	if err != nil {
		return &install.CheckResult{Name: groveVersionCheck, OK: true, Warn: true, Detail: fmt.Sprintf("grove %s; couldn't check for a newer release: %v", cur, err)}
	}
	next := strings.TrimPrefix(latest, "v")
	if !install.NewerVersion(latest, cur) {
		return &install.CheckResult{Name: groveVersionCheck, OK: true, Detail: fmt.Sprintf("grove %s, the latest release", cur)}
	}
	r := &install.CheckResult{
		Name:        groveVersionCheck,
		Detail:      fmt.Sprintf("grove %s is out; this is %s", next, cur),
		Remediation: "`grove doctor --fix` installs it, verified",
		Items:       []string{next},
	}
	if route == routeByHand {
		r.Person, r.Remediation = true, todo
	}
	return r
}

// updateGrove installs the latest release, if newer, the way routeFor says, and returns the grove
// binary to run from now on ("" when nothing was installed).
func updateGrove(ctx context.Context, out io.Writer) (string, error) {
	u, err := doctorUpdater()
	if err != nil {
		return "", err
	}
	route, brew, todo := routeFor(u)
	if route == routeByHand {
		return "", errors.New(todo)
	}
	latest, err := doctorLatestRelease(ctx, u.runner)
	if err != nil {
		return "", err
	}
	cur := currentGrove(ctx, u)
	if !install.NewerVersion(latest, cur) {
		return "", nil
	}
	next := strings.TrimPrefix(latest, "v")
	fmt.Fprintf(out, "Updating grove from %s to %s.\n", cur, next)
	if route == routeBrew {
		if err := doctorRunner.RunAttached(ctx, brew, "upgrade", "gm2211/grove/grove"); err != nil {
			return "", fmt.Errorf("brew upgrade grove: %w", err)
		}
		if v, err := install.InstalledGroveVersion(ctx, u.runner, u.invoked); err != nil || !install.NewerVersion(v, cur) {
			return "", fmt.Errorf("Homebrew has no grove %s yet (its formula follows each release within minutes); try again shortly", next)
		}
		return u.invoked, nil
	}
	if err := u.update(ctx, latest, out); err != nil {
		return "", err
	}
	return u.destination(), nil
}

// doctorUpdatedEnv marks a doctor that already updated grove and re-ran itself.
const doctorUpdatedEnv = "GROVE_DOCTOR_UPDATED"

// updateBeforeFix installs a newer verified release, if there is one, and runs the new binary's
// doctor --fix in this process's place, so the fixes are the latest grove's. Any failure to update
// is reported and the fix goes on with this grove.
func updateBeforeFix(ctx context.Context, out io.Writer) {
	updateThenReexec(ctx, out, []string{"doctor", "--fix"}, "fixing")
}

// updateThenReexec installs a newer verified release, if there is one, and runs args with the new
// binary in this process's place (doing names what goes on with this grove when it can't). It
// never returns once the new binary runs.
func updateThenReexec(ctx context.Context, out io.Writer, args []string, doing string) {
	if os.Getenv(doctorUpdatedEnv) != "" || !install.NewerVersion("v999999.0.0", Version) {
		return // already updated, or a development build
	}
	bin, err := updateGrove(ctx, out)
	if err != nil {
		fmt.Fprintf(out, "Couldn't update grove (%v); %s with this one.\n", err, doing)
		return
	}
	if bin == "" {
		return
	}
	err = doctorExec(bin, append([]string{bin}, args...), append(os.Environ(), doctorUpdatedEnv+"=1"))
	fmt.Fprintf(out, "Couldn't start the updated grove (%v); %s with this one.\n", err, doing)
}

// doctorUpdateOnly is the fix when a newer grove is all doctor found: update, then the new
// binary's doctor checks again in this process's place. Nothing else is re-installed.
var doctorUpdateOnly = func(ctx context.Context, out io.Writer) error {
	bin, err := updateGrove(ctx, out)
	if err != nil || bin == "" {
		return err
	}
	fmt.Fprintln(out)
	err = doctorExec(bin, []string{bin, "doctor"}, append(os.Environ(), doctorUpdatedEnv+"=1"))
	return fmt.Errorf("start the updated grove: %w", err)
}

// onlyUpdate says whether the failures are just a newer grove, and returns that version.
func onlyUpdate(auto []install.CheckResult) (string, bool) {
	if len(auto) != 1 || auto[0].Name != groveVersionCheck || len(auto[0].Items) == 0 {
		return "", false
	}
	return auto[0].Items[0], true
}
