package install

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// Root helper request version 2: the root steps of a worker Mac that are not the VM firewall.
//
//	daemons    install and (re)load the worker's two LaunchDaemons, rendered by the helper itself
//	retire     boot a worker daemon out and remove its plist (the switch to a rootless install)
//	keepAwake  pmset -a disablesleep 1
//
// A request is data. The helper never takes plist text, a UserName, a GroupName, a log path or any
// launchd key from it: every plist is rendered here from one fixed template, for the helper's
// configured user, for one of two fixed labels (the worker daemons). A daemon runs as that user
// whatever Program, Args and Env it names, so those only have to be well-formed; they are not
// trusted, and the helper never runs them. The helper never runs new code and never updates itself:
// version 2 is new data it reads, not new code it fetches (a Mac with a version 1 helper needs one
// admin reinstall, `sudo grove doctor --fix`, to read it).
//
// launchd opens a job's StandardOutPath as root, so a log path the user chose (or a symlink the
// user swaps in) would make root create or append to a file anywhere. The helper therefore owns
// the log paths: /Library/Logs/grove/<user>/<name>.log, in a directory only root can change, each
// file created by root (never through a symlink) and handed to the user.

const rootHelperVersionV2 = 2

// Bounds on what a version 2 request may hold.
const (
	rootHelperMaxArgs     = 64
	rootHelperMaxString   = 4096
	rootHelperMaxEnv      = 64
	rootHelperMaxEnvKey   = 128
	rootHelperLogRootPath = "/Library/Logs/grove"
)

// Package variables so tests can stand in for root's paths.
var (
	// rootHelperLogRoot holds one root-owned directory per worker user, for the daemons' logs.
	rootHelperLogRoot = rootHelperLogRootPath
	// rootHelperDaemonsDir is where the helper installs plists; "" is /Library/LaunchDaemons.
	rootHelperDaemonsDir = ""
	// rootHelperChown hands a log file to the user; tests stand in for root.
	rootHelperChown = os.Lchown
	// rootHelperUserHome is the configured user's home directory, from the directory service.
	rootHelperUserHome = func(cfg RootHelperConfig) (string, error) {
		u, err := user.LookupId(fmt.Sprint(cfg.UID))
		if err != nil || u.Username != cfg.User || !filepath.IsAbs(u.HomeDir) {
			return "", fmt.Errorf("cannot find %s's home directory", cfg.User)
		}
		return filepath.Clean(u.HomeDir), nil
	}
)

// helperDaemonNames are the only labels a version 2 request may name, and the short names their
// log files carry.
var helperDaemonNames = map[string]string{
	orchardWorkerLabel: "orchard-worker",
	brokerLabel:        "broker",
}

// helperDaemonBundleIDs are fixed per label, like everything else the template adds.
var helperDaemonBundleIDs = map[string][]string{
	orchardWorkerLabel: {orchardWorkerBundleID},
}

var (
	helperEnvKeyRE  = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
	helperAccountRE = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._-]*$`)
)

// RootHelperDaemonV2 is one worker daemon: what the user's grove wants it to run. Nothing else
// about the job is the request's to say.
type RootHelperDaemonV2 struct {
	Label      string            `json:"label"`
	Program    string            `json:"program"`
	Args       []string          `json:"args,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	WorkingDir string            `json:"workingDir,omitempty"`
}

// RootHelperDaemonStatus is what the helper did with one daemon. Labels are the allowlist's, never
// request text.
type RootHelperDaemonStatus struct {
	Label       string `json:"label"`
	PlistSHA256 string `json:"plistSHA256,omitempty"`
	Loaded      bool   `json:"loaded"`
}

// RootHelperV2Status is what the helper last did with a version 2 request. It names the request by
// its SHA-256 and never echoes its text.
type RootHelperV2Status struct {
	RequestSHA256 string                   `json:"requestSHA256"`
	Done          bool                     `json:"done"`
	Daemons       []RootHelperDaemonStatus `json:"daemons,omitempty"`
	Retired       []string                 `json:"retired,omitempty"`
	KeepAwake     bool                     `json:"keepAwake,omitempty"`
	Error         string                   `json:"error,omitempty"`
}

func hasControl(s string) bool {
	for _, c := range s {
		if c < 0x20 || c == 0x7f {
			return true
		}
	}
	return false
}

func daemonsDir() string {
	if rootHelperDaemonsDir != "" {
		return rootHelperDaemonsDir
	}
	return Options{}.launchDaemonsDir()
}

// helperLogPaths are a daemon's log files under root's log directory: the one place both the
// helper's plist and the user's copy of it name.
func helperLogPaths(account, label string) (stdout, stderr string) {
	name := helperDaemonNames[label]
	dir := filepath.Join(rootHelperLogRoot, account)
	return filepath.Join(dir, name+".log"), filepath.Join(dir, name+".err.log")
}

// ValidateRootHelperV2 checks a version 2 request against its fixed grammar. home is the
// configured user's home directory. Errors name the field, never its value.
func ValidateRootHelperV2(req RootHelperRequest, home string) error {
	if req.Version != rootHelperVersionV2 {
		return fmt.Errorf("version %d is not 2", req.Version)
	}
	if req.Firewall != nil {
		return errors.New("a version 2 request carries no firewall rules")
	}
	if len(req.Daemons) == 0 && len(req.Retire) == 0 && req.KeepAwake == nil {
		return errors.New("the request asks for nothing")
	}
	if req.KeepAwake != nil && !*req.KeepAwake {
		return errors.New("keepAwake is only ever true")
	}
	seen := map[string]bool{}
	for i, d := range req.Daemons {
		if _, ok := helperDaemonNames[d.Label]; !ok {
			return fmt.Errorf("daemons[%d]: label is not one of the worker daemons", i)
		}
		if seen[d.Label] {
			return fmt.Errorf("daemons[%d]: label repeated", i)
		}
		seen[d.Label] = true
		if err := validateDaemonV2(d, home); err != nil {
			return fmt.Errorf("daemons[%d]: %w", i, err)
		}
	}
	for i, l := range req.Retire {
		if _, ok := helperDaemonNames[l]; !ok {
			return fmt.Errorf("retire[%d]: label is not one of the worker daemons", i)
		}
		if seen[l] {
			return fmt.Errorf("retire[%d]: label is also installed by this request", i)
		}
		seen[l] = true
	}
	return nil
}

func validateDaemonV2(d RootHelperDaemonV2, home string) error {
	if !filepath.IsAbs(d.Program) || len(d.Program) > rootHelperMaxString || hasControl(d.Program) {
		return errors.New("program must be an absolute path without control characters")
	}
	if len(d.Args) > rootHelperMaxArgs {
		return fmt.Errorf("more than %d args", rootHelperMaxArgs)
	}
	for i, a := range d.Args {
		if len(a) > rootHelperMaxString || hasControl(a) {
			return fmt.Errorf("args[%d] is too long or holds a control character", i)
		}
	}
	if len(d.Env) > rootHelperMaxEnv {
		return fmt.Errorf("more than %d env entries", rootHelperMaxEnv)
	}
	for k, v := range d.Env {
		switch {
		case len(k) > rootHelperMaxEnvKey || !helperEnvKeyRE.MatchString(k):
			return errors.New("an env key is not [A-Z_][A-Z0-9_]*")
		case strings.Contains(k, "DYLD_") || strings.HasPrefix(k, "LD_"):
			return errors.New("an env key affects the dynamic loader")
		case len(v) > rootHelperMaxString || hasControl(v):
			return errors.New("an env value is too long or holds a control character")
		}
	}
	if d.WorkingDir != "" {
		wd := filepath.Clean(d.WorkingDir)
		if !filepath.IsAbs(d.WorkingDir) || hasControl(d.WorkingDir) || len(d.WorkingDir) > rootHelperMaxString ||
			home == "" || (wd != home && !strings.HasPrefix(wd, strings.TrimSuffix(home, "/")+"/")) {
			return errors.New("workingDir must be an absolute path inside the worker user's home")
		}
	}
	return nil
}

// renderHelperDaemonPlist is the one template of the helper's daemons: the same shape as the
// admin-installed plist (RenderLaunchAgent, with a UserName and its own security session), with the
// request's Program, Args, Env and WorkingDir XML-escaped, and everything else fixed here. account
// is the helper's configured user, never root.
func renderHelperDaemonPlist(account string, d RootHelperDaemonV2) (string, error) {
	if !helperAccountRE.MatchString(account) || account == "root" {
		return "", errors.New("the helper's user is not an ordinary account")
	}
	if _, ok := helperDaemonNames[d.Label]; !ok {
		return "", errors.New("label is not one of the worker daemons")
	}
	esc := html.EscapeString
	spec := LaunchAgentSpec{
		Label:                       d.Label,
		UserName:                    esc(account),
		SessionCreate:               true,
		Program:                     esc(d.Program),
		WorkingDir:                  esc(d.WorkingDir),
		AssociatedBundleIdentifiers: helperDaemonBundleIDs[d.Label],
		KeepAlive:                   true,
		RunAtLoad:                   true,
	}
	for _, a := range d.Args {
		spec.Args = append(spec.Args, esc(a))
	}
	if len(d.Env) > 0 {
		spec.Env = map[string]string{}
		for k, v := range d.Env {
			spec.Env[k] = esc(v)
		}
	}
	out, errPath := helperLogPaths(account, d.Label)
	spec.StdoutPath, spec.StderrPath = esc(out), esc(errPath)
	return RenderLaunchAgent(spec)
}

// ensureHelperLogs makes root's log directory for account (each level a real directory root owns,
// nobody else can write) and creates the daemon's two log files in it, as root and never through a
// symlink, then hands them to the user so the daemon can append.
func ensureHelperLogs(cfg RootHelperConfig, label string) error {
	if !helperAccountRE.MatchString(cfg.User) {
		return errors.New("the helper's user is not an ordinary account")
	}
	for _, p := range []string{rootHelperLogRoot, filepath.Join(rootHelperLogRoot, cfg.User)} {
		info, err := os.Lstat(p)
		switch {
		case err == nil:
			st, ok := info.Sys().(*syscall.Stat_t)
			if !ok || !info.IsDir() || !rootHelperOwnerOK(st) || info.Mode().Perm()&0o022 != 0 {
				return fmt.Errorf("%s is not a directory only root can change", p)
			}
		case errors.Is(err, fs.ErrNotExist):
			if err := os.Mkdir(p, 0o755); err != nil {
				return err
			}
			if err := rootHelperChown(p, 0, 0); err != nil {
				return err
			}
			if err := os.Chmod(p, 0o755); err != nil {
				return err
			}
		default:
			return err
		}
	}
	out, errPath := helperLogPaths(cfg.User, label)
	for _, p := range []string{out, errPath} {
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW, 0o644)
		if err != nil {
			return fmt.Errorf("create %s: %w", p, err)
		}
		info, err := f.Stat()
		f.Close()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular file", p)
		}
		if err := rootHelperChown(p, int(cfg.UID), -1); err != nil {
			return err
		}
	}
	return nil
}

// --- root's side ---

// rootHelperApplyV2 does a version 2 request: retire, then daemons, then keepAwake. It never
// returns request text in its status.
func rootHelperApplyV2(ctx context.Context, r Runner, cfg RootHelperConfig, req *RootHelperRequest) *RootHelperV2Status {
	st := &RootHelperV2Status{RequestSHA256: req.sha}
	home, herr := rootHelperUserHome(cfg)
	if herr != nil && len(req.Daemons) > 0 {
		st.Error = herr.Error()
		return st
	}
	if err := ValidateRootHelperV2(*req, home); err != nil {
		st.Error = "request refused: " + err.Error()
		return st
	}
	var errs []string
	for _, label := range req.Retire {
		if err := retireHelperDaemon(ctx, r, label); err != nil {
			errs = append(errs, "retire "+helperDaemonNames[label]+": "+err.Error())
			continue
		}
		st.Retired = append(st.Retired, label)
	}
	for _, d := range req.Daemons {
		ds := RootHelperDaemonStatus{Label: d.Label}
		plist, err := installHelperDaemon(ctx, r, cfg, d)
		if plist != "" {
			ds.PlistSHA256 = sha256Hex(plist)
		}
		if err != nil {
			errs = append(errs, "install "+helperDaemonNames[d.Label]+": "+err.Error())
		} else {
			ds.Loaded = true
		}
		st.Daemons = append(st.Daemons, ds)
	}
	if req.KeepAwake != nil {
		if err := helperKeepAwake(ctx, r); err != nil {
			errs = append(errs, "keep awake: "+err.Error())
		} else {
			st.KeepAwake = true
		}
	}
	st.Error = strings.Join(errs, "; ")
	st.Done = st.Error == ""
	return st
}

// installHelperDaemon renders d's plist, installs it as root's and (re)loads the job. A daemon whose
// installed plist is already this one, is loaded and whose process is not older than its program
// (see daemonStale) is left running: the helper's five-minute pass
// repeats the last request, and must not restart the worker each time.
func installHelperDaemon(ctx context.Context, r Runner, cfg RootHelperConfig, d RootHelperDaemonV2) (string, error) {
	plist, err := renderHelperDaemonPlist(cfg.User, d)
	if err != nil {
		return "", err
	}
	if err := ensureHelperLogs(cfg, d.Label); err != nil {
		return plist, err
	}
	path := filepath.Join(daemonsDir(), d.Label+".plist")
	target := "system/" + d.Label
	if got, err := os.ReadFile(path); err == nil && string(got) == plist {
		if _, _, err := r.Run(ctx, "/bin/launchctl", "print", target); err == nil &&
			!daemonStale(ctx, r, daemon{Label: d.Label, Program: d.Program}) {
			return plist, nil
		}
	}
	if err := writeRootFile(path, plist, 0o644); err != nil {
		return plist, err
	}
	if err := rootHelperChown(path, 0, 0); err != nil {
		return plist, err
	}
	// The same job may be this user's LaunchAgent; not loaded is fine for both bootouts.
	_, _, _ = r.Run(ctx, "/bin/launchctl", "bootout", fmt.Sprintf("gui/%d/%s", cfg.UID, d.Label))
	_, _, _ = r.Run(ctx, "/bin/launchctl", "bootout", target)
	waitHelperUnloaded(ctx, r, target)
	if _, stderr, err := r.Run(ctx, "/bin/launchctl", "bootstrap", "system", path); err != nil {
		select {
		case <-ctx.Done():
			return plist, ctx.Err()
		case <-time.After(2 * launchdPoll):
		}
		if _, stderr2, err2 := r.Run(ctx, "/bin/launchctl", "bootstrap", "system", path); err2 != nil {
			return plist, fmt.Errorf("launchctl bootstrap: %w %s %s", err2, strings.TrimSpace(stderr), strings.TrimSpace(stderr2))
		}
	}
	if _, _, err := r.Run(ctx, "/bin/launchctl", "print", target); err != nil {
		return plist, errors.New("launchd does not show the job loaded after bootstrap")
	}
	return plist, nil
}

// retireHelperDaemon boots label out of the system domain and removes its plist, but only a regular
// file root owns.
func retireHelperDaemon(ctx context.Context, r Runner, label string) error {
	target := "system/" + label
	_, _, _ = r.Run(ctx, "/bin/launchctl", "bootout", target)
	waitHelperUnloaded(ctx, r, target)
	path := filepath.Join(daemonsDir(), label+".plist")
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || !rootHelperOwnerOK(st) {
		return errors.New("the installed plist is not a regular file root owns; left in place")
	}
	return os.Remove(path)
}

// waitHelperUnloaded waits (bounded) until launchd no longer has target loaded.
func waitHelperUnloaded(ctx context.Context, r Runner, target string) {
	deadline := time.Now().Add(launchdRelaunchWait)
	for time.Now().Before(deadline) {
		if _, _, err := r.Run(ctx, "/bin/launchctl", "print", target); err != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(launchdPoll):
		}
	}
}

// helperKeepAwake is `pmset -a disablesleep 1`, the only power setting the helper changes on a
// request, unless it is already so.
func helperKeepAwake(ctx context.Context, r Runner) error {
	if out, _, err := r.Run(ctx, "/usr/bin/pmset", "-g"); err == nil && containsDisableSleep1(out) {
		return nil
	}
	if _, stderr, err := r.Run(ctx, "/usr/bin/pmset", "-a", "disablesleep", "1"); err != nil {
		return fmt.Errorf("pmset: %w %s", err, strings.TrimSpace(stderr))
	}
	if out, _, err := r.Run(ctx, "/usr/bin/pmset", "-g"); err != nil || !containsDisableSleep1(out) {
		return errors.New("pmset did not turn disablesleep on")
	}
	return nil
}

// --- the user's side ---

// RootHelperAcceptsV2 reports whether a root helper that reads version 2 requests is installed for
// opts' worker user. With one, the worker's daemons, their retirement and keep-awake need no admin.
func RootHelperAcceptsV2(opts Options) bool {
	_, ok := rootHelperV2For(opts)
	return ok
}

func rootHelperV2For(opts Options) (RootHelperConfig, bool) {
	if opts.NoRootHelperV2 {
		return RootHelperConfig{}, false
	}
	cfg, ok := RootHelperFor(opts)
	if !ok {
		return cfg, false
	}
	st, err := ReadRootHelperStatus()
	if err != nil || st.User != cfg.User {
		return cfg, false
	}
	for _, v := range st.Accepts {
		if v == rootHelperVersionV2 {
			return cfg, true
		}
	}
	return cfg, false
}

// RootHelperNeededHint is the one thing a Mac without a version 2 helper needs, said once.
const RootHelperNeededHint = "An admin runs `sudo grove doctor --fix` once on this Mac: it installs the root helper, and after that grove never asks for an admin again for the worker daemons, keep-awake or the VM firewall."

// rootHelperV2Fix is what doctor tells the person: no admin when the helper reads version 2, the
// one-time admin command when it does not.
func rootHelperV2Fix(opts Options) string {
	if RootHelperAcceptsV2(opts) {
		return "run `grove doctor --fix` as " + opts.userLabel() + " (the root helper does the root part)"
	}
	return RootHelperNeededHint
}

func helperDaemonRequest(d daemon) RootHelperDaemonV2 {
	return RootHelperDaemonV2{Label: d.Label, Program: d.Spec.Program, Args: d.Spec.Args, Env: d.Spec.Env, WorkingDir: d.Spec.WorkingDir}
}

// daemonPlistCurrent reports whether the installed plist for d is the one this grove would have
// installed: the admin-installed shape (what Render makes), or, with a version 2 helper, the
// helper's own (the same renderer the helper uses, so a request of this grove's is a no-op).
func daemonPlistCurrent(ctx context.Context, opts Options, d daemon) (bool, error) {
	_, installed := daemonPaths(opts, d.Label)
	if same, err := fileHasContent(installed, d.Render)(ctx); err != nil || same {
		return same, err
	}
	cfg, ok := rootHelperV2For(opts)
	if !ok {
		return false, nil
	}
	return fileHasContent(installed, func() (string, error) { return renderHelperDaemonPlist(cfg.User, helperDaemonRequest(d)) })(ctx)
}

// submitRootHelperV2 writes a version 2 request and waits for the helper's answer to it. home is
// the worker user's home directory, which a WorkingDir must be inside.
func submitRootHelperV2(ctx context.Context, req RootHelperRequest, home, what string) error {
	req.Version = rootHelperVersionV2
	if err := ValidateRootHelperV2(req, filepath.Clean(home)); err != nil {
		return fmt.Errorf("this grove's %s request is outside what the root helper accepts (%v): update this grove, or report a grove bug", what, err)
	}
	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	want := sha256Hex(string(b))
	sent := time.Now().Add(-time.Second)
	if err := writeRootHelperInbox(b); err != nil {
		return err
	}
	return waitRootHelper(ctx, what, func(st RootHelperStatus) (bool, error) {
		if st.V2 == nil || st.V2.RequestSHA256 != want || st.At.Before(sent) {
			return false, nil
		}
		if st.V2.Done {
			return true, nil
		}
		return false, fmt.Errorf("%s did not do the %s: %s", RootHelperLabel, what, st.V2.Error)
	})
}

// helperDaemonsStep is worker-daemons on a Mac with a version 2 root helper: an ordinary step that
// asks the helper to install and load both daemons.
func helperDaemonsStep(r Runner, opts Options, cfg RootHelperConfig, ds []daemon) Step {
	return Step{
		Name:        "worker-daemons",
		Description: "Have the root helper (" + RootHelperLabel + ") install and load the worker and broker LaunchDaemons (they run at boot as " + cfg.User + ", with nobody logged in). No sudo.",
		Check: func(ctx context.Context) (bool, error) {
			for _, d := range ds {
				same, err := daemonPlistCurrent(ctx, opts, d)
				if err != nil || !same || !daemonLoaded(ctx, r, d) || daemonStale(ctx, r, d) {
					return false, err
				}
			}
			return true, nil
		},
		Apply: func(ctx context.Context) error {
			req := RootHelperRequest{}
			for _, d := range ds {
				req.Daemons = append(req.Daemons, helperDaemonRequest(d))
			}
			return submitRootHelperV2(ctx, req, opts.homeDir(), "worker daemons")
		},
	}
}

// helperRetireStep is retire-worker-daemons with a version 2 helper.
func helperRetireStep(r Runner, opts Options, ds []daemon) Step {
	return Step{
		Name: retireWorkerDaemonsStepName,
		Description: "Have the root helper (" + RootHelperLabel + ") remove the root worker and broker LaunchDaemons (" + orchardWorkerLabel + ", " + brokerLabel +
			") so the LaunchAgents replace them. No sudo.",
		Check: func(ctx context.Context) (bool, error) {
			return !rootDaemonsPresent(ctx, r, opts, ds), nil
		},
		Apply: func(ctx context.Context) error {
			req := RootHelperRequest{}
			for _, d := range ds {
				req.Retire = append(req.Retire, d.Label)
			}
			return submitRootHelperV2(ctx, req, opts.homeDir(), "retirement of the worker daemons")
		},
	}
}

// helperKeepAwakeStep is disable-sleep with a version 2 helper.
func helperKeepAwakeStep(r Runner) Step {
	yes := true
	return Step{
		Name:        "disable-sleep",
		Description: "Have the root helper (" + RootHelperLabel + ") keep this Mac awake (pmset disablesleep): a worker Mac that sleeps stops accepting jobs. No sudo.",
		Check: func(ctx context.Context) (bool, error) {
			stdout, _, err := r.Run(ctx, "pmset", "-g")
			if err != nil {
				return false, err
			}
			return containsDisableSleep1(stdout), nil
		},
		Apply: func(ctx context.Context) error {
			return submitRootHelperV2(ctx, RootHelperRequest{KeepAwake: &yes}, "", "keep-awake setting")
		},
	}
}

// rootHelperV2StepHint says who does a root step: nobody extra with a version 2 helper, the admin's
// one-time command without.
func rootHelperV2StepHint(opts Options) string {
	if RootHelperAcceptsV2(opts) {
		return "the root helper does it"
	}
	return RootHelperNeededHint
}

// rootlessConflictFix is the remedy for a rootless worker that still has root LaunchDaemons.
func rootlessConflictFix(opts Options) string {
	if RootHelperAcceptsV2(opts) {
		return "re-run `grove install --role worker --rootless` (the root helper retires the root worker and broker), or re-run the install without --rootless"
	}
	return RootHelperNeededHint + " Then re-run `grove install --role worker --rootless`, or re-run the install without --rootless."
}

// otherUsersWorkerFix is doctor's remedy on a worker Mac for an account that is not the worker's.
func otherUsersWorkerFix() string {
	if st, err := ReadRootHelperStatus(); err == nil && st.User != "" && containsInt(st.Accepts, rootHelperVersionV2) {
		return "run `grove doctor --fix` as " + st.User + " (the root helper does the root part)"
	}
	return "have an admin run `sudo grove doctor --fix` once on this Mac (it installs the root helper; then `grove doctor --fix` as the worker user needs no admin)"
}

// rootHelperRefusedHint is the tail of the firewall remedy: a helper that refuses the rules as too
// new is a helper that needs the one admin reinstall.
func rootHelperRefusedHint(opts Options) string {
	if RootHelperAcceptsV2(opts) {
		return ""
	}
	return "If the helper refuses them as too new: " + RootHelperNeededHint
}

func containsInt(xs []int, v int) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}
