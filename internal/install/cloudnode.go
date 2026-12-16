package install

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/gm2211/grove/internal/gpunode"
)

// A cloud node (docs/CLOUD.md) is a rented Linux machine that runs a cloud pool's jobs while grove
// trusts it with nothing. It never joins the tailnet and never opens a connection toward the
// operator's machines: the control plane dials it over SSH, as the grove account this plan makes,
// pushes its Nomad identity on that session's stdin (to `grove cloud-node apply`, the only command
// the account's key may run) and asks its sshd to listen on the control plane's Nomad RPC address,
// an alias on the node's loopback, so the node's Nomad client is carried home inside the tunnel.
//
// Keep it that way: the account has no password, no shell of its own, no TTY and no forwarding but
// remote forwards of port 4647; its authorized_keys and home are root's, so it can change neither;
// sudo lets it run exactly `/usr/local/bin/grove cloud-node apply`; and job containers sit behind
// the same egress fence as a Linux VM's (no private, CGNAT or link-local address, so not the cloud's
// metadata service, and nothing on the host, the loopback alias included).

const (
	// CloudNodeUser is cloudnode.User: the account the control plane logs in as.
	CloudNodeUser = "grove"
	// CloudNodeHome is the account's home: root-owned, so its authorized_keys is root's to write.
	CloudNodeHome = "/var/lib/grove-cloud"
	// CloudNodeApplyCommand is the one command the control plane's key may run (cloudnode.ApplyCommand).
	CloudNodeApplyCommand = "sudo -n /usr/local/bin/grove cloud-node apply"
	cloudNodeSSHDropIn    = "/etc/ssh/sshd_config.d/grove-cloud.conf"
	cloudNodeSudoers      = "/etc/sudoers.d/grove-cloud"
)

// CloudNodeOptions configures BuildCloudNodePlan.
type CloudNodeOptions struct {
	// AuthorizedKey is the control plane's public key (`grove cloud key` prints it).
	AuthorizedKey string
	// Paths prefixes every file the plan writes (tests); the zero value is the real machine.
	Paths gpunode.Paths
	// Install carries GOOS/GOARCH/Home for the pinned downloads.
	Install Options
}

func (o CloudNodeOptions) at(p string) string { return filepath.Join(o.Paths.Root, p) }

// CloudNodeAuthorizedKeys is the grove account's authorized_keys: the control plane's key, forced
// to run `grove cloud-node apply`, with no PTY, agent or X11 forwarding, and only remote forwards
// of port 4647. The key is re-marshalled, so nothing but the key itself comes from the operator's
// text.
func CloudNodeAuthorizedKeys(key string) (string, error) {
	pub, _, opts, _, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(key)))
	if err != nil {
		return "", fmt.Errorf("the control plane's key (from `grove cloud key`): %w", err)
	}
	if len(opts) > 0 {
		return "", fmt.Errorf("pass the key alone, without authorized_keys options")
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
	return fmt.Sprintf("# Written by grove cloud-node setup; do not edit.\nrestrict,port-forwarding,permitlisten=\"*:4647\",command=%q %s grove-control-plane\n", CloudNodeApplyCommand, line), nil
}

// cloudNodeSSHConfig narrows the grove account in sshd: key only, no TTY, remote forwarding only,
// bound to the address the control plane asks for (its Nomad RPC address, aliased on lo).
const cloudNodeSSHConfig = `# Written by grove cloud-node setup; do not edit.
Match User ` + CloudNodeUser + `
    AuthenticationMethods publickey
    PasswordAuthentication no
    KbdInteractiveAuthentication no
    PermitTTY no
    X11Forwarding no
    AllowAgentForwarding no
    AllowStreamLocalForwarding no
    PermitTunnel no
    AllowTcpForwarding remote
    GatewayPorts clientspecified
    PermitUserRC no
`

const cloudNodeSudoersText = `# Written by grove cloud-node setup; do not edit.
Defaults:` + CloudNodeUser + ` !requiretty
` + CloudNodeUser + ` ALL=(root) NOPASSWD: /usr/local/bin/grove cloud-node apply
`

// CloudNodeNomadUnit is GPUNodeNomadUnit for a cloud node.
func CloudNodeNomadUnit(p gpunode.Paths) string {
	return strings.NewReplacer(
		"grove gpu-node install", "grove cloud-node setup",
		"Nomad client (grove GPU node)", "Nomad client (grove cloud node)",
	).Replace(GPUNodeNomadUnit(p))
}

// BuildCloudNodePlan is the cloud node's install, in order. It runs as root on the node itself.
func BuildCloudNodePlan(r Runner, o CloudNodeOptions) ([]Step, error) {
	keys, err := CloudNodeAuthorizedKeys(o.AuthorizedKey)
	if err != nil {
		return nil, err
	}
	pkgInstalled := func(pkg string) func(ctx context.Context) (bool, error) {
		return func(ctx context.Context) (bool, error) {
			out, _, err := r.Run(ctx, "dpkg-query", "-W", "-f=${Status}", pkg)
			return err == nil && strings.Contains(out, "install ok installed"), nil
		}
	}
	fileIs := func(path, want string) func(context.Context) (bool, error) {
		return func(context.Context) (bool, error) {
			b, err := os.ReadFile(o.at(path))
			return err == nil && string(b) == want, nil
		}
	}
	writeAt := func(path, content string, mode os.FileMode) error {
		full := o.at(path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		tmp := full + ".grove-new"
		_ = os.Remove(tmp)
		if err := os.WriteFile(tmp, []byte(content), mode); err != nil {
			return err
		}
		if err := os.Chmod(tmp, mode); err != nil {
			return err
		}
		return os.Rename(tmp, full)
	}
	// The fence and Nomad are the GPU node's, step for step.
	gpu := BuildGPUNodePlan(r, GPUNodeOptions{Grove: "/usr/local/bin/grove", Paths: o.Paths, Install: o.Install})
	pick := func(name string) Step {
		for _, s := range gpu {
			if s.Name == name {
				return s
			}
		}
		panic("no GPU node step " + name)
	}
	static := gpunode.RenderCloudStaticConfig(gpunode.Paths{})
	nomadUnit := CloudNodeNomadUnit(gpunode.Paths{})
	sshDir := CloudNodeHome + "/.ssh"
	authKeys := sshDir + "/authorized_keys"

	return []Step{
		{
			Name:        "apt:base",
			Description: "Install Docker (docker.io), OpenSSH and the tools the install uses from the distribution's archive.",
			Check:       pkgInstalled("docker.io"),
			Apply: func(ctx context.Context) error {
				if _, stderr, err := r.Run(ctx, "apt-get", "update", "-q"); err != nil {
					return fmt.Errorf("apt-get update: %v %s", err, strings.TrimSpace(stderr))
				}
				if _, stderr, err := r.Run(ctx, "apt-get", "install", "-y", "-q", "--no-install-recommends",
					"docker.io", "openssh-server", "sudo", "iproute2", "ca-certificates", "curl", "unzip", "iptables"); err != nil {
					return fmt.Errorf("apt-get install: %v %s", err, strings.TrimSpace(stderr))
				}
				return nil
			},
		},
		{
			Name:        "user:" + CloudNodeUser,
			Description: "Create the " + CloudNodeUser + " account the control plane logs in as: no password (it signs in with the control plane's key only), a root-owned home.",
			Check: func(ctx context.Context) (bool, error) {
				_, _, err := r.Run(ctx, "id", "-u", CloudNodeUser)
				return err == nil, nil
			},
			Apply: func(ctx context.Context) error {
				if _, stderr, err := r.Run(ctx, "useradd", "--system", "--no-create-home", "--home-dir", CloudNodeHome, "--shell", "/bin/sh", CloudNodeUser); err != nil {
					return fmt.Errorf("useradd: %v %s", err, strings.TrimSpace(stderr))
				}
				// "*" is no password at all, not a locked account: sshd refuses a locked ("!")
				// account's key without PAM.
				if _, stderr, err := r.Run(ctx, "usermod", "-p", "*", CloudNodeUser); err != nil {
					return fmt.Errorf("usermod: %v %s", err, strings.TrimSpace(stderr))
				}
				return nil
			},
		},
		{
			Name:        "authorized-keys",
			Description: "Let the control plane's key, and only it, sign in as " + CloudNodeUser + ", forced to run `grove cloud-node apply` (root-owned, so the account can't change it).",
			Check:       fileIs(authKeys, keys),
			Apply: func(context.Context) error {
				for _, d := range []string{CloudNodeHome, sshDir} {
					if err := os.MkdirAll(o.at(d), 0o755); err != nil {
						return err
					}
					if err := os.Chmod(o.at(d), 0o755); err != nil {
						return err
					}
					if fi, err := os.Lstat(o.at(d)); err != nil || !fi.IsDir() {
						return fmt.Errorf("%s is not a directory", d)
					}
				}
				return writeAt(authKeys, keys, 0o644)
			},
		},
		{
			Name:        "sshd",
			Description: "Narrow the " + CloudNodeUser + " account in sshd (key only, no TTY, remote forwarding only) and reload it.",
			Check:       fileIs(cloudNodeSSHDropIn, cloudNodeSSHConfig),
			Apply: func(ctx context.Context) error {
				main, err := os.ReadFile(o.at("/etc/ssh/sshd_config"))
				if err != nil {
					return err
				}
				if !strings.Contains(string(main), "sshd_config.d/*.conf") {
					return fmt.Errorf("/etc/ssh/sshd_config doesn't include sshd_config.d/*.conf; add `Include /etc/ssh/sshd_config.d/*.conf` at its top and run this again")
				}
				if err := writeAt(cloudNodeSSHDropIn, cloudNodeSSHConfig, 0o644); err != nil {
					return err
				}
				if _, stderr, err := r.Run(ctx, "/usr/sbin/sshd", "-t"); err != nil {
					_ = os.Remove(o.at(cloudNodeSSHDropIn))
					return fmt.Errorf("sshd refused the config: %v %s", err, strings.TrimSpace(stderr))
				}
				if _, _, err := r.Run(ctx, "systemctl", "reload", "ssh"); err != nil {
					if _, stderr, err := r.Run(ctx, "systemctl", "reload", "sshd"); err != nil {
						return fmt.Errorf("reload sshd: %v %s", err, strings.TrimSpace(stderr))
					}
				}
				return nil
			},
		},
		{
			Name:        "sudoers",
			Description: "Let " + CloudNodeUser + " run exactly `/usr/local/bin/grove cloud-node apply` as root, and nothing else.",
			Check:       fileIs(cloudNodeSudoers, cloudNodeSudoersText),
			Apply: func(ctx context.Context) error {
				tmp := o.at(cloudNodeSudoers) + ".grove-check"
				if err := os.MkdirAll(filepath.Dir(tmp), 0o755); err != nil {
					return err
				}
				if err := os.WriteFile(tmp, []byte(cloudNodeSudoersText), 0o440); err != nil {
					return err
				}
				defer os.Remove(tmp)
				if _, stderr, err := r.Run(ctx, "visudo", "-cf", tmp); err != nil {
					return fmt.Errorf("visudo refused the sudoers file: %v %s", err, strings.TrimSpace(stderr))
				}
				return writeAt(cloudNodeSudoers, cloudNodeSudoersText, 0o440)
			},
		},
		pick("egress-fence"),
		pick("nomad"),
		{
			Name:        "nomad-config",
			Description: "Write the Nomad client's static config (docker only, runc only, no volumes or privileged containers).",
			Check:       fileIs(gpunode.Paths{}.StaticConfig(), static),
			Apply: func(context.Context) error {
				if err := os.MkdirAll(o.at(gpunode.Paths{}.DataDir()), 0o700); err != nil {
					return err
				}
				return writeAt(gpunode.Paths{}.StaticConfig(), static, 0o644)
			},
		},
		{
			Name:        "systemd:nomad",
			Description: "Install the Nomad client's systemd unit (it starts once the control plane has pushed the node's identity).",
			Check:       fileIs("/etc/systemd/system/nomad.service", nomadUnit),
			Apply: func(ctx context.Context) error {
				if err := writeAt("/etc/systemd/system/nomad.service", nomadUnit, 0o644); err != nil {
					return err
				}
				return systemctlEnable(ctx, r, "nomad.service", false)
			},
		},
	}, nil
}
