package install

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// A worker Mac runs Orchard's worker and grove's credential broker as system LaunchDaemons with a
// UserName, not as LaunchAgents: a daemon starts at boot with nobody logged in, so the Mac serves
// jobs after a reboot until someone signs in, and the install can be run from a `su - <user>`
// shell that has no GUI session to bootstrap an agent into. UserName keeps the processes (and the
// VMs they boot) the user's, with the user's files and no more privilege than an agent had.
//
// Installing a daemon needs root, so it is staged and installed like the VM firewall
// (hostfirewall.go): the user's install writes ConfigDir()/launchd/<label>.plist, and one
// privileged step runs (or, without sudo, prints for an admin) the script that copies the staged plists
// into /Library/LaunchDaemons as root's and loads them.

// daemon is one of the worker Mac's LaunchDaemons.
type daemon struct {
	Name    string // short, for step names: "orchard-worker", "broker"
	Label   string // launchd label, and the plist's file name
	Program string // what `launchctl print` shows for it once it is loaded
	Render  func() (string, error)
	// Spec is the job without UserName: rendered as is, it is the per-user LaunchAgent of a
	// rootless install (see rootless.go); Render adds the UserName a LaunchDaemon needs.
	Spec LaunchAgentSpec
	Logs []string // files launchd opens as StandardOut/ErrorPath, pre-created as the user
}

// daemonPaths are where a daemon's plist is staged (the user's, for the admin to copy) and where it
// is installed (root's).
func daemonPaths(opts Options, label string) (staged, installed string) {
	return filepath.Join(opts.ConfigDir(), "launchd", label+".plist"),
		filepath.Join(opts.launchDaemonsDir(), label+".plist")
}

// legacyAgentPlist is where earlier groves rendered the same job as a per-user LaunchAgent.
func legacyAgentPlist(opts Options, label string) string {
	return filepath.Join(opts.LaunchAgentsDir(), label+".plist")
}

// daemonPlist renders spec as a LaunchDaemon for the worker user. UserName is never left out
// (a daemon without one runs as root) and never root; the install command repeats the check on the
// root-owned copy before it loads anything.
func daemonPlist(opts Options, spec LaunchAgentSpec) (string, error) {
	user, err := opts.workerUser()
	if err != nil {
		return "", err
	}
	spec.UserName = user
	// Its own security session: never the console user's (see LaunchAgentSpec.SessionCreate).
	spec.SessionCreate = true
	return RenderLaunchAgent(spec)
}

// workerDaemons are the two daemons a worker Mac runs.
func workerDaemons(opts Options) []daemon {
	wrapper := workerWrapperPath(opts)
	groveBin := groveExecutable(opts)
	logs := func(name string) []string {
		return []string{filepath.Join(opts.LogDir(), name+".log"), filepath.Join(opts.LogDir(), name+".err.log")}
	}
	return []daemon{
		{
			Name: "orchard-worker", Label: orchardWorkerLabel, Program: wrapper, Logs: logs("orchard-worker"),
			Spec:   workerJobSpec(opts, wrapper),
			Render: func() (string, error) { return workerDaemonPlist(opts, wrapper) },
		},
		{
			Name: "broker", Label: brokerLabel, Program: groveBin, Logs: logs("broker"),
			Spec:   brokerJobSpec(opts, groveBin),
			Render: func() (string, error) { return brokerDaemonPlist(opts, groveBin) },
		},
	}
}

// daemonStageStep renders d's plist into the user's config dir and creates its log files as the
// user (launchd would otherwise create them as root, and the daemon could not append to them).
func daemonStageStep(opts Options, d daemon) Step {
	staged, installed := daemonPaths(opts, d.Label)
	return Step{
		Name: "daemon-stage:" + d.Name,
		Description: fmt.Sprintf("Render %s, the LaunchDaemon (%s, running as the installing user) that the worker-daemons step installs as %s; logs under %s.",
			staged, d.Label, installed, opts.LogDir()),
		Check: func(ctx context.Context) (bool, error) {
			for _, l := range d.Logs {
				if _, err := os.Stat(l); err != nil {
					return false, nil
				}
			}
			return fileHasContent(staged, d.Render)(ctx)
		},
		Apply: func(ctx context.Context) error {
			content, err := d.Render()
			if err != nil {
				return err
			}
			if err := os.MkdirAll(opts.LogDir(), 0o755); err != nil {
				return err
			}
			for _, l := range d.Logs {
				f, err := os.OpenFile(l, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
				if err != nil {
					return err
				}
				f.Close()
			}
			return writeFile(staged, content)
		},
	}
}

// plistSHA256 is the hex SHA-256 of the plist grove renders for d, or "" if it can't render one.
func plistSHA256(d daemon) string {
	plist, err := d.Render()
	if err != nil {
		return ""
	}
	sum := sha256.Sum256([]byte(plist))
	return hex.EncodeToString(sum[:])
}

// daemonsRootScript is the root script that installs and (re)loads the daemons: for each, copy the
// staged plist into place as root's and check the copy is byte-identical to the plist grove renders
// (its SHA-256 is in the script). The staged file belongs to the worker user, who could add keys
// such as GroupName or a different Label, or make it a symlink to a file only root can read; the
// root-owned copy is 0600 until it passes the check (so nothing it was pointed at is readable),
// can't change between the check and the load, and a failing check removes it and stops the script. Then boot out the same job if it
// was a LaunchAgent in the user's session or already a daemon, bootstrap it into the system
// domain, and remove the user's old agent plist so it can't run a second worker at the next login.
func daemonsRootScript(opts Options, user string, ds []daemon) (string, error) {
	if user == "" || user == "root" {
		return "", fmt.Errorf("the worker user must not be root")
	}
	uid := opts.workerUID()
	var installs, loads []string
	for _, d := range ds {
		staged, installed := daemonPaths(opts, d.Label)
		sum := plistSHA256(d)
		if len(sum) != 64 {
			return "", fmt.Errorf("cannot render the %s plist to pin it", d.Label)
		}
		installs = append(installs,
			fmt.Sprintf("/usr/bin/install -o root -g wheel -m 0600 %s %s", shQuote(staged), shQuote(installed)),
			fmt.Sprintf("[ \"$(/usr/bin/shasum -a 256 < %s | /usr/bin/cut -d' ' -f1)\" = %s ] || { /bin/rm -f %s; echo %s >&2; exit 1; }",
				shQuote(installed), shQuote(sum), shQuote(installed),
				shQuote(installed+" is not the plist grove renders for "+user+"; removed it rather than load it")),
			fmt.Sprintf("/bin/chmod 0644 %s", shQuote(installed)))
		loads = append(loads, fmt.Sprintf("/bin/launchctl bootout gui/%d/%s 2>/dev/null || true", uid, d.Label))
		loads = append(loads, systemReloadRoot(d.Label, installed)...)
		loads = append(loads, fmt.Sprintf("/bin/rm -f %s", shQuote(legacyAgentPlist(opts, d.Label))))
	}
	return strings.Join(append(installs, loads...), "\n") + "\n", nil
}

// systemReloadRoot is the root text that (re)loads the system-domain job label from installed: boot
// out whatever has the label (not loaded is fine), wait until launchd has actually unloaded it, then
// bootstrap. bootout returns before launchd has finished, and bootstrapping a job that is still
// loaded fails with "Bootstrap failed: 5: Input/output error" (a worker Mac whose daemons were
// already running hit exactly that). The wait is bounded (10s); past it, and once more after a short
// pause, bootstrap runs anyway so its own error says what is wrong.
func systemReloadRoot(label, installed string) []string {
	target := "system/" + label // a fixed com.grove.* label: nothing to quote
	return []string{
		fmt.Sprintf("/bin/launchctl bootout %s 2>/dev/null || true", target),
		fmt.Sprintf("i=0; while /bin/launchctl print %s >/dev/null 2>&1 && [ \"$i\" -lt 20 ]; do /bin/sleep 0.5; i=$((i+1)); done", target),
		fmt.Sprintf("/bin/launchctl bootstrap system %s || { /bin/sleep 2; /bin/launchctl bootstrap system %s; }", shQuote(installed), shQuote(installed)),
	}
}

// waitSystemUnloaded waits (up to launchdRelaunchWait) until launchd no longer has label loaded in
// the system domain: the Go side of systemReloadRoot's wait, for a root --yes run.
func waitSystemUnloaded(ctx context.Context, r Runner, label string) {
	deadline := time.Now().Add(launchdRelaunchWait)
	for time.Now().Before(deadline) {
		if _, _, err := r.Run(ctx, "sudo", "launchctl", "print", "system/"+label); err != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(launchdPoll):
		}
	}
}

// daemonLoaded reports whether launchd has d loaded in the system domain running its program.
func daemonLoaded(ctx context.Context, r Runner, d daemon) bool {
	stdout, _, err := r.Run(ctx, "launchctl", "print", "system/"+d.Label)
	return err == nil && strings.Contains(stdout, d.Program)
}

// daemonStale reports whether d's running process predates its program: the binary (or script) was
// replaced after the process started, or the file the process was started from is gone. It is how
// an install notices a broker that `brew upgrade` left running on the old build (the plist and the
// job label are unchanged, so "same plist and loaded" alone says all is well). Any uncertainty (not
// running, an unreadable pid, start time or file) is "not stale": a restart that cannot be verified
// to help would only repeat on every run.
func daemonStale(ctx context.Context, r Runner, d daemon) bool {
	return unitStale(ctx, r, "system/"+d.Label, d.Program)
}

// WorkerDaemonsStale names the worker daemons (or, for a rootless install, agents) of this user's
// worker whose running process predates its program: the ones `brew upgrade` or an update left on
// the old build. Empty when none is, or when a job is not running (see daemonStale).
func WorkerDaemonsStale(ctx context.Context, r Runner, opts Options) []string {
	var stale []string
	for _, d := range workerDaemons(opts) {
		s := daemonStale(ctx, r, d)
		if !s {
			if _, err := os.Stat(agentPlistPath(opts, d.Label)); err == nil {
				s = unitStale(ctx, r, agentDomain(opts)+"/"+d.Label, d.Program)
			}
		}
		if s {
			stale = append(stale, d.Name)
		}
	}
	return stale
}

// unitStale is daemonStale for the launchd job target (system/<label> or gui/<uid>/<label>).
func unitStale(ctx context.Context, r Runner, target, program string) bool {
	stdout, _, err := r.Run(ctx, "launchctl", "print", target)
	if err != nil {
		return false
	}
	m := daemonPIDRE.FindStringSubmatch(stdout)
	if m == nil {
		return false
	}
	resolved, err := filepath.EvalSymlinks(program)
	if err != nil {
		return false
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return false
	}
	lstart, _, err := r.Run(ctx, "ps", "-o", "lstart=", "-p", m[1])
	if err != nil {
		return false
	}
	started, err := time.ParseInLocation("Mon Jan _2 15:04:05 2006", strings.Join(strings.Fields(lstart), " "), time.Local)
	if err != nil {
		return false
	}
	if info.ModTime().After(started) {
		return true
	}
	// The binary the process runs was deleted (brew cleanup removed the old Cellar).
	comm, _, err := r.Run(ctx, "ps", "-o", "comm=", "-p", m[1])
	if comm = strings.TrimSpace(comm); err == nil && filepath.IsAbs(comm) {
		if _, statErr := os.Stat(comm); errors.Is(statErr, fs.ErrNotExist) {
			return true
		}
	}
	return false
}

// workerDaemonsStep installs and loads the daemons. It is privileged, so without root and --yes it
// is run as part of the root script, like pmset and the VM firewall. Its check compares what is installed
// with what grove renders, never with the staged copy.
func workerDaemonsStep(r Runner, opts Options, ds []daemon) Step {
	if cfg, ok := rootHelperV2For(opts); ok {
		return helperDaemonsStep(r, opts, cfg, ds)
	}
	user, _ := opts.workerUser() // BuildPlan has already refused a root user
	return Step{
		Name:        "worker-daemons",
		Privileged:  true,
		Description: "Install the worker and broker LaunchDaemons as root's, pinned by SHA-256, and load them (they run at boot as " + user + ", with nobody logged in).",
		Root: func(ctx context.Context) (string, error) {
			return daemonsRootScript(opts, user, daemonsToReload(ctx, r, opts, ds))
		},
		Check: func(ctx context.Context) (bool, error) {
			for _, d := range ds {
				_, installed := daemonPaths(opts, d.Label)
				same, err := fileHasContent(installed, d.Render)(ctx)
				if err != nil || !same {
					return false, err
				}
				if !daemonLoaded(ctx, r, d) || daemonStale(ctx, r, d) {
					return false, nil
				}
			}
			return true, nil
		},
		Apply: func(ctx context.Context) error {
			ds := daemonsToReload(ctx, r, opts, ds)
			for _, d := range ds {
				staged, installed := daemonPaths(opts, d.Label)
				if _, _, err := r.Run(ctx, "sudo", "install", "-o", "root", "-g", "wheel", "-m", "0644", staged, installed); err != nil {
					return err
				}
				want, err := d.Render()
				got, readErr := os.ReadFile(installed) // root's copy, world-readable
				if err != nil || readErr != nil || string(got) != want || user == "" || user == "root" {
					_, _, _ = r.Run(ctx, "sudo", "rm", "-f", installed)
					return fmt.Errorf("%s is not the plist grove renders for %s (the staged copy was changed?); removed it rather than load it", installed, user)
				}
			}
			for _, d := range ds {
				_, installed := daemonPaths(opts, d.Label)
				// Not loaded is fine for both bootouts: the job may never have been an agent here.
				_, _, _ = r.Run(ctx, "sudo", "launchctl", "bootout", fmt.Sprintf("gui/%d/%s", os.Getuid(), d.Label))
				_, _, _ = r.Run(ctx, "sudo", "launchctl", "bootout", "system/"+d.Label)
				waitSystemUnloaded(ctx, r, d.Label)
				if _, _, err := r.Run(ctx, "sudo", "launchctl", "bootstrap", "system", installed); err != nil {
					return err
				}
				_, _, _ = r.Run(ctx, "sudo", "rm", "-f", legacyAgentPlist(opts, d.Label))
			}
			return nil
		},
	}
}

// checkLoginSession reports whether the worker user has a login (GUI) session on this Mac. The worker
// LaunchDaemon starts with nobody logged in, which is all a Linux VM needs, but a macOS guest does
// not boot without one: Virtualization.framework signs with a Secure Enclave host key that only the
// user's unlocked login keychain can use, and fails with VZErrorDomain -9 "The virtual machine
// encountered a security error … Failed to get current host key" (errSecInteractionNotAllowed in
// the system log). A worker that only runs Linux VMs is fine, so this warns rather than fails.
func checkLoginSession(ctx context.Context, r Runner, opts Options) CheckResult {
	const name = "login-session"
	if _, _, err := r.Run(ctx, "launchctl", "print", fmt.Sprintf("gui/%d", opts.workerUID())); err == nil {
		return CheckResult{Name: name, OK: true, Detail: opts.userLabel() + " is logged in, so macOS VMs can boot"}
	}
	return CheckResult{Name: name, OK: true, Warn: true,
		Detail: opts.userLabel() + " has no login session here: Linux VMs run, but macOS VMs fail with \"security error … Failed to get current host key\" until " + opts.userLabel() + " logs in, or until an operator unlocks its keychain from the control panel (Unlock keychain, kept in memory only, again after every reboot)"}
}

// daemonsRemediation is what `grove doctor` tells an operator to do about a daemon that isn't
// installed or loaded.
func daemonsRemediation(opts Options) string {
	return rootHelperV2Fix(opts)
}

// checkWorkerDaemon reports on the Orchard worker's LaunchDaemon: that it is the one this grove
// renders (so it runs as the worker user), that launchd has it loaded, and that no per-user
// LaunchAgent for the same job is left to start a second worker at the next login.
func checkWorkerDaemon(ctx context.Context, r Runner, opts Options) CheckResult {
	const name = "worker-daemon"
	user, err := opts.workerUser()
	if err != nil {
		return CheckResult{Name: name, OK: false, Detail: err.Error()}
	}
	d := workerDaemons(opts)[0]
	_, installed := daemonPaths(opts, d.Label)
	same, err := daemonPlistCurrent(ctx, opts, d)
	if err != nil {
		return CheckResult{Name: name, OK: false, Detail: err.Error()}
	}
	if !same {
		detail := installed + " is not the one this grove renders"
		if _, statErr := os.Stat(installed); statErr != nil {
			detail = "not installed as a LaunchDaemon, so the worker stops when " + user + " logs out and does not start at boot"
		}
		return CheckResult{Name: name, OK: false, Detail: detail, Remediation: daemonsRemediation(opts)}
	}
	if !daemonLoaded(ctx, r, d) {
		return CheckResult{Name: name, OK: false, Detail: d.Label + " is not loaded in the system domain", Remediation: daemonsRemediation(opts)}
	}
	if _, err := os.Stat(legacyAgentPlist(opts, d.Label)); err == nil {
		return CheckResult{Name: name, OK: false,
			Detail:      legacyAgentPlist(opts, d.Label) + " is still there and would start a second worker at login",
			Remediation: "run `grove doctor --fix` as " + user + ", which removes it now that the daemon is loaded"}
	}
	return CheckResult{Name: name, OK: true, Detail: d.Label + " runs at boot as " + user}
}

var daemonPIDRE = regexp.MustCompile(`(?m)^\s*pid = (\d+)\s*$`)

// restartDaemon makes a running daemon start over onto new files or a new credential: SIGTERM, and
// its KeepAlive restarts it. (`launchctl kickstart` on a system job needs root; the process is the
// user's, so the user can signal it.) A daemon that isn't loaded or isn't running is left alone:
// the install loads it, or launchd starts it, with the new files anyway.
func restartDaemon(ctx context.Context, r Runner, label string) {
	// A rootless install runs the same job as this user's LaunchAgent; try the system domain first.
	for _, domain := range []string{"system", fmt.Sprintf("gui/%d", os.Getuid())} {
		stdout, _, err := r.Run(ctx, "launchctl", "print", domain+"/"+label)
		if err != nil {
			continue
		}
		if m := daemonPIDRE.FindStringSubmatch(stdout); m != nil {
			_, _, _ = r.Run(ctx, "kill", "-TERM", m[1])
		}
		return
	}
}

// InstalledWorker is what the worker's root-owned LaunchDaemons say about the worker installed on
// this Mac: the user it runs as, and the control plane its broker talks to.
type InstalledWorker struct {
	User      string
	ServerURL string // "" for a broker installed without --server (a control plane from before it)
}

var (
	plistUserNameRE = regexp.MustCompile(`<key>UserName</key>\s*<string>([^<]*)</string>`)
	plistServerRE   = regexp.MustCompile(`<string>--server</string>\s*<string>([^<]*)</string>`)
)

// FindInstalledWorker reads the installed (not staged) Orchard worker and broker LaunchDaemons.
// Only root writes /Library/LaunchDaemons, and only after a plist passed its SHA-256 pin, so an
// admin's grove can rely on them for another user without reading anything that user can change.
// ok is false unless both are installed, for the same, non-root user.
func FindInstalledWorker(opts Options) (InstalledWorker, bool) {
	var users []string
	var server string
	for _, label := range []string{orchardWorkerLabel, brokerLabel} {
		_, installed := daemonPaths(opts, label)
		b, err := os.ReadFile(installed)
		if err != nil {
			return InstalledWorker{}, false
		}
		m := plistUserNameRE.FindSubmatch(b)
		if m == nil {
			return InstalledWorker{}, false
		}
		users = append(users, html.UnescapeString(string(m[1])))
		if label == brokerLabel {
			if m := plistServerRE.FindSubmatch(b); m != nil {
				server = html.UnescapeString(string(m[1]))
			}
		}
	}
	if users[0] == "" || users[0] == "root" || users[0] != users[1] {
		return InstalledWorker{}, false
	}
	if server != "" {
		if u, err := url.Parse(server); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return InstalledWorker{}, false
		}
	}
	return InstalledWorker{User: users[0], ServerURL: server}, true
}

// installedBrokerArgs is the program and arguments of this user's installed broker: its
// LaunchDaemon, else its LaunchAgent (rootless). nil when neither is there.
func installedBrokerArgs(opts Options) []string {
	user, err := opts.workerUser()
	if err != nil {
		return nil
	}
	_, daemonPlist := daemonPaths(opts, brokerLabel)
	for _, path := range []string{daemonPlist, agentPlistPath(opts, brokerLabel)} {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if m := plistUserNameRE.FindSubmatch(b); m != nil && html.UnescapeString(string(m[1])) != user {
			continue // another account's worker
		}
		_, rest, _ := strings.Cut(string(b), "<key>ProgramArguments</key>")
		rest, _, _ = strings.Cut(rest, "</array>")
		var args []string
		for _, m := range plistStringRE.FindAllStringSubmatch(rest, -1) {
			args = append(args, html.UnescapeString(m[1]))
		}
		if len(args) > 0 {
			return args
		}
	}
	return nil
}

// installedGroveBin is the grove this user's installed broker runs, while it is still there, or
// "". The user's own copy, once there is one, is what an update installs into and comes first.
func installedGroveBin(opts Options) string {
	if userOwnedRegularFile(UserGroveBin(opts), opts.workerUID()) {
		return ""
	}
	args := installedBrokerArgs(opts)
	if len(args) == 0 || !filepath.IsAbs(args[0]) {
		return ""
	}
	if _, err := os.Stat(args[0]); err != nil {
		return ""
	}
	return args[0]
}

// installedServerURL is the --server this user's worker was installed with, or "": from the
// installed broker, else, with none, the worker wrapper.
func installedServerURL(opts Options) string {
	valid := func(server string) string {
		if u, err := url.Parse(server); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return ""
		}
		return server
	}
	if args := installedBrokerArgs(opts); args != nil {
		for i := 1; i+1 < len(args); i++ {
			if args[i] == "--server" {
				return valid(args[i+1])
			}
		}
		return "" // installed without --server: the grove config's server.url is used
	}
	b, err := os.ReadFile(workerWrapperPath(opts))
	if err != nil {
		return ""
	}
	const flag = "broker pull-login --server "
	_, rest, ok := strings.Cut(string(b), flag)
	if !ok {
		return ""
	}
	quoted, err := strconv.QuotedPrefix(rest)
	if err != nil {
		return ""
	}
	server, err := strconv.Unquote(quoted)
	if err != nil {
		return ""
	}
	return valid(server)
}

// daemonsToReload is the daemons the root step must install and load again: those not installed as
// rendered, not loaded, running an older program or still doubled by a LaunchAgent. An update
// leaves the Orchard worker current, and reloading it would drop its keychain unlock and jobs. All
// of them when none looks off.
func daemonsToReload(ctx context.Context, r Runner, opts Options, ds []daemon) []daemon {
	var off []daemon
	for _, d := range ds {
		_, installed := daemonPaths(opts, d.Label)
		same, err := fileHasContent(installed, d.Render)(ctx)
		_, agentErr := os.Stat(legacyAgentPlist(opts, d.Label))
		if err != nil || !same || agentErr == nil || !daemonLoaded(ctx, r, d) || daemonStale(ctx, r, d) {
			off = append(off, d)
		}
	}
	if len(off) == 0 {
		return ds
	}
	return off
}

// RestartOrchardWorker makes this user's running Orchard worker start over, so its wrapper fetches
// a registry login the control plane just armed. One that isn't running is left alone.
func RestartOrchardWorker(ctx context.Context, r Runner) {
	restartDaemon(ctx, r, orchardWorkerLabel)
}
