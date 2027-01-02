package cli

import (
	"context"
	"fmt"
	"github.com/gm2211/grove/internal/tui"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/gm2211/grove/internal/apiclient"
	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/nomad"
	"github.com/gm2211/grove/internal/pki"
	"github.com/gm2211/grove/internal/wire"
	"github.com/spf13/cobra"
)

func init() {
	Root.AddCommand(fleetCmd)
	fleetCmd.AddCommand(fleetPlanCmd)
	fleetCmd.AddCommand(fleetApplyCmd)
	fleetCmd.AddCommand(fleetWatchCmd)
	fleetCmd.AddCommand(fleetStatusCmd)

	fleetWatchCmd.Flags().Duration("interval", 30*time.Second, "reconcile interval")
}

var fleetCmd = &cobra.Command{
	Use:   "fleet",
	Short: "Manage the desired-state fleet of worker VMs (fleet.yaml).",
}

var fleetPlanCmd = &cobra.Command{
	Use:   "plan",
	Short: "Show what would change to match fleet.yaml.",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, _, err := loadConfig()
		if err != nil {
			return err
		}

		r, err := newReconciler(cfg)
		if err != nil {
			return err
		}

		plan, err := r.Plan(cmd.Context())
		if err != nil {
			return err
		}

		printPlan(cmd.OutOrStdout(), plan)

		return nil
	},
}

var fleetApplyCmd = &cobra.Command{
	Use:   "apply",
	Short: "Reconcile Orchard to match fleet.yaml once.",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, _, err := loadConfig()
		if err != nil {
			return err
		}

		r, err := newReconciler(cfg)
		if err != nil {
			return err
		}

		ctx := cmd.Context()

		plan, err := r.Plan(ctx)
		if err != nil {
			return err
		}

		printPlan(cmd.OutOrStdout(), plan)

		if !plan.Empty() {
			if err := r.Apply(ctx, plan); err != nil {
				return err
			}
		}
		if err := r.SweepNodeTokens(ctx); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "warning: node token sweep: %v\n", err)
		}

		return plan.BlockedError()
	},
}

var fleetWatchCmd = &cobra.Command{
	Use:   "watch",
	Short: "Continuously reconcile Orchard to match fleet.yaml.",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, _, err := loadConfig()
		if err != nil {
			return err
		}

		r, err := newReconciler(cfg)
		if err != nil {
			return err
		}

		interval, err := cmd.Flags().GetDuration("interval")
		if err != nil {
			return err
		}

		r.Options.HoldWhenLoadUnknown = true
		r.Options.Replacements = &fleet.Replacements{}

		return r.Run(cmd.Context(), interval)
	},
}

var fleetStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show pool/worker/vm/status/age/ttl for the fleet.",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, _, err := loadConfig()
		if err != nil {
			return err
		}

		client, err := newOrchardClient(cfg)
		if err != nil {
			return err
		}

		vms, err := client.ListVMs(cmd.Context())
		if err != nil {
			return err
		}

		sort.Slice(vms, func(i, j int) bool { return vms[i].Name < vms[j].Name })

		var rows [][]string

		for _, vm := range vms {
			pool, worker := fleet.PoolAndHost(vm)

			age := "-"
			if !vm.CreatedAt.IsZero() {
				age = time.Since(vm.CreatedAt).Round(time.Second).String()
			}

			ttl := "-"
			if vm.TTL > 0 {
				ttl = vm.TTL.String()
			}

			rows = append(rows, []string{pool, worker, vm.Name, vm.Status, age, ttl})
		}

		if err := tui.For(cmd.OutOrStdout()).Table([]string{"POOL", "WORKER", "VM", "STATUS", "AGE", "TTL"}, rows, tui.TableOpts{StatusCols: []int{3}}); err != nil {
			return err
		}

		printReconcileStatus(cmd, cfg)

		return nil
	},
}

// printReconcileStatus prints one best-effort "last reconcile: …" line summarizing the running
// `grove serve`'s background fleet reconciler loop (see internal/cli/serve.go), fetched over the
// API. `fleet status` itself talks to Orchard directly and doesn't need a server to work at all,
// so a server that isn't configured or isn't reachable just means this line is skipped — never a
// hard failure of the command.
func printReconcileStatus(cmd *cobra.Command, cfg *config.Config) {
	if cfg.Server.URL == "" {
		return
	}

	token, err := config.ResolveServerToken(cmd.Context(), cfg)
	if err != nil {
		fmt.Fprintf(cmd.OutOrStdout(), "last reconcile: unavailable (%v)\n", err)
		return
	}
	client := apiclient.New(cfg.Server.URL, token)
	status, err := client.FleetReconcile(cmd.Context())
	if err != nil {
		fmt.Fprintf(cmd.OutOrStdout(), "last reconcile: unavailable (%v)\n", err)
		return
	}

	if !status.Enabled {
		fmt.Fprintln(cmd.OutOrStdout(), "last reconcile: fleet reconciler disabled on the server")
		return
	}

	if status.LastRunAt.IsZero() {
		fmt.Fprintln(cmd.OutOrStdout(), "last reconcile: not yet run")
		return
	}

	line := fmt.Sprintf("last reconcile: %s ago (every %s)", time.Since(status.LastRunAt).Round(time.Second), status.Interval)
	if status.LastError != "" {
		line += fmt.Sprintf(", last error: %s", status.LastError)
	} else if len(status.LastPlan.Creates) > 0 || len(status.LastPlan.Deletes) > 0 {
		line += fmt.Sprintf(", last plan: +%d/-%d", len(status.LastPlan.Creates), len(status.LastPlan.Deletes))
	}
	if n := len(status.LastPlan.Waiting); n > 0 {
		line += fmt.Sprintf(", %d VM(s) waiting for their job before they go", n)
	}
	fmt.Fprintln(cmd.OutOrStdout(), line)
}

func newReconciler(cfg *config.Config) (*fleet.Reconciler, error) {
	if cfg.Fleet == "" {
		return nil, fmt.Errorf("fleet is not configured; run `grove config set fleet <path/to/fleet.yaml>`")
	}

	spec, err := fleet.Load(cfg.Fleet)
	if err != nil {
		return nil, err
	}

	client, err := newOrchardClient(cfg)
	if err != nil {
		return nil, err
	}
	options, err := fleetOptions(cfg)
	if err != nil {
		return nil, err
	}

	// The drainer is the Nomad client, which can also say which VMs are busy.
	if loads, ok := options.NodeDrainer.(nomad.NodeLoads); ok {
		options.VMBusy = loads.VMLoads
	}

	return &fleet.Reconciler{
		Client:  client,
		Spec:    spec,
		Options: options,
	}, nil
}

// lookupNomadHost resolves the Nomad host for fleetOptions; tests replace it.
var lookupNomadHost = net.DefaultResolver.LookupIP

func fleetOptions(cfg *config.Config) (fleet.Options, error) {
	rpcAddress, err := fleet.NomadRPCAddressFromHTTPURL(cfg.Nomad.URL)
	if err != nil {
		return fleet.Options{}, err
	}
	// The guests resolve names through public resolvers only, so they get the address the
	// control plane resolves the Nomad host to (usually a tailnet name) instead of the name.
	rpcAddress, err = fleet.ResolveNomadRPCAddress(context.Background(), rpcAddress, lookupNomadHost)
	if err != nil {
		return fleet.Options{}, err
	}
	options := fleet.Options{NomadRPCAddress: rpcAddress}
	// A nomad.token means Nomad runs with ACLs on: each VM then needs its own node token to
	// drain itself on recycle, and its Nomad client should enforce ACLs too.
	if cfg.Nomad.URL != "" && cfg.Nomad.Token != "" {
		client, err := wire.NewNomadClient(cfg.Nomad)
		if err != nil {
			return fleet.Options{}, err
		}
		tokens, ok := nomad.AsNodeTokens(client)
		if !ok {
			return fleet.Options{}, fmt.Errorf("nomad client cannot mint node tokens")
		}
		options.NodeTokens = tokens
		// A VM's own token is read-only, so the control plane drains its node.
		options.NodeDrainer = client
		// The tripwire: before deleting a VM it took for idle, ask Nomad once more (fleet.RemoveVM).
		options.Allocs = fleet.NomadLiveAllocs(client)
		// Nomad over mutual TLS (config.yaml names a node certificate): every VM's startup script
		// gets the CA, and the reconciler enrols each VM once it is up, with a certificate of its
		// own signed by grove's CA and an introduction token bound to its name and pool, without
		// which the server's strict client introduction refuses to register it.
		if cfg.Nomad.NodeCert != "" {
			nodeTLS, ca, err := readNodeTLS(cfg.Nomad)
			if err != nil {
				return fleet.Options{}, err
			}
			intros, ok := nomad.AsNodeIntros(client)
			if !ok {
				return fleet.Options{}, fmt.Errorf("nomad client cannot mint introduction tokens")
			}
			nodes, ok := nomad.AsNodePurger(client)
			if !ok {
				return fleet.Options{}, fmt.Errorf("nomad client cannot list nodes")
			}
			pools, ok := nomad.AsNodePools(client)
			if !ok {
				return fleet.Options{}, fmt.Errorf("nomad client cannot create node pools")
			}
			options.NodeTLS = nodeTLS
			options.NodeCerts = ca
			options.NodeIntros = intros
			options.Nodes = nodes
			options.NodePools = pools
		}
	}
	return options, nil
}

// readNodeTLS loads the CA certificate VMs trust and the CA that signs their own certificates,
// from config.yaml's nomad.caCert and the key EnsureNomad keeps beside it.
func readNodeTLS(ep config.Endpoint) (*fleet.NodeTLS, *pki.CA, error) {
	if ep.CACert == "" {
		return nil, nil, fmt.Errorf("config.yaml nomad.caCert is not set; re-run `grove install --role control-plane`")
	}
	data, err := os.ReadFile(ep.CACert)
	if err != nil {
		return nil, nil, fmt.Errorf("read nomad.caCert: %w", err)
	}
	ca, err := pki.LoadCA(ep.CACert, pki.NomadFiles(filepath.Dir(ep.CACert)).CAKey)
	if err != nil {
		return nil, nil, fmt.Errorf("nomad.caCert: %w (VMs are enrolled by the control plane, which holds the CA key)", err)
	}
	return &fleet.NodeTLS{CA: string(data)}, ca, nil
}

func printPlan(w io.Writer, plan fleet.Plan) {
	for _, b := range plan.Blocked {
		fmt.Fprintf(w, "! blocked pool=%s: %s\n", b.Pool, b.Reason)
	}

	for _, f := range plan.Fallbacks {
		fmt.Fprintf(w, "! pool=%s runs on its last good image %s: %s can't be pulled (%s); next try %s\n",
			f.Pool, f.Running, f.Image, f.Reason, f.RetryAt.Local().Format("15:04"))
	}

	for _, m := range plan.ImageMissing {
		fmt.Fprintf(w, "! pool=%s stays off worker=%s: it can't get %s there (%s); next try %s\n",
			m.Pool, m.Worker, m.Image, m.Reason, m.RetryAt.Local().Format("15:04"))
	}

	if plan.Unchecked != "" {
		fmt.Fprintf(w, "! %s\n", plan.Unchecked)
	}

	for _, v := range plan.Waiting {
		fmt.Fprintf(w, "~ wait   %-30s pool=%s worker=%s (running a job; goes after it: %s)\n", v.Name, v.Pool, v.Worker, v.Reason)
	}

	for _, n := range plan.Resume {
		fmt.Fprintf(w, "~ resume %-30s (wanted as it is again; takes jobs again)\n", n.Name)
	}

	if plan.Empty() {
		if len(plan.Blocked) == 0 && len(plan.Waiting) == 0 {
			fmt.Fprintln(w, "up to date")
		}
		return
	}

	for _, d := range plan.Deletes {
		fmt.Fprintf(w, "- delete %-30s pool=%s worker=%s (%s)\n", d.Name, d.Pool, d.Worker, d.Reason)
	}

	for _, c := range plan.Creates {
		if c.Reason != "" {
			fmt.Fprintf(w, "+ create %-30s pool=%s worker=%s (%s)\n", c.Spec.Name, c.Pool, c.Worker, c.Reason)
			continue
		}
		fmt.Fprintf(w, "+ create %-30s pool=%s worker=%s\n", c.Spec.Name, c.Pool, c.Worker)
	}
}
