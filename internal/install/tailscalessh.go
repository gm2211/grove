package install

import (
	"context"
	"encoding/json"
	"strings"
)

// tailscaleSSHFix is what an operator runs to let other machines on the tailnet reach this Mac
// with `tailscale ssh`, which is how a Mac without Remote Login can still be repaired remotely.
const tailscaleSSHFix = "sudo tailscale set --ssh"

// tailscaleSSHAppFix is the one action for a Mac on Tailscale's macOS app, which cannot run the
// Tailscale SSH server: run the open-source tailscaled from Homebrew instead, with SSH on.
const tailscaleSSHAppFix = "quit and remove the Tailscale app, then `brew install tailscale && sudo brew services start tailscale && sudo tailscale up --ssh` (Tailscale's macOS app can't run the Tailscale SSH server)"

// checkTailscaleSSH says whether this Mac accepts `tailscale ssh`. It never fails the doctor and
// never turns SSH on by itself: opening a remote shell is the operator's choice. It only warns,
// naming the one action, so a Mac with no Remote Login doesn't end up reachable by nobody.
func checkTailscaleSSH(ctx context.Context, r Runner, opts Options) CheckResult {
	const name = "tailscale-ssh"
	bin, err := FindTailscale(opts.lookPath(), opts.exists())
	if err != nil {
		return CheckResult{Name: name, OK: true, Warn: true, Detail: "no Tailscale CLI, so `tailscale ssh` can't reach this Mac. To allow it: " + tailscaleSSHAppFix}
	}
	return tailscaleSSHResult(bin, func() (string, error) {
		out, _, err := r.Run(ctx, bin, "debug", "prefs")
		return out, err
	})
}

func tailscaleSSHResult(bin string, prefs func() (string, error)) CheckResult {
	res := tailscaleSSHState(bin, prefs)
	if res.Warn && res.Remediation != "" {
		// doctor shows Remediation only for a failure; a warning carries its action itself.
		res.Detail += ". To allow it: " + res.Remediation
	}
	return res
}

func tailscaleSSHState(bin string, prefs func() (string, error)) CheckResult {
	const name = "tailscale-ssh"
	if bin == tailscaleStandaloneBinary || strings.HasPrefix(bin, "/Applications/") {
		return CheckResult{Name: name, OK: true, Warn: true,
			Detail:      "this Mac runs Tailscale's macOS app, which can't accept `tailscale ssh`; with Remote Login off, nothing can reach it remotely",
			Remediation: tailscaleSSHAppFix}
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
		return CheckResult{Name: name, OK: true, Warn: true, Detail: "Tailscale SSH is off, so `tailscale ssh` can't reach this Mac", Remediation: tailscaleSSHFix}
	}
	return CheckResult{Name: name, OK: true, Detail: "on: other machines on the tailnet can `tailscale ssh` here (as the tailnet's SSH policy allows)"}
}
