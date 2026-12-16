package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/gm2211/grove/internal/cloudnode"
	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/tui"
)

// `grove cloud`: the control plane's side of cloud nodes (docs/CLOUD.md). It runs on the control
// plane, as the account that runs grove serve, and edits cloud-nodes.json beside devices.json;
// grove serve picks a change up on its next tick (within 30 seconds).

var (
	cloudAddPool    string
	cloudAddAddress string
	cloudAddHostKey string
)

func init() {
	cmd := &cobra.Command{
		Use:   "cloud",
		Short: "Add rented Linux machines as cloud nodes: they run a cloud pool's jobs and never join your tailnet.",
		Long: `A cloud node runs a cloud pool's jobs while grove trusts it with nothing: the control plane
connects out to it over SSH, so nothing on the internet can reach your machines, and a cloud pool's
jobs get no secrets, no credentials and no private-repo token. See docs/CLOUD.md.

  1. grove cloud key                       (here: prints this control plane's public key)
  2. grove cloud-node setup --authorized-key '<key>'   (on the rented machine, as root)
  3. grove cloud add <name> --pool <cloud pool> --address <host> --host-key SHA256:...`,
	}
	key := &cobra.Command{
		Use:   "key",
		Short: "Print the public key cloud nodes let in (made on first use).",
		Args:  cobra.NoArgs,
		RunE:  runCloudKey,
	}
	add := &cobra.Command{
		Use:   "add <name>",
		Short: "Add a cloud node (or bring one back after an emergency cutoff).",
		Args:  cobra.ExactArgs(1),
		RunE:  runCloudAdd,
	}
	add.Flags().StringVar(&cloudAddPool, "pool", "", "the fleet.yaml cloud pool (cloud: {}) it runs jobs for")
	add.Flags().StringVar(&cloudAddAddress, "address", "", "its SSH address, host or host:port")
	add.Flags().StringVar(&cloudAddHostKey, "host-key", "", "its SSH host key's fingerprint, SHA256:..., as `grove cloud-node setup` printed it on the node")
	for _, f := range []string{"pool", "address", "host-key"} {
		_ = add.MarkFlagRequired(f)
	}
	list := &cobra.Command{
		Use:   "list",
		Short: "List cloud nodes and their tunnels.",
		Args:  cobra.NoArgs,
		RunE:  runCloudList,
	}
	remove := &cobra.Command{
		Use:   "remove <name>",
		Short: "Remove a cloud node: its tunnel closes and its Nomad node is drained.",
		Args:  cobra.ExactArgs(1),
		RunE:  runCloudRemove,
	}
	cmd.AddCommand(key, add, list, remove)
	Root.AddCommand(cmd)
}

func cloudStore() (*cloudnode.Store, string, error) {
	path, err := config.DefaultPath()
	if err != nil {
		return nil, "", err
	}
	store, status := cloudNodePaths(path)
	return cloudnode.NewStore(store), status, nil
}

func runCloudKey(cmd *cobra.Command, _ []string) error {
	dir, err := config.CredentialsDir()
	if err != nil {
		return err
	}
	signer, err := cloudnode.LoadOrCreateKey(filepath.Join(dir, cloudnode.KeyFileName))
	if err != nil {
		return err
	}
	line := cloudnode.AuthorizedKeyLine(signer)
	out := cmd.OutOrStdout()
	fmt.Fprintln(out, line)
	fmt.Fprintf(cmd.ErrOrStderr(), "\nOn the cloud node, as root, with grove installed at /usr/local/bin/grove:\n  grove cloud-node setup --authorized-key '%s'\n", line)
	return nil
}

func runCloudAdd(cmd *cobra.Command, args []string) error {
	cfg, _, err := config.Load()
	if err != nil {
		return err
	}
	if cfg.Fleet == "" {
		return errors.New("this control plane has no fleet.yaml (config.yaml fleet:); a cloud node joins a cloud pool there")
	}
	spec, err := fleet.Load(cfg.Fleet)
	if err != nil {
		return err
	}
	isCloud := false
	for _, p := range spec.Pools {
		if p.Name == cloudAddPool {
			if !p.CloudNodes() {
				return fmt.Errorf("pool %q is not a cloud pool: a cloud node joins only a pool with `cloud: {}` (docs/CLOUD.md)", cloudAddPool)
			}
			isCloud = true
		}
	}
	if !isCloud {
		return fmt.Errorf("fleet.yaml has no pool %q", cloudAddPool)
	}
	addr, err := cloudnode.SplitAddress(cloudAddAddress)
	if err != nil {
		return err
	}
	key, err := cloudnode.FetchHostKey(cmd.Context(), addr, cloudAddHostKey, nil)
	if err != nil {
		return err
	}
	store, _, err := cloudStore()
	if err != nil {
		return err
	}
	n := cloudnode.Node{Name: args[0], Pool: cloudAddPool, Address: addr, HostKey: cloudnode.AuthorizedHostKey(key), AddedAt: time.Now().UTC()}
	if err := store.Put(n); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Added %s (%s, host key %s) to pool %s. grove serve connects to it within 30 seconds; `grove cloud list` shows the tunnel.\n", n.Name, addr, cloudAddHostKey, n.Pool)
	return nil
}

func runCloudList(cmd *cobra.Command, _ []string) error {
	store, statusPath, err := cloudStore()
	if err != nil {
		return err
	}
	nodes, err := store.List()
	if err != nil {
		return err
	}
	status := map[string]cloudnode.Status{}
	if st, err := cloudnode.ReadStatus(statusPath); err == nil {
		for _, s := range st {
			status[s.Name] = s
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var rows [][]string
	for _, n := range nodes {
		st := status[n.Name]
		state := "waiting for grove serve"
		switch {
		case n.SeveredAt != nil:
			state = "severed (cutoff); `grove cloud add` brings it back"
		case st.Connected && st.Registered:
			state = "ready"
		case st.Connected:
			state = "connected, Nomad not registered yet"
		case st.Problem != "":
			state = "down: " + st.Problem
		}
		rows = append(rows, []string{n.Name, n.Pool, n.Address, state})
	}
	if len(rows) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "No cloud nodes. `grove cloud --help` shows how to add one.")
		return nil
	}
	return tui.For(cmd.OutOrStdout()).Table([]string{"NAME", "POOL", "ADDRESS", "STATE"}, rows, tui.TableOpts{StatusCols: []int{3}})
}

func runCloudRemove(cmd *cobra.Command, args []string) error {
	store, _, err := cloudStore()
	if err != nil {
		return err
	}
	ok, err := store.Remove(strings.TrimSpace(args[0]))
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("no cloud node %q", args[0])
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Removed %s: grove serve closes its tunnel and drains its Nomad node within a minute.\n", args[0])
	return nil
}
