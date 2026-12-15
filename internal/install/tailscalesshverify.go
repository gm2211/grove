package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/gm2211/grove/internal/sshprobe"
)

// errTailscaleSSH is what VerifyTailscaleSSH returns for a Mac the control plane can't `tailscale
// ssh` to: the command exits non-zero, and the line it printed carries the action.
var errTailscaleSSH = errors.New("the control plane cannot `tailscale ssh` to this Mac (see above for the one action)")

// VerifyTailscaleSSH proves that the control plane can `tailscale ssh <account>@<this Mac>`: it asks
// the control plane through the broker's poll (spec S5: no new route) to try it, and prints one
// line with the outcome:
//
//	✓ the control plane can `tailscale ssh acct@mac`
//	! works after a person approves it (the tailnet's SSH policy is in check mode)
//	✗ it can't, followed by the one action that clears it
//
// A ✗ returns an error (the command exits non-zero); everything else returns nil. A Mac on
// Tailscale's macOS app, which can't run the SSH server at all, fails without asking. An older
// control plane that never answers only gets a warning. It never edits the tailnet's policy and
// never touches Nomad: callers run it after the Nomad checks, whatever those found.
func VerifyTailscaleSSH(ctx context.Context, opts Options, out io.Writer, wait JoinWait) error {
	if opts.goos() != "darwin" {
		return nil
	}
	w := wait.withDefaults(opts)
	mac := opts.hostname()
	if i := strings.IndexByte(mac, '.'); i > 0 {
		mac = mac[:i]
	}
	account := "<account>"
	if u, err := opts.workerUser(); err == nil {
		account = u
	}
	target := account + "@" + mac

	bin, err := FindTailscale(opts.lookPath(), opts.exists())
	if err == ErrAppStoreTailscale || (err == nil && isTailscaleApp(bin) && !(tailscaleSocketExists(opts) && bin != tailscaleStandaloneBinary)) {
		fmt.Fprintf(out, "✗ the control plane cannot `tailscale ssh %s`: Tailscale's macOS app can't run the SSH server\n", target)
		fmt.Fprintf(out, "  fix: %s\n", tailscaleSSHAppFix)
		return errTailscaleSSH
	}

	id, err := NewWorkerRequestID()
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Tailscale SSH: asking the control plane to try `tailscale ssh %s`\n", target)
	if err := WriteWorkerRequest(w.RequestPath, WorkerRequest{ID: id, SSH: true}); err != nil {
		fmt.Fprintf(out, "! cannot ask the control plane to try `tailscale ssh %s`: %v\n", target, err)
		return nil
	}
	start := w.Now()
	started := false
	for {
		if rep, ok := w.ReadReport(); ok && rep.SSH != nil && rep.SSH.ID == id {
			started = true
			if rep.SSH.Done {
				return printTailscaleSSH(out, *rep.SSH, account, mac)
			}
		}
		waited := w.Now().Sub(start)
		switch {
		case !started && waited >= w.SSHAnswerTimeout:
			_ = RemoveWorkerRequest(w.RequestPath)
			fmt.Fprintf(out, "! the control plane did not answer in %s, so `tailscale ssh %s` is not proven: its grove may be older than this one (update it), or the broker can't reach it\n", w.SSHAnswerTimeout, target)
			return nil
		case waited >= w.SSHTimeout:
			_ = RemoveWorkerRequest(w.RequestPath)
			fmt.Fprintf(out, "! the control plane did not finish trying `tailscale ssh %s` in %s\n", target, w.SSHTimeout)
			return nil
		}
		if err := w.Sleep(ctx, w.Poll); err != nil {
			return err
		}
	}
}

func printTailscaleSSH(out io.Writer, res sshprobe.Result, account, mac string) error {
	if res.Account != "" && sshprobe.ValidAccount(res.Account) {
		account = res.Account
	}
	target := account + "@" + mac
	detail := printableLine(res.Detail)
	switch res.Status {
	case sshprobe.StatusOK:
		fmt.Fprintf(out, "✓ the control plane can `tailscale ssh %s`\n", target)
		return nil
	case sshprobe.StatusCheck:
		fmt.Fprintf(out, "! `tailscale ssh %s` works after approval: the tailnet's SSH policy is in check mode, so a person approves each connection\n", target)
		return nil
	case sshprobe.StatusSelf:
		fmt.Fprintln(out, "- this Mac runs the control plane itself; there is no tailnet connection to prove")
		return nil
	case sshprobe.StatusPolicy, sshprobe.StatusNoAccount, sshprobe.StatusOff, sshprobe.StatusFailed:
		res.Account = account
		// The action is worked out here from the status, never taken from the control plane's text.
		fix := sshprobe.FixFor(res)
		fmt.Fprintf(out, "✗ the control plane cannot `tailscale ssh %s`: %s\n", target, detail)
		fmt.Fprintf(out, "  fix: %s\n", fix)
		return errTailscaleSSH
	}
	// unavailable, busy, or a status a newer control plane invented: not proven, not a failure.
	if detail == "" {
		detail = "the control plane gave no result"
	}
	fmt.Fprintf(out, "! `tailscale ssh %s` is not proven: %s\n", target, detail)
	return nil
}

// printableLine is s as one line of printable ASCII: the control plane's words, shown here.
func printableLine(s string) string {
	var b strings.Builder
	for _, r := range sshprobe.StripLinks(s) {
		if r < 0x20 || r > 0x7e {
			r = ' '
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}
