package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/install"
)

var selfUpdateCheck bool

var selfUpdateCmd = &cobra.Command{
	Use:     "update",
	Aliases: []string{"self-update"},
	Short:   "Install the latest grove release over this binary (verified), then check this machine",
	Long: `Downloads the latest grove release, verifies it against the release's checksums.txt,
has it check this machine's settings (a grove that refuses them is not installed), and
replaces this binary, keeping the old one beside it as grove.<version>.bak. If a worker is
installed for this user, its install is re-run with the new binary (no sudo). When this grove is
already the latest release, it still restarts the worker's broker or Orchard worker if it is
running an older grove than the one on disk (a ` + "`brew upgrade`" + ` leaves it so).

` + "`grove serve`" + ` and the worker's broker do this by themselves, hourly, while no job is
running (a worker waits at most two hours for its Mac's jobs, ` + "`grove serve`" + ` 30 minutes), and then restart onto the new binary. Set ` + "`update: {auto: false}`" + ` in config.yaml to turn
that off (an operator's ` + "`grove worker update`" + ` still updates a worker). A Homebrew-installed grove is
upgraded with ` + "`brew upgrade grove`" + ` instead. To update workers from the control plane, see
` + "`grove worker update`" + `.`,
	Args: cobra.NoArgs,
	RunE: runSelfUpdate,
}

func init() {
	selfUpdateCmd.Flags().BoolVar(&selfUpdateCheck, "check", false, "only say whether a newer release exists")
	Root.AddCommand(selfUpdateCmd)
}

func runSelfUpdate(cmd *cobra.Command, _ []string) error {
	ctx := cmd.Context()
	out := cmd.OutOrStdout()
	u, err := doctorUpdater()
	if err != nil {
		return err
	}
	latest, err := doctorLatestRelease(ctx, u.runner)
	if err != nil {
		return err
	}
	onDisk := u.diskVersion(ctx)
	if !install.NewerVersion(latest, onDisk) {
		fmt.Fprintf(out, "grove %s is the latest release\n", onDisk)
		if err := u.finishPending(ctx, out); err != nil {
			return err
		}
		if selfUpdateCheck {
			return nil
		}
		return u.restartStaleDaemons(ctx, out)
	}
	if selfUpdateCheck {
		fmt.Fprintf(out, "grove %s is available (this is %s)\n", strings.TrimPrefix(latest, "v"), onDisk)
		return nil
	}
	if err := u.update(ctx, latest, out); err != nil {
		if errors.Is(err, install.ErrHomebrew) {
			// brew owns the binary, but daemons still on a build older than the one brew has
			// installed are this command's to restart.
			_ = u.restartStaleDaemons(ctx, out)
		}
		return err
	}
	fmt.Fprintln(out, "grove's running daemons restart onto it by themselves within minutes, once no job is running")
	// The new binary's doctor, so its checks are the ones shown.
	fmt.Fprintln(out)
	_ = runAttached(ctx, u.exe, "doctor")
	return nil
}

// runAttached runs name on this terminal. A var so tests don't start processes.
var runAttached = func(ctx context.Context, name string, args ...string) error {
	return install.ExecRunner{}.RunAttached(ctx, name, args...)
}

// updater installs newer grove releases over the binary this process runs from.
type updater struct {
	runner install.Runner
	opts   install.Options
	exe    string // this binary, symlinks resolved
	// invoked is the path this binary was started as, before resolving symlinks: Homebrew's
	// /opt/homebrew/bin/grove, which `brew upgrade` repoints at the new version's Cellar
	// directory while exe (the old version's Cellar path) never changes.
	invoked string
	dir     string // the grove config directory, for the lock and the pending marker
	// dest is where an update goes: exe, or, for a Homebrew grove this user can't upgrade,
	// this user's own copy (install.UserGroveBin), when an operator asked (useOwnCopy).
	dest string
	// mayInstall, when set, is asked before a newer release is installed (selfUpdateState.mayInstall).
	mayInstall func(version string) bool
}

// useOwnCopy points updates at this user's own grove (install.UserGroveBin) instead of the
// Homebrew binary this process runs: the worker install that follows renders the worker's
// daemons or agents to run that copy, so this and every later update takes effect.
func (u *updater) useOwnCopy() error {
	dest, err := install.HomebrewTakeoverTarget(u.opts)
	if err != nil {
		return err
	}
	u.dest = dest
	return nil
}

func (u *updater) destination() string {
	if u.dest != "" {
		return u.dest
	}
	return u.exe
}

// destVersion is the version an update would replace: the destination's, or this process's when
// there is nothing there yet.
func (u *updater) destVersion(ctx context.Context) string {
	if v, err := install.InstalledGroveVersion(ctx, u.runner, u.destination()); err == nil {
		return v
	}
	return Version
}

func newUpdater() (*updater, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	invoked := exe
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	path, err := config.DefaultPath()
	if err != nil {
		return nil, err
	}
	return &updater{runner: install.ExecRunner{}, opts: install.Options{GroveVersion: Version}, exe: exe, invoked: invoked, dir: filepath.Dir(path)}, nil
}

// upgradedUnderneath says whether a newer grove than this process now answers at the path it was
// started as (a `brew upgrade` repointing Homebrew's link) or at its resolved path (an update
// installed over it).
func (u *updater) upgradedUnderneath(ctx context.Context) bool {
	if install.NewerVersion(u.diskVersion(ctx), Version) {
		return true
	}
	if u.invoked == "" || u.invoked == u.exe {
		return false
	}
	v, err := install.InstalledGroveVersion(ctx, u.runner, u.invoked)
	return err == nil && install.NewerVersion(v, Version)
}

// preflightInstalled has the newer grove upgradedUnderneath found check this machine's settings.
func (u *updater) preflightInstalled(ctx context.Context) error {
	bin := u.exe
	if !install.NewerVersion(u.diskVersion(ctx), Version) && u.invoked != "" {
		bin = u.invoked // Homebrew's link, which now points at the new version
	}
	return install.Preflight(ctx, u.runner, bin)
}

// diskVersion is the version of the binary on disk, which is newer than this process once an
// update was installed under it.
func (u *updater) diskVersion(ctx context.Context) string {
	if v, err := install.InstalledGroveVersion(ctx, u.runner, u.exe); err == nil {
		return v
	}
	return Version
}

func (u *updater) pendingPath() string { return filepath.Join(u.dir, "update-pending") }

// update installs release latest and re-runs the worker install. One updater at a time, across
// processes: `grove serve` and the broker both run one on a control-plane Mac.
func (u *updater) update(ctx context.Context, latest string, out io.Writer) error {
	unlock, err := lockFile(filepath.Join(u.dir, "update.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	if !install.NewerVersion(latest, u.destVersion(ctx)) {
		return nil // another process installed it while this one waited
	}
	if v := strings.TrimPrefix(latest, "v"); v == install.RefusedVersion(install.ServerGuardDir(u.dir)) || v == install.RefusedVersion(install.WorkerGuardDir(u.dir)) {
		return fmt.Errorf("grove %s did not work on this machine, which went back to %s; waiting for a newer release", v, u.destVersion(ctx))
	}
	// Written first: if this process dies between the new binary and the worker install (the
	// install restarts the broker, which may be this process), the next start finishes it.
	if err := os.WriteFile(u.pendingPath(), []byte(latest+"\n"+u.destination()+"\n"), 0o600); err != nil {
		return err
	}
	if err := install.SelfUpdate(ctx, u.runner, u.opts, u.destination(), latest, out); err != nil {
		os.Remove(u.pendingPath())
		return err
	}
	return u.finishPendingLocked(ctx, out)
}

// goBack puts this worker's last good grove back and has it redo the worker install, which rewrites
// the setup files the failed version wrote. The caller restarts this process afterwards.
func (u *updater) goBack(ctx context.Context, out io.Writer) (string, error) {
	unlock, err := lockFile(filepath.Join(u.dir, "update.lock"))
	if err != nil {
		return "", err
	}
	defer unlock()
	old, err := install.GoBack(ctx, u.runner, install.WorkerGuardDir(u.dir), u.exe, Version)
	if err != nil {
		return "", err
	}
	// As in update: if this process dies before the install is done, the next start finishes it.
	if err := os.WriteFile(u.pendingPath(), []byte(old+"\n"+u.exe+"\n"), 0o600); err != nil {
		return old, err
	}
	return old, u.finishPendingLocked(ctx, out)
}

// finishPending re-runs the worker install an earlier update did not get to.
func (u *updater) finishPending(ctx context.Context, out io.Writer) error {
	if _, err := os.Stat(u.pendingPath()); err != nil {
		return nil
	}
	unlock, err := lockFile(filepath.Join(u.dir, "update.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	return u.finishPendingLocked(ctx, out)
}

func (u *updater) finishPendingLocked(ctx context.Context, out io.Writer) error {
	marker, err := os.ReadFile(u.pendingPath())
	if err != nil {
		return nil
	}
	if install.WorkerInstalledHere(u.opts) {
		// The new binary's own install: it rewrites what changed (the worker wrapper, and the
		// program the daemons or agents run once this user has its own copy) and restarts what it
		// rewrote. --no-sudo: a root step that changed is printed, never run from here.
		bin := u.exe
		if lines := strings.Split(string(marker), "\n"); len(lines) > 1 && lines[1] == install.UserGroveBin(u.opts) {
			bin = lines[1] // the copy the update went to; never any other path a file names
		}
		if err := rerunWorkerInstall(ctx, u, bin); err != nil {
			return err
		}
		fmt.Fprintln(out, "worker install re-run with the new grove")
	}
	return os.Remove(u.pendingPath())
}

// rerunWorkerInstall runs bin's `install --role worker --no-sudo`. A var so tests don't start
// processes.
var rerunWorkerInstall = func(ctx context.Context, u *updater, bin string) error {
	// Its own session and no tie to this process: a rootless install reloads the broker's
	// LaunchAgent, which stops this process and its process group, and the install must
	// live through that to load the new agent.
	ictx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Minute)
	defer cancel()
	c := exec.CommandContext(ictx, bin, "install", "--role", "worker", "--no-sudo")
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// Output to a file, not a pipe: a pipe would close under the install if this process ends.
	logPath := filepath.Join(u.dir, "update-install.log")
	logf, err := os.OpenFile(logPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer logf.Close()
	c.Stdout, c.Stderr = logf, logf
	home, _ := os.UserHomeDir()
	c.Env = append(os.Environ(),
		"PATH="+install.UnattendedPath(os.Getenv("PATH"), home),
		install.UnattendedEnv+"=1")
	if err := c.Run(); err != nil {
		text, _ := os.ReadFile(logPath)
		return fmt.Errorf("re-run the worker install with the new grove: %w\n%s", err, tail(string(text), 6000))
	}
	return nil
}

// staleWorkerDaemons names this user's worker daemons running an older grove than their program
// on disk. A var so tests don't read launchd.
var staleWorkerDaemons = install.WorkerDaemonsStale

// restartStaleDaemons restarts a worker's broker or Orchard worker still running a grove older
// than the one on disk (a `brew upgrade` swaps the binary under them), by re-running the worker
// install, which restarts what it finds stale. Nothing to do on a Mac with no worker here.
func (u *updater) restartStaleDaemons(ctx context.Context, out io.Writer) error {
	if !doctorWorkerHere() {
		return nil
	}
	stale := staleWorkerDaemons(ctx, u.runner, u.opts)
	if len(stale) == 0 {
		return nil
	}
	names := strings.Join(stale, " and ")
	unlock, err := lockFile(filepath.Join(u.dir, "update.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	bin := u.exe
	if u.invoked != "" && u.invoked != u.exe {
		if _, err := os.Stat(u.invoked); err == nil {
			bin = u.invoked // Homebrew's link: the grove brew installed, not the old Cellar path
		}
	}
	// Said first: a rootless install reloads the broker's LaunchAgent, which may end this process.
	fmt.Fprintf(out, "the %s is running an older grove; restarting it on the current one\n", names)
	if err := rerunWorkerInstall(ctx, u, bin); err != nil {
		return err
	}
	if left := staleWorkerDaemons(ctx, u.runner, u.opts); len(left) > 0 {
		fmt.Fprintf(out, "the %s is still running an older grove; restarting it needs root and no root helper did it: run `grove doctor --fix`\n", strings.Join(left, " and "))
		return nil
	}
	fmt.Fprintf(out, "restarted the %s\n", names)
	return nil
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

func lockFile(path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}

// restartSelf ends this process the way its supervisor's stop would, so it shuts down cleanly and
// is started again on the new binary.
func restartSelf() { _ = syscall.Kill(os.Getpid(), syscall.SIGTERM) }
