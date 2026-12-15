package install

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// tailscaledSocket is the LocalAPI socket of the open-source tailscaled (Homebrew's
// homebrew.mxcl.tailscale LaunchDaemon). A package var so tests can point it elsewhere.
var tailscaledSocket = "/var/run/tailscaled.socket"

const tailscaledPrefsURL = "http://local-tailscaled.sock/localapi/v0/prefs"

// tailscaleSSHOnBody is the one prefs change the step makes: run the Tailscale SSH server.
const tailscaleSSHOnBody = `{"RunSSHSet":true,"RunSSH":true}`

// tailscaleSocketExists reports whether the open-source tailscaled's socket is here.
func tailscaleSocketExists(opts Options) bool {
	if ex := opts.exists(); ex != nil {
		return ex(tailscaledSocket)
	}
	return defaultPathExists(tailscaledSocket)
}

// readTailscaleSSHPrefs asks tailscaled's LocalAPI over its socket (any user may read it) whether
// the SSH server is on. Only system curl is run.
func readTailscaleSSHPrefs(ctx context.Context, r Runner) (string, error) {
	out, _, err := r.Run(ctx, "/usr/bin/curl", "-sS", "-m", "5", "--unix-socket", tailscaledSocket, tailscaledPrefsURL)
	return out, err
}

func tailscaleRunSSH(prefs string) bool {
	var p struct{ RunSSH bool }
	return json.Unmarshal([]byte(prefs), &p) == nil && p.RunSSH
}

// tailscaleSSHStep turns on Tailscale SSH on a worker Mac, so a Mac without Remote Login can still
// be reached and repaired with `tailscale ssh` (who may connect is the tailnet's SSH policy). It
// goes through tailscaled's LocalAPI as a root step: only system curl, no password, nothing stored.
// Tailscale's macOS app can't run the SSH server at all, so there it only says how to switch.
func tailscaleSSHStep(r Runner, opts Options) *Step {
	if opts.goos() != "darwin" {
		return nil
	}
	if tailscaleSocketExists(opts) {
		return &Step{
			Name:       "tailscale-ssh",
			Privileged: true,
			Description: "Turn on Tailscale SSH (open-source tailscaled), so other machines on the tailnet can `tailscale ssh` to this Mac to repair it; " +
				"who may connect is the tailnet's SSH policy.",
			Check: func(ctx context.Context) (bool, error) {
				out, err := readTailscaleSSHPrefs(ctx, r)
				if err != nil {
					return false, nil
				}
				return tailscaleRunSSH(out), nil
			},
			Root: func(ctx context.Context) (string, error) {
				return fmt.Sprintf("/usr/bin/curl -fsS -m 10 --unix-socket %s -X PATCH -H 'Content-Type: application/json' --data '%s' %s >/dev/null\n",
					shQuote(tailscaledSocket), tailscaleSSHOnBody, tailscaledPrefsURL), nil
			},
			Apply: func(ctx context.Context) error {
				_, _, err := r.Run(ctx, "/usr/bin/curl", "-fsS", "-m", "10", "--unix-socket", tailscaledSocket, "-X", "PATCH",
					"-H", "Content-Type: application/json", "--data", tailscaleSSHOnBody, tailscaledPrefsURL)
				return err
			},
		}
	}
	bin, err := FindTailscale(opts.lookPath(), opts.exists())
	if err == ErrAppStoreTailscale || (err == nil && isTailscaleApp(bin)) {
		return &Step{Name: "tailscale-ssh", SkipReason: "Tailscale's macOS app can't run the Tailscale SSH server, so `tailscale ssh` can't reach this Mac; " +
			"to allow it, switch to Homebrew's tailscaled: quit and remove the app, then `brew install tailscale && sudo brew services start tailscale && sudo tailscale up --ssh`"}
	}
	return nil
}

// tailscaleSSHFix is what an operator runs to let other machines on the tailnet reach this Mac
// with `tailscale ssh`, which is how a Mac without Remote Login can still be repaired remotely.
const tailscaleSSHFix = "sudo tailscale set --ssh"

// tailscaleSSHAppFix is the one action for a Mac on Tailscale's macOS app, which cannot run the
// Tailscale SSH server: run the open-source tailscaled from Homebrew instead, with SSH on.
const tailscaleSSHAppFix = "quit and remove the Tailscale app, then `brew install tailscale && sudo brew services start tailscale && sudo tailscale up --ssh` (Tailscale's macOS app can't run the Tailscale SSH server)"

// tailscaleSSHOffFix is the one action for a Mac whose Tailscale SSH server is off: the doctor's
// fix re-runs the install, whose tailscale-ssh step turns it on (one admin password, once).
const tailscaleSSHOffFix = "sudo grove doctor --fix"

// checkTailscaleSSH says whether this worker Mac accepts `tailscale ssh`, which is how a Mac with
// no Remote Login can still be repaired remotely. It never turns SSH on by itself (that is the
// install's tailscale-ssh step, run by `grove doctor --fix`), and it fails only for what it knows
// for certain: Tailscale's macOS app, which can't run the SSH server at all, and an SSH server that
// is off. No Tailscale CLI, or settings it can't read, stay a warning naming the action. Whether
// the tailnet's policy then lets the control plane in is the control plane's to prove
// (VerifyTailscaleSSH).
func checkTailscaleSSH(ctx context.Context, r Runner, opts Options) CheckResult {
	const name = "tailscale-ssh"
	bin, err := FindTailscale(opts.lookPath(), opts.exists())
	if err == ErrAppStoreTailscale {
		return tailscaleAppBuildResult()
	}
	if err != nil {
		return CheckResult{Name: name, OK: true, Warn: true, Detail: "no Tailscale CLI, so `tailscale ssh` can't reach this Mac. To allow it: " + tailscaleSSHAppFix}
	}
	if tailscaleSocketExists(opts) && bin != tailscaleStandaloneBinary {
		return tailscaleSSHResult(opts, bin, func() (string, error) { return readTailscaleSSHPrefs(ctx, r) })
	}
	return tailscaleSSHResult(opts, bin, func() (string, error) {
		out, _, err := r.Run(ctx, bin, "debug", "prefs")
		return out, err
	})
}

func isTailscaleApp(bin string) bool {
	return bin == tailscaleStandaloneBinary || strings.HasPrefix(bin, "/Applications/")
}

// tailscaleAppBuildResult is the failure for a Mac on Tailscale's macOS app: doctor --fix can't
// swap the app for Homebrew's tailscaled, so a person does.
func tailscaleAppBuildResult() CheckResult {
	return CheckResult{Name: "tailscale-ssh", OK: false, Person: true,
		Detail:      "this Mac runs Tailscale's macOS app, which can't accept `tailscale ssh`; with Remote Login off, nothing can reach it remotely",
		Remediation: tailscaleSSHAppFix}
}

func tailscaleSSHResult(opts Options, bin string, prefs func() (string, error)) CheckResult {
	res := tailscaleSSHState(opts, bin, prefs)
	if res.OK && res.Warn && res.Remediation != "" {
		// doctor shows Remediation only for a failure; a warning carries its action itself.
		res.Detail += ". To allow it: " + res.Remediation
	}
	return res
}

func tailscaleSSHState(opts Options, bin string, prefs func() (string, error)) CheckResult {
	const name = "tailscale-ssh"
	if isTailscaleApp(bin) {
		return tailscaleAppBuildResult()
	}
	out, err := prefs()
	if err != nil {
		return CheckResult{Name: name, OK: true, Warn: true, Detail: "cannot read Tailscale's settings: " + firstLine(err.Error()), Remediation: tailscaleSSHFix}
	}
	var p struct{ RunSSH bool }
	if err := json.Unmarshal([]byte(out), &p); err != nil {
		return CheckResult{Name: name, OK: true, Warn: true, Detail: "cannot read Tailscale's settings", Remediation: tailscaleSSHFix}
	}
	if !p.RunSSH {
		res := CheckResult{Name: name, OK: false, Detail: "Tailscale SSH is off, so `tailscale ssh` can't reach this Mac", Remediation: tailscaleSSHOffFix}
		if opts.Rootless {
			// A rootless install does no root step, so --fix can't turn it on: an admin does.
			res.Person, res.Remediation = true, tailscaleSSHFix
		}
		return res
	}
	return CheckResult{Name: name, OK: true, Detail: "on: other machines on the tailnet can `tailscale ssh` here (as the tailnet's SSH policy allows)"}
}
