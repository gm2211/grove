package install

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/gm2211/grove/internal/config"
)

// ControlPlaneVerify is the waits of VerifyControlPlaneNomad and the checks it makes (nil ones
// use cfg), so tests can script them. The zero value with a Config is the real thing.
type ControlPlaneVerify struct {
	Config *config.Config

	Nomad, NomadToken, NomadTLS, Server, Sandbox, Joined func(ctx context.Context) CheckResult

	NomadWait   time.Duration // Nomad has a leader and answers (default 60s)
	ServerWait  time.Duration // grove-server's /healthz (default 60s)
	SandboxWait time.Duration // the sandbox host is a ready node, sealed pools only (default 90s)
	Poll        time.Duration // default 3s
	Now         func() time.Time
	Sleep       func(ctx context.Context, d time.Duration) error
}

// VerifyControlPlaneNomad waits, after a control-plane install, until Nomad has a leader and
// accepts grove's token, its TLS is in order, grove-server answers and (with sealed pools) the
// sandbox host is a ready node; then it prints where the VMs stand. Nothing here installs.
func VerifyControlPlaneNomad(ctx context.Context, cfg *config.Config, out io.Writer) error {
	return ControlPlaneVerify{Config: cfg}.Run(ctx, out)
}

// Run is VerifyControlPlaneNomad.
func (v ControlPlaneVerify) Run(ctx context.Context, out io.Writer) error {
	cfg := v.Config
	if cfg == nil {
		cfg = &config.Config{}
	}
	def := func(f *func(context.Context) CheckResult, g func(context.Context) CheckResult) {
		if *f == nil {
			*f = g
		}
	}
	def(&v.Nomad, func(ctx context.Context) CheckResult { return checkNomad(ctx, cfg.Nomad) })
	def(&v.NomadToken, func(ctx context.Context) CheckResult { return nomadTokenCheck(ctx, cfg) })
	def(&v.NomadTLS, func(context.Context) CheckResult { return checkNomadTLS(cfg.Nomad, time.Now()) })
	def(&v.Server, func(ctx context.Context) CheckResult {
		return checkHTTPEndpoint(ctx, "grove-server", cfg.Server.URL, "/api/v1/healthz", cfg.Server.Token)
	})
	def(&v.Sandbox, func(ctx context.Context) CheckResult { return checkSandboxHost(ctx, cfg) })
	def(&v.Joined, func(ctx context.Context) CheckResult { return checkVMsJoined(ctx, cfg) })
	w := JoinWait{Poll: v.Poll, Now: v.Now, Sleep: v.Sleep}.withDefaults(Options{})
	wait := func(d, def time.Duration, label string, check func(context.Context) CheckResult) error {
		if d <= 0 {
			d = def
		}
		fmt.Fprintf(out, "Waiting for %s\n", label)
		deadline := w.Now().Add(d)
		for {
			res := check(ctx)
			if res.OK {
				fmt.Fprintf(out, "  %s: %s\n", res.Name, res.Detail)
				return nil
			}
			if !w.Now().Before(deadline) {
				return fmt.Errorf("%s: %s (still failing after %s)%s", res.Name, res.Detail, d, remediation(res))
			}
			if err := w.Sleep(ctx, w.Poll); err != nil {
				return err
			}
		}
	}
	if err := wait(v.NomadWait, 60*time.Second, "Nomad to answer with a leader", v.Nomad); err != nil {
		return err
	}
	for _, c := range []func(context.Context) CheckResult{v.NomadToken, v.NomadTLS} {
		if res := c(ctx); !res.OK {
			return fmt.Errorf("%s: %s%s", res.Name, res.Detail, remediation(res))
		} else {
			fmt.Fprintf(out, "  %s: %s\n", res.Name, res.Detail)
		}
	}
	if err := wait(v.ServerWait, 60*time.Second, "grove-server to answer", v.Server); err != nil {
		return err
	}
	if err := wait(v.SandboxWait, 90*time.Second, "the sandbox host to be a ready Nomad node (sealed pools only)", v.Sandbox); err != nil {
		return err
	}
	res := v.Joined(ctx)
	fmt.Fprintf(out, "VMs: %s\n", res.Detail)
	return nil
}

func remediation(r CheckResult) string {
	if r.Remediation == "" {
		return ""
	}
	return ": " + r.Remediation
}

func nomadTokenCheck(ctx context.Context, cfg *config.Config) CheckResult {
	return checkNomadToken(ctx, cfg.Nomad)
}
