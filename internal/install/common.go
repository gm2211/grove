package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
)

// BuildPlan assembles the ordered step list for opts.Role. It fails fast (before returning any
// steps) if only the Mac App Store build of Tailscale is present, since nothing else in the plan
// can succeed without a tailnet identity that comes up unattended.
func BuildPlan(r Runner, opts Options, out io.Writer) ([]Step, error) {
	if opts.goos() == "darwin" {
		if _, err := FindTailscale(opts.lookPath(), opts.exists()); errors.Is(err, ErrAppStoreTailscale) {
			return nil, err
		}
	}

	if opts.Role == RoleWorker {
		resolved, err := resolveWorkerIdentity(opts, out)
		if err != nil {
			return nil, err
		}
		opts = resolved
	}

	steps := buildCommonSteps(r, opts, out)

	switch opts.Role {
	case RoleWorker:
		if _, err := opts.workerUser(); err != nil {
			return nil, err
		}
		if opts.Controller == "" {
			opts.Controller = installedWorkerController(opts)
		}
		if opts.Controller == "" {
			if owner := OtherUsersWorker(opts); owner != "" {
				return nil, fmt.Errorf("this Mac's worker runs as %s, not this account: `grove doctor --fix` (or `grove setup`) from this admin account checks and repairs it as %s; `grove setup --rejoin` would set up a second worker here instead", owner, owner)
			}
			return nil, errors.New("this Mac has no worker installed yet, so it needs --controller and --token; `grove setup` supplies both when it joins")
		}
		if opts.ServerURL == "" {
			// An unattended re-install passes no --server; rendering without the installed one
			// would change the wrapper and the broker's job, and restart the worker.
			opts.ServerURL = installedServerURL(opts)
		}
		if opts.GroveBin == "" && os.Getenv(UnattendedEnv) != "" {
			// Likewise the grove the daemons run: looked up afresh, it can be another one.
			opts.GroveBin = installedGroveBin(opts)
		}
		var cfgErr error
		if opts, cfgErr = applyRootlessConfig(opts); cfgErr != nil {
			return nil, cfgErr
		}
		steps = append(steps, buildWorkerSteps(r, opts, out)...)
	case RoleControlPlane:
		steps = append(steps, buildControlPlaneSteps(r, opts, out)...)
	case RoleClient:
		steps = append(steps, buildClientSteps(r, opts, out)...)
	default:
		return nil, fmt.Errorf("unknown role %q: want %q, %q or %q", opts.Role, RoleWorker, RoleControlPlane, RoleClient)
	}
	return steps, nil
}

// buildCommonSteps are the checks every role needs regardless of what it runs.
func buildCommonSteps(r Runner, opts Options, out io.Writer) []Step {
	lookPath := opts.lookPath()
	exists := opts.exists()
	return []Step{
		{
			Name:        "tailscale",
			Description: "Verify Tailscale (standalone variant) is installed and the tailnet is up. If not, run `tailscale up` interactively — grove can't authenticate a tailnet for you.",
			Check: func(ctx context.Context) (bool, error) {
				bin, err := FindTailscale(lookPath, exists)
				if err != nil {
					return false, err
				}
				st, err := GetTailscaleStatus(ctx, r, bin)
				if err != nil {
					return false, err
				}
				if st.BackendState != "Running" {
					return false, nil
				}
				fmt.Fprintf(out, "        tailnet IP: %s   MagicDNS: %s\n", st.TailnetIP(), st.Self.DNSName)
				return true, nil
			},
			Apply: func(ctx context.Context) error {
				return errors.New("tailscale is installed but not up; run `tailscale up` (needs interactive auth) then re-run grove install")
			},
		},
	}
}
