package install

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/sshprobe"
)

// checkWorkersSSH is the control plane's `workers-ssh` row: what `tailscale ssh` from here to each
// online worker last did, from the control plane's memory (GET /fleet, a worker's `ssh` line).
// A worker that never asked for the test has no result, which is not a failure: the row says
// "not checked yet". It fails only for a worker the control plane proved it can't reach.
func checkWorkersSSH(ctx context.Context, cfg *config.Config) CheckResult {
	const name = "workers-ssh"
	if cfg.Server.URL == "" {
		return CheckResult{Name: name, OK: true, Detail: "skipped: no grove server configured"}
	}
	checkCtx, cancel := context.WithTimeout(ctx, httpCheckTimeout)
	defer cancel()
	token, err := config.ResolveServerToken(checkCtx, cfg)
	if err != nil {
		return CheckResult{Name: name, OK: true, Detail: "skipped: " + err.Error()}
	}
	v, err := fetchFleetView(checkCtx, cfg.Server.URL, token)
	if err != nil {
		return CheckResult{Name: name, OK: true, Detail: "skipped: " + err.Error()}
	}
	return workersSSHResult(v)
}

// workersSSHResult summarises the latest known result per online worker.
func workersSSHResult(v *fleetView) CheckResult {
	const name = "workers-ssh"
	var ok, approval, notProven, notChecked []string
	var failed, fixes []string
	for _, w := range v.Workers {
		if !w.Online {
			continue
		}
		if w.SSH == nil {
			notChecked = append(notChecked, w.Name)
			continue
		}
		switch w.SSH.Status {
		case sshprobe.StatusOK, sshprobe.StatusSelf:
			ok = append(ok, w.Name)
		case sshprobe.StatusCheck:
			approval = append(approval, w.Name)
		case sshprobe.StatusPolicy, sshprobe.StatusNoAccount, sshprobe.StatusOff, sshprobe.StatusFailed:
			failed = append(failed, w.Name+" ("+w.SSH.Status+")")
			// Worked out here from the status, never the text the fleet carried.
			if fix := sshprobe.FixFor(sshprobe.Result{Status: w.SSH.Status, Account: w.SSH.Account}); fix != "" {
				fixes = append(fixes, w.Name+": "+fix)
			}
		default:
			notProven = append(notProven, w.Name)
		}
	}
	for _, l := range [][]string{ok, approval, notProven, notChecked, failed} {
		sort.Strings(l)
	}
	if len(failed) > 0 {
		return CheckResult{Name: name, OK: false, Person: true,
			Detail:      "the control plane cannot `tailscale ssh` to: " + strings.Join(failed, ", "),
			Remediation: strings.Join(fixes, "; ")}
	}
	var parts []string
	if len(ok) > 0 {
		parts = append(parts, fmt.Sprintf("`tailscale ssh` works to %s", strings.Join(ok, ", ")))
	}
	if len(approval) > 0 {
		parts = append(parts, fmt.Sprintf("works after a person approves it to %s", strings.Join(approval, ", ")))
	}
	if len(notProven) > 0 {
		parts = append(parts, fmt.Sprintf("could not be tested to %s", strings.Join(notProven, ", ")))
	}
	if len(notChecked) > 0 {
		parts = append(parts, fmt.Sprintf("not checked yet for %s (a worker's `grove worker verify` or `grove doctor --fix` checks it)", strings.Join(notChecked, ", ")))
	}
	if len(parts) == 0 {
		return CheckResult{Name: name, OK: true, Detail: "no online worker; not checked yet"}
	}
	return CheckResult{Name: name, OK: true, Warn: len(approval) > 0 || len(notProven) > 0, Detail: strings.Join(parts, "; ")}
}
