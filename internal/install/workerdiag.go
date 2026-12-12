package install

import (
	"context"
	"fmt"
	"io"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// WorkerRunningAs reports whether an Orchard worker runs as account right now.
func WorkerRunningAs(ctx context.Context, r Runner, account string) bool {
	stdout, _, err := r.Run(ctx, "/bin/ps", "-axo", "user=,command=")
	if err != nil {
		return false
	}
	for _, u := range orchardWorkerUsers(stdout) {
		if u == account {
			return true
		}
	}
	return false
}

// WaitWorkerRunning polls for up to wait for account's worker to show up.
func WaitWorkerRunning(ctx context.Context, r Runner, account string, wait, poll time.Duration) bool {
	deadline := time.Now().Add(wait)
	for {
		if WorkerRunningAs(ctx, r, account) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(poll):
		}
	}
}

var (
	launchdStateRE    = regexp.MustCompile(`(?m)^\s*state = (.+)$`)
	launchdLastExitRE = regexp.MustCompile(`(?m)^\s*last exit code = (.+)$`)
	launchdRunsRE     = regexp.MustCompile(`(?m)^\s*runs = (\d+)$`)
)

// exitHints say what a worker wrapper's exit status means, in the words of its own checks.
var exitHints = map[string]string{
	"78": "the wrapper found no headless Tart (Grove Tart.app) for this account; the worker install as this account puts it back",
	"1":  "Orchard exited with an error: the log below says which",
}

// DiagnoseWorkerDaemon prints why account's Orchard worker LaunchDaemon isn't running: launchd's
// state, runs and last exit code for it, and the end of its error logs. It reads them through
// `sudo -n`, so it needs the admin's sudo session; without one it says what it couldn't read.
// It never changes anything.
func DiagnoseWorkerDaemon(ctx context.Context, r Runner, account, home string, out io.Writer) {
	fmt.Fprintf(out, "\n%s's worker is installed but not running. What launchd says:\n", account)
	printed, _, err := r.Run(ctx, "/usr/bin/sudo", "-n", "/bin/launchctl", "print", "system/"+orchardWorkerLabel)
	if err != nil {
		fmt.Fprintf(out, "  launchd has no %s loaded (%v): the worker daemon step installs and loads it\n", orchardWorkerLabel, firstLine(err.Error()))
	} else {
		state, exit, runs := match1(launchdStateRE, printed), match1(launchdLastExitRE, printed), match1(launchdRunsRE, printed)
		fmt.Fprintf(out, "  state %s, started %s times, last exit code %s\n", orUnknownField(state), orUnknownField(runs), orUnknownField(exit))
		if h, ok := exitHints[strings.TrimSpace(exit)]; ok {
			fmt.Fprintf(out, "  exit %s: %s\n", strings.TrimSpace(exit), h)
		}
	}
	if home == "" {
		if u, err := user.Lookup(account); err == nil {
			home = u.HomeDir
		}
	}
	_, helperErr := helperLogPaths(account, orchardWorkerLabel)
	for _, log := range []string{helperErr, filepath.Join(home, "Library", "Logs", "grove", "orchard-worker.err.log")} {
		tail, _, err := r.Run(ctx, "/usr/bin/sudo", "-n", "/usr/bin/tail", "-n", "15", log)
		if err != nil || strings.TrimSpace(tail) == "" {
			continue
		}
		fmt.Fprintf(out, "\nLast lines of %s:\n", log)
		for _, l := range strings.Split(strings.TrimRight(tail, "\n"), "\n") {
			fmt.Fprintf(out, "  %s\n", l)
		}
	}
}

func match1(re *regexp.Regexp, s string) string {
	if m := re.FindStringSubmatch(s); m != nil {
		return strings.TrimSpace(m[1])
	}
	return ""
}

func orUnknownField(s string) string {
	if s == "" {
		return "?"
	}
	return s
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// TrustInstalledTaps trusts every tap grove relies on that is tapped here but not trusted, for
// this account (trust is per user): what doctor's brew-trust rows report.
func TrustInstalledTaps(ctx context.Context, r Runner, out io.Writer) error {
	var errs []string
	for _, tap := range requiredTaps {
		info, err := fetchTapInfo(ctx, r, tap.Name)
		if err != nil || !info.Installed || info.Trusted {
			continue
		}
		fmt.Fprintf(out, "Trusting Homebrew tap %s for this account.\n", tap.Name)
		if err := trustTap(ctx, r, tap, out); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", tap.Name, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("trust taps: %s", strings.Join(errs, "; "))
	}
	return nil
}
