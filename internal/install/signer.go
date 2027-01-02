package install

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gm2211/grove/internal/signer"
)

// The Grove signer's setup (docs/SIGNER.md). The signer runs as a macOS user of its own, so its
// user, its root-owned program and the list of apps it may ship are root's to make. The worker
// user asks for a list by writing SignerWantedPath; `grove doctor --fix` shows the admin that list
// and installs it on a yes. Like the root helper, the signer never updates itself: the worker user
// may hold a GitHub login that can put commits on main, so its program changes only when an admin
// runs doctor --fix again.
//
// Files (SignerHome, root-owned 0755):
//
//	bin/grove, bin/grove-seal   the programs (root, 0755)
//	config.json                 grove's URL, who may connect, the apps (root, 0644)
//	state/                      the signer's own (0700): the sealed key, the uploads, its work
//	run/signer.sock             where it listens

const (
	SignerLabel = "com.grove.signer"
	SignerUser  = "_grovesigner"
)

// Package variables so tests can stand in for root's paths.
var (
	signerHome   = "/Library/Application Support/grove/signer"
	signerXcode  = "/Applications/Xcode.app/Contents/Developer"
	signerWait   = 30 * time.Second
	signerStatus = func(ctx context.Context) (signer.Status, error) {
		return signer.Client{Socket: SignerSocket()}.Status(ctx)
	}
	signerUID      = lookupSignerUser
	signerWritable = writableBy
)

// SignerSocket is where the signer listens.
func SignerSocket() string { return filepath.Join(signerHome, "run", "signer.sock") }

// SignerConfigPath is the signer's root-owned config.
func SignerConfigPath() string { return filepath.Join(signerHome, "config.json") }

// SignerStateDir is the signer's own directory.
func SignerStateDir() string { return filepath.Join(signerHome, "state") }

// SignerSealTool is the compiled Secure Enclave tool.
func SignerSealTool() string { return filepath.Join(signerHome, "bin", "grove-seal") }

// SignerXcode is the developer directory the signer uses.
func SignerXcode() string { return signerXcode }

func signerBin() string { return filepath.Join(signerHome, "bin", "grove") }

func signerLog() string { return filepath.Join(SignerStateDir(), "signer.log") }

// SignerWantedPath is where the worker user's list of apps waits for an admin.
func SignerWantedPath(opts Options) string {
	return filepath.Join(opts.ConfigDir(), "signer-apps.json")
}

// wantedSignerApps reads that list; ok is false when there is none.
func wantedSignerApps(opts Options) (apps signer.Apps, ok bool, err error) {
	// Root reads this too, and the worker user writes it: never through a link or from a pipe.
	f, err := os.OpenFile(SignerWantedPath(opts), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return signer.Apps{}, false, nil
	}
	if err != nil {
		return signer.Apps{}, false, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return signer.Apps{}, false, fmt.Errorf("%s is not a regular file", f.Name())
	}
	b, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return signer.Apps{}, false, err
	}
	apps, err = signer.ParseApps(b)
	return apps, err == nil, err
}

func installedSigner() (signer.Config, error) {
	b, err := readRootOwned(SignerConfigPath(), 1<<20)
	if err != nil {
		return signer.Config{}, err
	}
	return signer.ParseConfig(b)
}

// SignerNeedsRoot reports whether the worker user asked for a signer, or for other apps, that root
// has not set up yet.
func SignerNeedsRoot(opts Options) (bool, error) {
	if opts.goos() != "darwin" {
		return false, nil
	}
	want, ok, err := wantedSignerApps(opts)
	if err != nil || !ok {
		return false, err
	}
	have, err := installedSigner()
	return err != nil || !reflect.DeepEqual(have.Apps, want), nil
}

// FixSignerAsRoot installs the signer, or brings it up to this grove, for the worker user, when
// that user asked for one or one is there. confirm puts a changed list of apps to the admin.
func FixSignerAsRoot(ctx context.Context, r Runner, exe, workerHint string, confirm func(question string) (bool, error), out io.Writer) error {
	if rootHelperEUID() != 0 {
		return errors.New("FixSignerAsRoot runs as root")
	}
	if runtime.GOOS != "darwin" {
		return nil
	}
	u, err := FindWorkerUser(workerHint)
	if err != nil {
		return err
	}
	opts, err := RootRepairOptions(ctx, r, u)
	if err != nil {
		return err
	}
	return fixSigner(ctx, r, u, opts, exe, confirm, out)
}

func fixSigner(ctx context.Context, r Runner, u *user.User, opts Options, exe string, confirm func(string) (bool, error), out io.Writer) error {
	have, haveErr := installedSigner()
	if haveErr != nil && !errors.Is(haveErr, os.ErrNotExist) {
		return fmt.Errorf("the signer's config: %w", haveErr)
	}
	apps, asked, err := wantedSignerApps(opts)
	if err != nil {
		return fmt.Errorf("the apps %s wants signed: %w", u.Username, err)
	}
	if !asked {
		if haveErr != nil {
			return nil // nobody wants a signer
		}
		apps = have.Apps
	}
	if haveErr != nil || !reflect.DeepEqual(apps, have.Apps) {
		fmt.Fprintf(out, "\n%s asks for a signer that holds the App Store Connect key and may upload these apps, and no others:\n", u.Username)
		for _, a := range apps.Apps {
			fmt.Fprintf(out, "  %s (%s): %s, team %s, from %s of %s\n    built by: %q\n", a.Name, a.Platform, a.BundleID, a.TeamID, a.Branch, a.Repo, a.Build)
		}
		yes, err := confirm("Let the signer upload these apps?")
		if err != nil {
			return fmt.Errorf("the signer's apps need an admin's yes: %w", err)
		}
		if !yes {
			fmt.Fprintln(out, "The signer stays as it was.")
			return nil
		}
	}
	if opts.ServerURL == "" {
		return errors.New("this worker names no control plane, so the signer would have no job records to check")
	}
	client, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil || client == 0 {
		return fmt.Errorf("%s is not an ordinary account", u.Username)
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return err
	}
	for _, p := range []string{exe, signerXcode} {
		if who := signerWritable(p, u); who != "" {
			return fmt.Errorf("%s can be changed by %s (%s), so the signer can't use it", p, u.Username, who)
		}
	}
	uid, err := signerUID(ctx, r)
	if err != nil {
		return err
	}
	for _, d := range []struct {
		path string
		mode os.FileMode
		uid  uint32
	}{
		{signerHome, 0o755, 0},
		{filepath.Dir(signerBin()), 0o755, 0},
		{SignerStateDir(), 0o700, uid},
		{filepath.Dir(SignerSocket()), 0o755, uid},
	} {
		if err := rootDir(d.path, d.mode, d.uid); err != nil {
			return err
		}
	}
	if err := copyRootBinary(exe, signerBin()); err != nil {
		return err
	}
	if err := buildSealTool(ctx, r); err != nil {
		return err
	}
	cfg, err := json.MarshalIndent(signer.Config{Version: 1, Grove: opts.ServerURL, Clients: []uint32{uint32(client)}, Apps: apps}, "", "  ")
	if err != nil {
		return err
	}
	if _, err := signer.ParseConfig(cfg); err != nil {
		return err
	}
	if err := writeRootFile(SignerConfigPath(), string(cfg)+"\n", 0o644); err != nil {
		return err
	}
	plist, err := signerPlist()
	if err != nil {
		return err
	}
	path := filepath.Join(daemonsDir(), SignerLabel+".plist")
	_, _, _ = r.Run(ctx, "/bin/launchctl", "bootout", "system/"+SignerLabel)
	waitSystemUnloaded(ctx, r, SignerLabel)
	if err := os.Remove(SignerSocket()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err // a stale one would read as a running signer below
	}
	if err := writeRootFile(path, plist, 0o644); err != nil {
		return err
	}
	if _, stderr, err := r.Run(ctx, "/bin/launchctl", "bootstrap", "system", path); err != nil {
		return fmt.Errorf("load %s: %w %s", SignerLabel, err, strings.TrimSpace(stderr))
	}
	if err := waitUnixSocket(ctx, SignerSocket(), signerWait); err != nil {
		return fmt.Errorf("%s is installed but does not listen (see %s): %w", SignerLabel, signerLog(), err)
	}
	fmt.Fprintf(out, "The signer runs as %s and may upload %d app(s).\n", SignerUser, len(apps.Apps))
	return nil
}

// waitUnixSocket waits for path to appear. Root is not one of the signer's clients, so it can't ask
// the signer anything; the worker user's doctor does.
func waitUnixSocket(ctx context.Context, path string, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSocket != 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no socket at %s after %s", path, wait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// buildSealTool compiles the Secure Enclave tool with this Mac's Xcode, from source this binary
// carries, in a directory only root can read. Releases are built with no macOS SDK for it.
func buildSealTool(ctx context.Context, r Runner) error {
	dir, err := os.MkdirTemp("", "grove-seal-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	src, built := filepath.Join(dir, "main.swift"), filepath.Join(dir, "grove-seal")
	if err := os.WriteFile(src, signer.SealSource, 0o600); err != nil {
		return err
	}
	if _, stderr, err := r.Run(ctx, "/usr/bin/env", "-i", "PATH=/usr/bin:/bin:/usr/sbin:/sbin", "HOME="+dir, "TMPDIR="+dir,
		"DEVELOPER_DIR="+signerXcode, "/usr/bin/xcrun", "--sdk", "macosx", "swiftc", "-O",
		"-module-cache-path", filepath.Join(dir, "cache"), "-o", built, src); err != nil {
		return fmt.Errorf("compile the signer's sealing tool: %w %s", err, strings.TrimSpace(stderr))
	}
	return copyRootBinary(built, SignerSealTool())
}

// signerPlist is the signer's LaunchDaemon: its own user, its own security session.
func signerPlist() (string, error) {
	return RenderLaunchAgent(LaunchAgentSpec{
		Label: SignerLabel, UserName: SignerUser, SessionCreate: true,
		Program: signerBin(), Args: []string{"signer", "serve"}, WorkingDir: SignerStateDir(),
		Env:        map[string]string{"PATH": "/usr/bin:/bin:/usr/sbin:/sbin", "HOME": SignerStateDir()},
		StdoutPath: signerLog(), StderrPath: signerLog(),
		KeepAlive: true, RunAtLoad: true,
	})
}

// lookupSignerUser returns the signer's uid, making its account first when there is none: hidden,
// with no password (nobody can log in as it), no shell and no home.
func lookupSignerUser(ctx context.Context, r Runner) (uint32, error) {
	dscl := func(args ...string) (string, error) {
		out, stderr, err := r.Run(ctx, "/usr/bin/dscl", append([]string{"."}, args...)...)
		if err != nil {
			return "", fmt.Errorf("dscl %s: %w %s", strings.Join(args, " "), err, strings.TrimSpace(stderr))
		}
		return out, nil
	}
	parse := func(out string) (uint32, error) {
		f := strings.Fields(out)
		if len(f) != 2 || f[0] != "UniqueID:" {
			return 0, fmt.Errorf("the account %s has no uid", SignerUser)
		}
		id, err := strconv.ParseUint(f[1], 10, 32)
		if err != nil || id == 0 || id >= 500 {
			return 0, fmt.Errorf("the account %s has uid %s, not a service account's", SignerUser, f[1])
		}
		return uint32(id), nil
	}
	if out, err := dscl("-read", "/Users/"+SignerUser, "UniqueID"); err == nil {
		return parse(out)
	}
	used := map[string]bool{}
	for _, q := range [][]string{{"-list", "/Users", "UniqueID"}, {"-list", "/Groups", "PrimaryGroupID"}} {
		out, err := dscl(q...)
		if err != nil {
			return 0, err
		}
		for _, line := range strings.Split(out, "\n") {
			if f := strings.Fields(line); len(f) > 1 {
				used[f[len(f)-1]] = true
			}
		}
	}
	id := 0
	for n := 499; n >= 400; n-- {
		if !used[strconv.Itoa(n)] {
			id = n
			break
		}
	}
	if id == 0 {
		return 0, errors.New("this Mac has no free service account id")
	}
	num, g, a := strconv.Itoa(id), "/Groups/"+SignerUser, "/Users/"+SignerUser
	for _, c := range [][]string{
		{"-create", g}, {"-create", g, "PrimaryGroupID", num}, {"-create", g, "Password", "*"},
		{"-create", a}, {"-create", a, "Password", "*"}, {"-create", a, "UserShell", "/usr/bin/false"},
		{"-create", a, "NFSHomeDirectory", "/var/empty"}, {"-create", a, "RealName", "Grove signer"},
		{"-create", a, "IsHidden", "1"}, {"-create", a, "PrimaryGroupID", num},
		// Last, so a half-made account is never taken for a whole one.
		{"-create", a, "UniqueID", num},
	} {
		if _, err := dscl(c...); err != nil {
			return 0, err
		}
	}
	out, err := dscl("-read", a, "UniqueID")
	if err != nil {
		return 0, err
	}
	return parse(out)
}

// checkSigner is doctor's row for the signer, on a Mac whose user asked for one.
func checkSigner(ctx context.Context, opts Options) (CheckResult, bool) {
	const name = "signer"
	_, asked, wantErr := wantedSignerApps(opts)
	_, haveErr := installedSigner()
	if wantErr == nil && !asked && errors.Is(haveErr, os.ErrNotExist) {
		return CheckResult{}, false
	}
	need, err := SignerNeedsRoot(opts)
	if err != nil {
		return CheckResult{Name: name, Detail: err.Error(), Remediation: "write the list again: grove signer apps FILE"}, true
	}
	if need {
		return CheckResult{Name: name, Detail: "the apps this account wants signed are not set up", Remediation: "grove doctor --fix"}, true
	}
	ctx, cancel := context.WithTimeout(ctx, httpCheckTimeout)
	defer cancel()
	st, err := signerStatus(ctx)
	if err != nil {
		return CheckResult{Name: name, Detail: err.Error(), Remediation: "grove doctor --fix"}, true
	}
	if !st.HasKey {
		return CheckResult{Name: name, OK: true, Warn: true, Detail: "running, but it has no App Store Connect key yet (grove signer set-key)"}, true
	}
	return CheckResult{Name: name, OK: true, Detail: fmt.Sprintf("running as %s with its key; %d app(s)", SignerUser, len(st.Apps))}, true
}
