package install

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/gpunode"
)

// A GPU node (docs/GPU.md "Windows and Linux GPU nodes") is a Linux machine, in practice the
// "grove" WSL2 distro on a Windows desktop, that runs as root a Nomad client in a cuda node pool:
// Docker with the NVIDIA runtime, Nomad and its NVIDIA device plugin, the same egress fence as a
// Linux VM, and `grove gpu-node run`, which collects its identity. Every download is pinned: Nomad
// and the plugin by SHA-256 (download.go), the NVIDIA container toolkit's apt repository by its
// signing key's fingerprint; Docker comes from the distribution's own signed archive.

const (
	// NomadDeviceNvidiaVersion is the nomad-device-nvidia release a GPU node installs.
	// Bump with nomadDeviceNvidiaSHA256 from
	// https://releases.hashicorp.com/nomad-device-nvidia/<v>/nomad-device-nvidia_<v>_SHA256SUMS.
	NomadDeviceNvidiaVersion = "1.1.0"
	// NvidiaToolkitKeyFingerprint is the fingerprint of the key that signs the NVIDIA container
	// toolkit's apt repository (nvidia.github.io/libnvidia-container/gpgkey, "NVIDIA CORPORATION
	// (Open Source Projects)"). A key that doesn't match is never installed.
	NvidiaToolkitKeyFingerprint = "C95B321B61E88C1809C4F759DDCAE044F796ECB0"
	nvidiaToolkitKeyURL         = "https://nvidia.github.io/libnvidia-container/gpgkey"
	nvidiaToolkitKeyring        = "/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg"
	nvidiaToolkitList           = "/etc/apt/sources.list.d/nvidia-container-toolkit.list"
)

var nomadDeviceNvidiaSHA256 = map[string]string{
	"linux/amd64": "4c2ab571192ae465f1fbe09c47e5e6d1fcc8c1c7a6458b1ef563a9aec618d83d",
}

// GPUNodeOptions configures BuildGPUNodePlan.
type GPUNodeOptions struct {
	// Grove is the grove binary the systemd unit runs (installed at /usr/local/bin/grove).
	Grove string
	// Paths prefixes every file the plan writes (tests); the zero value is the real machine.
	Paths gpunode.Paths
	// Install carries GOOS/GOARCH/Home for the pinned downloads.
	Install Options
}

func (o GPUNodeOptions) at(p string) string { return filepath.Join(o.Paths.Root, p) }

// GPUNodeNomadUnit is the Nomad client's systemd unit. It starts only once grove gpu-node has
// written the node's identity (ConditionPathExists), so a node never runs Nomad without TLS.
func GPUNodeNomadUnit(p gpunode.Paths) string {
	return fmt.Sprintf(`# Written by grove gpu-node install; do not edit.
[Unit]
Description=Nomad client (grove GPU node)
Wants=network-online.target docker.service
After=network-online.target docker.service
ConditionPathExists=%s

[Service]
ExecStart=/usr/local/bin/nomad agent -config %s
ExecReload=/bin/kill -HUP $MAINPID
KillMode=process
KillSignal=SIGINT
Restart=on-failure
RestartSec=5
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
`, p.NodeConfig(), p.NomadConfigDir())
}

// GPUNodeAgentUnit runs `grove gpu-node run`, as root. HOME is set because systemd sets none, and
// the agent's config and credential live under root's home (`grove gpu-node setup` wrote them there).
func GPUNodeAgentUnit(grove string) string {
	return fmt.Sprintf(`# Written by grove gpu-node install; do not edit.
[Unit]
Description=grove GPU node agent
Wants=network-online.target
After=network-online.target

[Service]
Environment=HOME=/root
ExecStart=%s gpu-node run
Restart=always
RestartSec=10

[Install]
WantedBy=multi-user.target
`, grove)
}

// BuildGPUNodePlan is the GPU node's install, in order. It runs as root on the node itself.
func BuildGPUNodePlan(r Runner, o GPUNodeOptions) []Step {
	io := o.Install
	pkgInstalled := func(pkg string) func(ctx context.Context) (bool, error) {
		return func(ctx context.Context) (bool, error) {
			out, _, err := r.Run(ctx, "dpkg-query", "-W", "-f=${Status}", pkg)
			return err == nil && strings.Contains(out, "install ok installed"), nil
		}
	}
	aptInstall := func(pkgs ...string) func(ctx context.Context) error {
		return func(ctx context.Context) error {
			if _, stderr, err := r.Run(ctx, "apt-get", "update", "-q"); err != nil {
				return fmt.Errorf("apt-get update: %v %s", err, strings.TrimSpace(stderr))
			}
			args := append([]string{"install", "-y", "-q", "--no-install-recommends"}, pkgs...)
			if _, stderr, err := r.Run(ctx, "apt-get", args...); err != nil {
				return fmt.Errorf("apt-get install %s: %v %s", strings.Join(pkgs, " "), err, strings.TrimSpace(stderr))
			}
			return nil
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
		if err := os.WriteFile(tmp, []byte(content), mode); err != nil {
			return err
		}
		return os.Rename(tmp, full)
	}
	fence := fleet.GPUNodeEgressFence()
	const fencePath = "/usr/local/sbin/grove-egress-fence"
	const fenceDropIn = "/etc/systemd/system/docker.service.d/grove-egress-fence.conf"
	dropIn := "# Installed by grove gpu-node install.\n[Service]\nExecStartPre=" + fencePath + "\n"
	listLine := "deb [signed-by=" + nvidiaToolkitKeyring + "] https://nvidia.github.io/libnvidia-container/stable/deb/$(ARCH) /\n"
	nomadUnit := GPUNodeNomadUnit(gpunode.Paths{})
	agentUnit := GPUNodeAgentUnit(o.Grove)
	static := gpunode.RenderStaticConfig(gpunode.Paths{})

	return []Step{
		{
			Name:        "gpu-driver",
			Description: "Check that the NVIDIA driver is visible (nvidia-smi).",
			Check: func(ctx context.Context) (bool, error) {
				_, err := gpunode.Detect(ctx, r, func(p string) bool { _, err := os.Stat(o.at(p)); return err == nil })
				return err == nil, nil
			},
			Apply: func(ctx context.Context) error {
				_, err := gpunode.Detect(ctx, r, func(p string) bool { _, err := os.Stat(o.at(p)); return err == nil })
				return err
			},
		},
		{
			Name:        "apt:docker",
			Description: "Install Docker (docker.io) and the tools the install uses from the distribution's archive.",
			Check:       pkgInstalled("docker.io"),
			Apply:       aptInstall("docker.io", "ca-certificates", "curl", "gnupg", "unzip", "iptables"),
		},
		{
			Name:        "apt:nvidia-repo",
			Description: "Add the NVIDIA container toolkit's apt repository, after checking its signing key is " + NvidiaToolkitKeyFingerprint + ".",
			Check: func(ctx context.Context) (bool, error) {
				ok, _ := fileIs(nvidiaToolkitList, listLine)(ctx)
				_, err := os.Stat(o.at(nvidiaToolkitKeyring))
				return ok && err == nil, nil
			},
			Apply: func(ctx context.Context) error {
				if err := os.MkdirAll(downloadDir(io), 0o700); err != nil {
					return err
				}
				key := filepath.Join(downloadDir(io), "nvidia-container-toolkit.gpgkey")
				defer os.Remove(key)
				if _, _, err := r.Run(ctx, "curl", "-fsSL", "--proto", "=https", "--tlsv1.2", "-o", key, nvidiaToolkitKeyURL); err != nil {
					return fmt.Errorf("download %s: %w", nvidiaToolkitKeyURL, err)
				}
				out, _, err := r.Run(ctx, "gpg", "--show-keys", "--with-colons", "--with-fingerprint", key)
				if err != nil {
					return fmt.Errorf("read the NVIDIA signing key: %w", err)
				}
				if fp := primaryFingerprint(out); fp != NvidiaToolkitKeyFingerprint {
					return fmt.Errorf("the NVIDIA container toolkit key's fingerprint is %q, want %s; refusing to trust it", fp, NvidiaToolkitKeyFingerprint)
				}
				if _, _, err := r.Run(ctx, "gpg", "--batch", "--yes", "--dearmor", "-o", o.at(nvidiaToolkitKeyring), key); err != nil {
					return fmt.Errorf("install the NVIDIA signing key: %w", err)
				}
				return writeAt(nvidiaToolkitList, listLine, 0o644)
			},
		},
		{
			Name:        "apt:nvidia-container-toolkit",
			Description: "Install the NVIDIA container toolkit (gives job containers the GPU).",
			Check:       pkgInstalled("nvidia-container-toolkit"),
			Apply:       aptInstall("nvidia-container-toolkit"),
		},
		{
			Name:        "docker-nvidia-runtime",
			Description: "Register the nvidia runtime with Docker (nvidia-ctk runtime configure).",
			Check: func(context.Context) (bool, error) {
				b, err := os.ReadFile(o.at("/etc/docker/daemon.json"))
				return err == nil && strings.Contains(string(b), `"nvidia"`), nil
			},
			Apply: func(ctx context.Context) error {
				if _, stderr, err := r.Run(ctx, "nvidia-ctk", "runtime", "configure", "--runtime=docker"); err != nil {
					return fmt.Errorf("nvidia-ctk: %v %s", err, strings.TrimSpace(stderr))
				}
				return nil
			},
		},
		{
			Name:        "egress-fence",
			Description: "Keep job containers off home networks: the Linux VMs' DOCKER-USER fence, run before every Docker start.",
			Check: func(ctx context.Context) (bool, error) {
				a, _ := fileIs(fencePath, fence)(ctx)
				b, _ := fileIs(fenceDropIn, dropIn)(ctx)
				return a && b, nil
			},
			Apply: func(ctx context.Context) error {
				if err := writeAt(fencePath, fence, 0o755); err != nil {
					return err
				}
				if err := writeAt(fenceDropIn, dropIn, 0o644); err != nil {
					return err
				}
				if _, _, err := r.Run(ctx, "systemctl", "daemon-reload"); err != nil {
					return err
				}
				if _, stderr, err := r.Run(ctx, "systemctl", "restart", "docker"); err != nil {
					return fmt.Errorf("restart docker with the fence: %v %s", err, strings.TrimSpace(stderr))
				}
				return nil
			},
		},
		{
			Name:        "nomad",
			Description: fmt.Sprintf("Install Nomad %s to /usr/local/bin, verified against grove's pinned SHA-256.", NomadVersion),
			Check: func(ctx context.Context) (bool, error) {
				out, _, err := r.Run(ctx, o.at("/usr/local/bin/nomad"), "version")
				return err == nil && strings.Contains(out, "Nomad v"+NomadVersion), nil
			},
			Apply: func(ctx context.Context) error {
				d, err := nomadDownload(io)
				if err != nil {
					return err
				}
				return installZipBinary(ctx, r, io, d, "nomad", o.at("/usr/local/bin"))
			},
		},
		{
			Name:        "nomad-device-nvidia",
			Description: fmt.Sprintf("Install Nomad's NVIDIA device plugin %s, verified against grove's pinned SHA-256.", NomadDeviceNvidiaVersion),
			Check: func(context.Context) (bool, error) {
				_, err := os.Stat(o.at(gpunode.Paths{}.PluginBinary()) + ".v" + NomadDeviceNvidiaVersion)
				return err == nil, nil
			},
			Apply: func(ctx context.Context) error {
				sum, err := pinnedFor(nomadDeviceNvidiaSHA256, "nomad-device-nvidia "+NomadDeviceNvidiaVersion, io)
				if err != nil {
					return err
				}
				file := fmt.Sprintf("nomad-device-nvidia_%s_%s_%s.zip", NomadDeviceNvidiaVersion, io.goos(), io.goarch())
				d := pinnedDownload{URL: fmt.Sprintf("https://releases.hashicorp.com/nomad-device-nvidia/%s/%s", NomadDeviceNvidiaVersion, file), SHA256: sum, File: file}
				dir := o.at(gpunode.Paths{}.PluginDir())
				if err := installZipBinary(ctx, r, io, d, "nomad-device-nvidia", dir); err != nil {
					return err
				}
				return writeAt(gpunode.Paths{}.PluginBinary()+".v"+NomadDeviceNvidiaVersion, "", 0o644)
			},
		},
		{
			Name:        "nomad-config",
			Description: "Write the Nomad client's static config (docker only, the NVIDIA plugin, no volumes or privileged containers).",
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
			Description: "Install the Nomad client's systemd unit (it starts once the node has its identity).",
			Check:       fileIs("/etc/systemd/system/nomad.service", nomadUnit),
			Apply: func(ctx context.Context) error {
				if err := writeAt("/etc/systemd/system/nomad.service", nomadUnit, 0o644); err != nil {
					return err
				}
				return systemctlEnable(ctx, r, "nomad.service", false)
			},
		},
		{
			Name:        "systemd:grove-gpu-node",
			Description: "Install and start `grove gpu-node run`, which reports the GPU and keeps the node's identity current.",
			Check:       fileIs("/etc/systemd/system/grove-gpu-node.service", agentUnit),
			Apply: func(ctx context.Context) error {
				if err := writeAt("/etc/systemd/system/grove-gpu-node.service", agentUnit, 0o644); err != nil {
					return err
				}
				return systemctlEnable(ctx, r, "grove-gpu-node.service", true)
			},
		},
	}
}

func systemctlEnable(ctx context.Context, r Runner, unit string, restart bool) error {
	if _, _, err := r.Run(ctx, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	if _, stderr, err := r.Run(ctx, "systemctl", "enable", unit); err != nil {
		return fmt.Errorf("enable %s: %v %s", unit, err, strings.TrimSpace(stderr))
	}
	if restart {
		if _, stderr, err := r.Run(ctx, "systemctl", "restart", unit); err != nil {
			return fmt.Errorf("start %s: %v %s", unit, err, strings.TrimSpace(stderr))
		}
	}
	return nil
}

// installZipBinary fetches d (verified), unzips its single binary named bin into dir, 0755.
func installZipBinary(ctx context.Context, r Runner, opts Options, d pinnedDownload, bin, dir string) error {
	zip, err := fetchVerified(ctx, r, opts, d)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if _, stderr, err := r.Run(ctx, "unzip", "-o", zip, bin, "-d", dir); err != nil {
		return fmt.Errorf("unzip %s: %v %s", d.File, err, strings.TrimSpace(stderr))
	}
	return os.Chmod(filepath.Join(dir, bin), 0o755)
}

// primaryFingerprint is the first fpr record after the pub record in gpg --with-colons output:
// the primary key's fingerprint. "" when there is none, or more than one primary key.
func primaryFingerprint(colons string) string {
	pubs, fp, afterPub := 0, "", false
	for _, line := range strings.Split(colons, "\n") {
		f := strings.Split(line, ":")
		switch {
		case len(f) > 0 && f[0] == "pub":
			pubs++
			afterPub = true
		case len(f) > 9 && f[0] == "fpr" && afterPub:
			fp = f[9]
			afterPub = false
		case len(f) > 0 && f[0] == "sub":
			afterPub = false
		}
	}
	if pubs != 1 {
		return ""
	}
	return fp
}

// ErrNotRoot is returned when the GPU node install isn't run as root.
var ErrNotRoot = errors.New("the GPU node install runs as root (it is a dedicated machine or WSL distro)")
