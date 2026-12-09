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
	"time"

	"github.com/gm2211/grove/internal/install"
)

// tailscaleCask is the Homebrew cask of Tailscale's standalone macOS app: the variant that runs
// before login, which a headless worker Mac needs (the App Store build doesn't).
const tailscaleCask = "tailscale-app"

// tailscaleSetup is what ensureTailscale needs from the host. Tests replace every field.
type tailscaleSetup struct {
	r   install.Runner
	out io.Writer
	// find locates the tailscale CLI (install.FindTailscale).
	find func() (string, error)
	// brew is Homebrew's path, or "" when this user has none.
	brew func() string
	// poll is the gap between two `tailscale status` reads; daemonWait and loginWait bound the
	// wait for the daemon to answer and for the sign-in.
	poll, daemonWait, loginWait time.Duration
}

// newTailscaleSetup is ensureTailscale on this host. Tests replace it.
var newTailscaleSetup = defaultTailscaleSetup

func defaultTailscaleSetup(r install.Runner, out io.Writer) tailscaleSetup {
	return tailscaleSetup{
		r: r, out: out,
		find: func() (string, error) { return install.FindTailscale(nil, nil) },
		brew: func() string {
			if p, err := exec.LookPath("brew"); err == nil {
				return p
			}
			for _, p := range []string{"/opt/homebrew/bin/brew", "/usr/local/bin/brew"} {
				if _, err := os.Stat(p); err == nil {
					return p
				}
			}
			return ""
		},
		poll: time.Second, daemonWait: 90 * time.Second, loginWait: 10 * time.Minute,
	}
}

// ensureTailscale gets this Mac onto the tailnet so `grove setup` is the only command an operator
// runs: it installs the standalone Tailscale app through Homebrew when there is no Tailscale,
// starts it when its daemon doesn't answer, and signs it in (printing the sign-in link and opening
// it in the browser) when it is logged out or stopped, waiting until the backend runs. It returns
// the running status. It never handles a Tailscale password: the sign-in happens in the browser.
func ensureTailscale(ctx context.Context, ts tailscaleSetup) (*install.TailscaleStatus, error) {
	bin, err := ts.find()
	if errors.Is(err, install.ErrAppStoreTailscale) {
		return nil, fmt.Errorf("Tailscale setup required: %w", err)
	}
	if err != nil {
		if bin, err = installTailscale(ctx, ts); err != nil {
			return nil, err
		}
	}
	st, err := install.GetTailscaleStatus(ctx, ts.r, bin)
	if err == nil && st.BackendState == "Running" {
		return st, nil
	}
	if err != nil || st.BackendState == "" || st.BackendState == "NoState" {
		// The daemon isn't answering: the app isn't open (or is still starting).
		if st, err = startTailscale(ctx, ts, bin); err != nil {
			return nil, err
		}
		if st.BackendState == "Running" {
			return st, nil
		}
	}
	return signInTailscale(ctx, ts, bin)
}

// installTailscale installs the standalone app with `brew install --cask tailscale-app` (its
// installer asks for an admin password through sudo, on this terminal) and returns the CLI.
func installTailscale(ctx context.Context, ts tailscaleSetup) (string, error) {
	brew := ts.brew()
	if brew == "" {
		return "", errors.New("Tailscale is not installed and this account has no Homebrew to install it with. Install the standalone app from https://tailscale.com/download/macos, then run `grove setup` again")
	}
	fmt.Fprintf(ts.out, "Tailscale is not installed. Installing the standalone app (brew install --cask %s); macOS may ask for an admin password...\n", tailscaleCask)
	if err := ts.r.RunAttached(ctx, brew, "install", "--cask", tailscaleCask); err != nil {
		return "", fmt.Errorf("install Tailscale: %w. Install the standalone app from https://tailscale.com/download/macos (an admin account can), then run `grove setup` again", err)
	}
	bin, err := ts.find()
	if err != nil {
		return "", fmt.Errorf("Tailscale was installed but its CLI wasn't found: %w", err)
	}
	return bin, nil
}

// startTailscale opens the Tailscale app and waits for its daemon to answer.
func startTailscale(ctx context.Context, ts tailscaleSetup, bin string) (*install.TailscaleStatus, error) {
	app := appBundleOf(bin)
	if app == "" {
		// Homebrew's open-source tailscaled: it runs as a root LaunchDaemon grove doesn't install.
		return nil, fmt.Errorf("Tailscale's daemon is not running. Start it (`sudo %s install-system-daemon`), or install the standalone app from https://tailscale.com/download/macos, then run `grove setup` again", filepath.Join(filepath.Dir(bin), "tailscaled"))
	}
	fmt.Fprintln(ts.out, "Starting Tailscale... (if macOS asks to allow Tailscale's VPN configuration or system extension, allow it)")
	if _, stderr, err := ts.r.Run(ctx, "/usr/bin/open", "-g", app); err != nil {
		return nil, fmt.Errorf("open %s: %w %s", app, err, strings.TrimSpace(stderr))
	}
	wctx, cancel := context.WithTimeout(ctx, ts.daemonWait)
	defer cancel()
	for {
		st, err := install.GetTailscaleStatus(wctx, ts.r, bin)
		if err == nil && st.BackendState != "" && st.BackendState != "NoState" {
			return st, nil
		}
		if sleepCtx(wctx, ts.poll) != nil {
			return nil, fmt.Errorf("Tailscale did not start within %s. Open Tailscale, allow what macOS asks for, then run `grove setup` again", ts.daemonWait)
		}
	}
}

// signInTailscale runs `tailscale up` (which waits for the login) and, while it runs, shows the
// sign-in link the backend reports and opens it in the browser, until the backend is Running.
func signInTailscale(ctx context.Context, ts tailscaleSetup, bin string) (*install.TailscaleStatus, error) {
	wctx, cancel := context.WithTimeout(ctx, ts.loginWait)
	defer cancel()
	type upResult struct {
		stderr string
		err    error
	}
	upDone := make(chan upResult, 1)
	go func() {
		_, stderr, err := ts.r.Run(wctx, bin, "up")
		upDone <- upResult{stderr, err}
	}()
	fmt.Fprintln(ts.out, "Connecting this Mac to Tailscale...")
	shown := ""
	askedApproval := false
	var upErr *upResult
	for {
		st, err := install.GetTailscaleStatus(wctx, ts.r, bin)
		if err == nil {
			if st.BackendState == "Running" {
				if shown != "" {
					fmt.Fprintln(ts.out, "Signed in to Tailscale.")
				}
				return st, nil
			}
			if st.BackendState == "NeedsMachineAuth" && !askedApproval {
				askedApproval = true
				fmt.Fprintln(ts.out, "\nThis tailnet requires device approval: approve this Mac at https://login.tailscale.com/admin/machines (setup continues by itself once it's approved)...")
			}
			if st.AuthURL != "" && st.AuthURL != shown {
				shown = st.AuthURL
				fmt.Fprintf(ts.out, "\nSign in to Tailscale to continue:\n\n  %s\n\nOpening it in your browser; setup continues by itself once you're signed in (waiting up to %s)...\n", shown, ts.loginWait)
				if strings.HasPrefix(shown, "https://") {
					_, _, _ = ts.r.Run(wctx, "/usr/bin/open", shown)
				}
			}
		}
		if upErr != nil && upErr.err != nil && wctx.Err() != nil {
			// The wait ran out (or the caller stopped) and took `tailscale up` with it: that is
			// a sign-in that never came, not a failure of the command.
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("Tailscale was not signed in within %s; run `grove setup` again to retry", ts.loginWait)
		}
		if upErr != nil && upErr.err != nil {
			// `tailscale up` gave up (e.g. it wants every non-default flag restated) and the
			// backend isn't running: say why.
			msg := strings.TrimSpace(upErr.stderr)
			if msg == "" {
				msg = upErr.err.Error()
			}
			return nil, fmt.Errorf("`tailscale up` failed: %s. Fix that (or connect from the Tailscale menu), then run `grove setup` again", msg)
		}
		select {
		case r := <-upDone:
			upErr = &r
			continue // read the status once more before judging the result
		default:
		}
		if sleepCtx(wctx, ts.poll) != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("Tailscale was not signed in within %s; run `grove setup` again to retry", ts.loginWait)
		}
	}
}

// appBundleOf returns the .app bundle a CLI path lies inside, or "".
func appBundleOf(bin string) string {
	if i := strings.Index(bin, ".app/"); i >= 0 {
		return bin[:i+len(".app")]
	}
	return ""
}
