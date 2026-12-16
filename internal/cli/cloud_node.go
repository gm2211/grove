package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/gpunode"
	"github.com/gm2211/grove/internal/install"
)

// `grove cloud-node`: the machine side of a cloud node (docs/CLOUD.md), run as root on a rented
// Linux machine. The control plane does the rest from home, over SSH it dials out (`grove cloud add`).

var cloudNodeAuthorizedKey string

// maxCloudIdentity bounds what `grove cloud-node apply` reads from its stdin.
const maxCloudIdentity = 64 << 10

func init() {
	cmd := &cobra.Command{
		Use:   "cloud-node",
		Short: "Run this rented Linux machine as a grove cloud node (it never joins your tailnet).",
		Long: `A cloud node runs a cloud pool's jobs while grove trusts it with nothing: no tailnet, no
secrets, no credentials, no private-repo token. The control plane connects out to it over SSH and
carries its Nomad client home inside that connection. See docs/CLOUD.md.`,
	}
	setup := &cobra.Command{
		Use:   "setup",
		Short: "Install everything (as root) and let the control plane's key in.",
		Args:  cobra.NoArgs,
		RunE:  runCloudNodeSetup,
	}
	setup.Flags().StringVar(&cloudNodeAuthorizedKey, "authorized-key", "", "the control plane's public key, as `grove cloud key` prints it")
	_ = setup.MarkFlagRequired("authorized-key")
	apply := &cobra.Command{
		Use:    "apply",
		Short:  "Write the Nomad identity the control plane sends on stdin (the control plane runs it).",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE:   runCloudNodeApply,
	}
	cmd.AddCommand(setup, apply)
	Root.AddCommand(cmd)
}

func runCloudNodeSetup(cmd *cobra.Command, _ []string) error {
	if os.Geteuid() != 0 {
		return errors.New("the cloud node install runs as root (it is a dedicated machine)")
	}
	grove, err := os.Executable()
	if err != nil {
		return err
	}
	if grove, err = filepath.EvalSymlinks(grove); err != nil {
		return err
	}
	if grove != "/usr/local/bin/grove" {
		return fmt.Errorf("run the grove at /usr/local/bin/grove (this is %s): sudo lets the control plane run that path only", grove)
	}
	if err := rootOnly(grove); err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	steps, err := install.BuildCloudNodePlan(install.ExecRunner{}, install.CloudNodeOptions{AuthorizedKey: cloudNodeAuthorizedKey})
	if err != nil {
		return err
	}
	if _, err := install.RunPlan(cmd.Context(), steps, install.PlanOptions{Yes: true, IsRoot: true, Out: out}); err != nil {
		return err
	}
	fmt.Fprintln(out, "\nThis node is ready. On the control plane, add it with its host key's fingerprint:")
	fps, _, _ := (install.ExecRunner{}).Run(cmd.Context(), "sh", "-c", "for f in /etc/ssh/ssh_host_ed25519_key.pub /etc/ssh/ssh_host_ecdsa_key.pub; do [ -f \"$f\" ] && ssh-keygen -lf \"$f\"; done")
	fp := ""
	for _, line := range strings.Split(fps, "\n") {
		if f := strings.Fields(line); len(f) >= 2 && strings.HasPrefix(f[1], "SHA256:") {
			fmt.Fprintln(out, "  host key:", f[1], strings.Join(f[2:], " "))
			if fp == "" {
				fp = f[1]
			}
		}
	}
	if fp == "" {
		fp = "SHA256:<this node's host key>"
	}
	fmt.Fprintf(out, "\n  grove cloud add <name> --pool <cloud pool> --address <this node's public address> --host-key %s\n", fp)
	return nil
}

// rootOnly refuses a grove binary someone other than root could rewrite: sudo runs it as root for
// the control plane's account.
func rootOnly(path string) error {
	for p := path; ; p = filepath.Dir(p) {
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if err := ownedByRootNotWritable(fi); err != nil {
			return fmt.Errorf("%s: %w; sudo runs %s as root, so only root may change it", p, err, path)
		}
		if p == "/" {
			return nil
		}
	}
}

func ownedByRootNotWritable(fi os.FileInfo) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("no owner")
	}
	if st.Uid != 0 {
		return fmt.Errorf("owned by uid %d", st.Uid)
	}
	perm := fi.Mode().Perm()
	if perm&0o002 != 0 || (perm&0o020 != 0 && st.Gid != 0) {
		return errors.New("writable by others")
	}
	return nil
}

func runCloudNodeApply(cmd *cobra.Command, _ []string) error {
	if os.Geteuid() != 0 {
		return errors.New("grove cloud-node apply runs as root (the control plane runs it through sudo)")
	}
	body, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), maxCloudIdentity+1))
	if err != nil {
		return err
	}
	if len(body) > maxCloudIdentity {
		return errors.New("the identity is too large")
	}
	var id fleet.NodeIdentity
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&id); err != nil {
		return fmt.Errorf("read the identity: %w", err)
	}
	aliases, err := cloudNodeAliases(id.Servers)
	if err != nil {
		return err
	}
	p := gpunode.Paths{}
	applied, err := gpunode.ApplyWith(p, &id, time.Now(), gpunode.RenderCloudStaticConfig(p))
	if err != nil {
		return err
	}
	r := install.ExecRunner{}
	for _, a := range aliases {
		// The control plane's sshd listener for Nomad RPC binds here, and the Nomad client dials it.
		if _, stderr, err := r.Run(cmd.Context(), "ip", "addr", "replace", a.String()+"/32", "dev", "lo"); err != nil {
			return fmt.Errorf("alias %s on lo: %v %s", a, err, strings.TrimSpace(stderr))
		}
	}
	if err := gpunode.Reload(cmd.Context(), r, applied); err != nil {
		return err
	}
	fmt.Fprintln(cmd.OutOrStdout(), "applied", id.String())
	return nil
}

// cloudNodeAliases is the address of every Nomad server the identity names, which the node puts on
// its loopback: plain unicast IPv4 only (gpunode.Validate checks the port).
func cloudNodeAliases(servers []string) ([]netip.Addr, error) {
	var out []netip.Addr
	for _, s := range servers {
		ap, err := netip.ParseAddrPort(s)
		if err != nil {
			return nil, fmt.Errorf("server %q: %w", s, err)
		}
		a := ap.Addr()
		if !a.Is4() || a.IsLoopback() || a.IsUnspecified() || a.IsMulticast() || a.IsLinkLocalUnicast() || a == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
			return nil, fmt.Errorf("server %q: not an IPv4 address a node may alias", s)
		}
		out = append(out, a)
	}
	return out, nil
}
