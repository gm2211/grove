package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/gm2211/grove/internal/apiclient"
	"github.com/gm2211/grove/internal/compute"
	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/gpunode"
	"github.com/gm2211/grove/internal/install"
	"github.com/gm2211/grove/internal/secfile"
	"github.com/gm2211/grove/internal/server"
)

// `grove gpu-node`: the machine side of a GPU node (docs/GPU.md "Windows and Linux GPU nodes"),
// run as root inside the "grove" WSL2 distro that scripts/install-windows.ps1 makes, or on a Linux
// machine with an NVIDIA card.

var (
	gpuNodeServer string
	gpuNodeName   string
	gpuNodeWait   time.Duration
)

func init() {
	cmd := &cobra.Command{
		Use:   "gpu-node",
		Short: "Run this Linux (or WSL2) machine's NVIDIA GPU as a grove GPU node.",
		Long: `A GPU node runs CUDA jobs on its own NVIDIA card: Docker with the NVIDIA runtime and a Nomad
client in the fleet's cuda pool, joined to the control plane by approval like a worker Mac.
On Windows, scripts/install-windows.ps1 does all of it in a WSL2 distro. See docs/GPU.md.`,
	}
	setup := &cobra.Command{
		Use:   "setup",
		Short: "Install everything (as root), then join the control plane and wait for approval.",
		Args:  cobra.NoArgs,
		RunE:  runGPUNodeSetup,
	}
	join := &cobra.Command{
		Use:   "join",
		Short: "Ask the control plane to approve this machine as a GPU node, and wait.",
		Args:  cobra.NoArgs,
		RunE:  runGPUNodeJoin,
	}
	for _, c := range []*cobra.Command{setup, join} {
		c.Flags().StringVar(&gpuNodeServer, "server", "", "the control plane's join URL, e.g. http://100.64.0.1:6130")
		c.Flags().StringVar(&gpuNodeName, "name", "", "this node's name (default: the host name)")
		c.Flags().DurationVar(&gpuNodeWait, "wait", 30*time.Minute, "how long to wait for approval")
	}
	run := &cobra.Command{
		Use:    "run",
		Short:  "The GPU node agent (systemd runs it).",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE:   runGPUNodeAgent,
	}
	status := &cobra.Command{
		Use:   "status",
		Short: "Show the GPU this node reports and where it stands.",
		Args:  cobra.NoArgs,
		RunE:  runGPUNodeStatus,
	}
	cmd.AddCommand(setup, join, run, status)
	Root.AddCommand(cmd)
}

// gpuNodeJoinCodePrefix starts the machine-readable line naming the join code.
const gpuNodeJoinCodePrefix = "grove-join-code: "

func gpuNodeExists(p string) bool { _, err := os.Stat(p); return err == nil }

func runGPUNodeSetup(cmd *cobra.Command, _ []string) error {
	if os.Geteuid() != 0 {
		return install.ErrNotRoot
	}
	grove, err := os.Executable()
	if err != nil {
		return err
	}
	if grove, err = filepath.EvalSymlinks(grove); err != nil {
		return err
	}
	if grove != "/usr/local/bin/grove" {
		return fmt.Errorf("run the grove at /usr/local/bin/grove (this is %s): the GPU node's systemd unit and self-update use that path", grove)
	}
	out := cmd.OutOrStdout()
	steps := install.BuildGPUNodePlan(install.ExecRunner{}, install.GPUNodeOptions{Grove: grove})
	if _, err := install.RunPlan(cmd.Context(), steps, install.PlanOptions{Yes: true, IsRoot: true, Out: out}); err != nil {
		return err
	}
	if tok, err := config.ResolveBrokerToken(cmd.Context()); err == nil && tok != "" && gpuNodeServer == "" {
		fmt.Fprintln(out, "This node has joined already; `grove gpu-node status` shows where it stands.")
		return nil
	}
	return runGPUNodeJoin(cmd, nil)
}

func runGPUNodeJoin(cmd *cobra.Command, _ []string) error {
	ctx := cmd.Context()
	out := cmd.OutOrStdout()
	base := strings.TrimRight(gpuNodeServer, "/")
	if base == "" {
		if cfg, _, err := config.Load(); err == nil {
			base = strings.TrimRight(cfg.Server.URL, "/")
		}
	}
	if base == "" {
		return errors.New("no control plane: pass --server (the install script finds it on your tailnet)")
	}
	name := gpuNodeName
	if name == "" {
		h, err := os.Hostname()
		if err != nil {
			return err
		}
		name = strings.ToLower(strings.SplitN(h, ".", 2)[0])
	}
	source, err := localAddrToward(ctx, base)
	if err != nil {
		return fmt.Errorf("reach %s: %w", base, err)
	}
	body, _ := json.Marshal(map[string]any{"name": name, "tailnetIp": source, "gpuNode": true})
	var start struct {
		joinStart
		GPUNode bool `json:"gpuNode"`
	}
	if err := joinCall(ctx, http.MethodPost, base+"/api/v1/join/requests", nil, body, http.StatusCreated, &start); err != nil {
		return fmt.Errorf("ask to join: %w", err)
	}
	if !start.GPUNode {
		return errors.New("the control plane's grove predates GPU nodes; it updates itself within the hour, then run this again")
	}
	fmt.Fprintf(out, "\nApprove %q on the grove Map (Pending joins), code %s.\nWaiting up to %s...\n", name, start.Code, gpuNodeWait)
	// The line `grove setup --remote` reads to approve the request itself.
	fmt.Fprintf(out, "%s%s\n", gpuNodeJoinCodePrefix, start.Code)

	secret := map[string]string{"X-Grove-Join-Secret": start.Secret}
	poll := base + "/api/v1/join/requests/" + url.PathEscape(start.ID)
	deadline := time.Now().Add(gpuNodeWait)
	var result struct {
		Status      string `json:"status"`
		BrokerToken string `json:"brokerToken"`
	}
	for {
		code, err := joinPoll(ctx, poll, secret, &result)
		if err != nil {
			return err
		}
		if code == http.StatusOK && result.BrokerToken != "" {
			break
		}
		if time.Now().After(deadline) {
			return errors.New("not approved in time; run this again for a new code")
		}
		if sleepCtx(ctx, 3*time.Second) != nil {
			return ctx.Err()
		}
	}
	dir, err := config.CredentialsDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := secfile.WriteCredential(filepath.Join(dir, config.BrokerCredentialFile), result.BrokerToken); err != nil {
		return fmt.Errorf("store this node's credential: %w", err)
	}
	secret["X-Grove-Join-Phase"] = "verify"
	_ = joinCall(ctx, http.MethodGet, poll, secret, nil, http.StatusOK, nil)

	path, err := config.DefaultPath()
	if err != nil {
		return err
	}
	cfg, err := config.LoadFrom(path)
	if err != nil {
		cfg = &config.Config{}
	}
	cfg.Server.URL = base
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := config.Save(path, cfg); err != nil {
		return err
	}
	if _, _, err := (install.ExecRunner{}).Run(ctx, "systemctl", "restart", "grove-gpu-node.service"); err != nil {
		fmt.Fprintln(out, "Approved. Start the agent with `systemctl restart grove-gpu-node`.")
		return nil
	}
	fmt.Fprintf(out, "Approved: %s is a GPU node. It reports its GPU and joins Nomad within a minute (`grove compute` on any machine shows it).\n", name)
	return nil
}

// joinPoll GETs a join request; 200 decodes into out, 202 means still pending.
func joinPoll(ctx context.Context, target string, headers map[string]string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := joinHTTPClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusAccepted:
		return resp.StatusCode, nil
	case http.StatusOK:
		return resp.StatusCode, json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(out)
	case http.StatusForbidden:
		return resp.StatusCode, errors.New(joinDeniedMessage)
	default:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return resp.StatusCode, fmt.Errorf("join: %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
}

func gpuNodeClient(ctx context.Context) (*apiclient.Client, error) {
	cfg, _, err := config.Load()
	if err != nil {
		return nil, fmt.Errorf("this machine has not joined yet (`grove gpu-node setup`): %w", err)
	}
	tok, err := config.ResolveBrokerToken(ctx)
	if err != nil {
		return nil, err
	}
	return apiclient.New(cfg.Server.URL, tok), nil
}

// ensureHome sets $HOME to the running user's home directory when it is unset. systemd starts a
// unit with no $HOME unless the unit sets one, and without it config.Load (os.UserConfigDir) fails,
// so a GPU node installed with the older unit never found its own config: it logged "has not
// joined yet" every 30 seconds, never collected its Nomad identity, and its Nomad client never
// started. Fixing it here also repairs those nodes once they self-update.
func ensureHome() {
	if os.Getenv("HOME") != "" {
		return
	}
	if u, err := user.Current(); err == nil && u.HomeDir != "" {
		_ = os.Setenv("HOME", u.HomeDir)
	}
}

func runGPUNodeAgent(cmd *cobra.Command, _ []string) error {
	ensureHome()
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	runner := install.ExecRunner{}
	selfUpdate := newSelfUpdateState()
	selfUpdate.Turn(server.GroveHold) // until the control plane has answered
	// Restarting this agent never touches Nomad (its own service), so a job never depends on it.
	go runAutoUpdate(ctx, "gpu-node", func(context.Context) bool { return true }, restartSelf, selfUpdate, false, nil)
	for ctx.Err() == nil {
		client, err := gpuNodeClient(ctx)
		if err != nil {
			fmt.Fprintln(cmd.ErrOrStderr(), "gpu-node:", err)
			if sleepCtx(ctx, 30*time.Second) != nil {
				return nil
			}
			continue
		}
		a := &gpunode.Agent{
			Poll:   client,
			Run:    runner,
			Detect: func(ctx context.Context) ([]compute.GPU, error) { return gpunode.Detect(ctx, runner, gpuNodeExists) },
			Report: selfUpdate.Report,
			Update: selfUpdate.Request,
			Turn:   selfUpdate.Turn,
		}
		a.RunLoop(ctx)
	}
	return nil
}

func runGPUNodeStatus(cmd *cobra.Command, _ []string) error {
	ctx := cmd.Context()
	out := cmd.OutOrStdout()
	gpus, detectErr := gpunode.Detect(ctx, install.ExecRunner{}, gpuNodeExists)
	if detectErr != nil {
		fmt.Fprintln(out, "GPU:        none:", detectErr)
	}
	for _, g := range gpus {
		fmt.Fprintf(out, "GPU:        %s, %s, compute %s, x%d\n", g.Model, compute.GiB(g.MemoryMiB), g.ComputeCapability, g.Count)
	}
	if end := gpunode.CertNotAfter(gpunode.Paths{}); !end.IsZero() {
		fmt.Fprintf(out, "Nomad cert: until %s\n", end.Local().Format(time.RFC1123))
	} else {
		fmt.Fprintln(out, "Nomad cert: none yet")
	}
	client, err := gpuNodeClient(ctx)
	if err != nil {
		fmt.Fprintln(out, "Joined:     no:", err)
		return nil
	}
	resp, err := client.GPUNodePoll(ctx, gpus, nil, false)
	if err != nil {
		return err
	}
	if st := resp.GPUNode; st != nil {
		fmt.Fprintf(out, "Pool:       %s\nRegistered: %v\n", st.Pool, st.Registered)
		if st.Error != "" {
			fmt.Fprintln(out, "Problem:   ", st.Error)
		}
	}
	return nil
}
