package install

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/gpunode"
)

func gpuNodeFixture(t *testing.T, fpr string) (*FakeRunner, GPUNodeOptions) {
	t.Helper()
	root := t.TempDir()
	home := t.TempDir()
	o := GPUNodeOptions{Grove: "/usr/local/bin/grove", Paths: gpunode.Paths{Root: root}, Install: Options{GOOS: "linux", GOARCH: "amd64", Home: home}}
	r := NewFakeRunner()
	os.MkdirAll(filepath.Join(root, "usr/lib/wsl/lib"), 0o755)
	os.WriteFile(filepath.Join(root, "usr/lib/wsl/lib/nvidia-smi"), nil, 0o755)
	r.Script("/usr/lib/wsl/lib/nvidia-smi "+strings.Join(gpunode.NvidiaSMIArgs, " "), FakeResult{Stdout: "NVIDIA GeForce RTX 5080, 16303, 12.0\n"})
	r.Script("dpkg-query -W -f=${Status} docker.io", FakeResult{Err: errors.New("not installed")})
	r.Script("dpkg-query -W -f=${Status} nvidia-container-toolkit", FakeResult{Err: errors.New("not installed")})
	dl := filepath.Join(home, ".cache", "grove", "downloads")
	r.Script("sha256sum "+filepath.Join(dl, "nomad_2.0.7_linux_amd64.zip"), FakeResult{Stdout: nomadZipSHA256["linux/amd64"] + "  x\n"})
	r.Script("sha256sum "+filepath.Join(dl, "nomad-device-nvidia_1.1.0_linux_amd64.zip"), FakeResult{Stdout: nomadDeviceNvidiaSHA256["linux/amd64"] + "  x\n"})
	r.Script(filepath.Join(root, "usr/local/bin/nomad")+" version", FakeResult{Err: errors.New("missing")})
	// unzip is faked: put the binaries where it would.
	os.MkdirAll(filepath.Join(root, "usr/local/bin"), 0o755)
	os.WriteFile(filepath.Join(root, "usr/local/bin/nomad"), nil, 0o644)
	os.MkdirAll(filepath.Join(root, "opt/nomad/plugins"), 0o755)
	os.WriteFile(filepath.Join(root, "opt/nomad/plugins/nomad-device-nvidia"), nil, 0o644)
	colons := "pub:-:4096:1:DDCAE044F796ECB0:1506556800:::-:::scESC::::::23::0:\nfpr:::::::::" + fpr + ":\nsub:e:2048:1:X:::::::\nfpr:::::::::AAAA:\n"
	r.Script("gpg --show-keys --with-colons --with-fingerprint "+filepath.Join(dl, "nvidia-container-toolkit.gpgkey"), FakeResult{Stdout: colons})
	return r, o
}

func TestGPUNodePlan_InstallsPinnedAndFenced(t *testing.T) {
	r, o := gpuNodeFixture(t, NvidiaToolkitKeyFingerprint)
	var out bytes.Buffer
	results, err := RunPlan(context.Background(), BuildGPUNodePlan(r, o), PlanOptions{Yes: true, IsRoot: true, Out: &out})
	if err != nil {
		t.Fatalf("plan: %v\n%s", err, out.String())
	}
	if len(results) != 10 {
		t.Fatalf("%d steps", len(results))
	}
	for _, want := range []string{
		"apt-get install -y -q --no-install-recommends docker.io ca-certificates curl gnupg unzip iptables",
		"apt-get install -y -q --no-install-recommends nvidia-container-toolkit",
		"nvidia-ctk runtime configure --runtime=docker",
		"curl -fsSL --proto =https --tlsv1.2 -o " + filepath.Join(o.Install.Home, ".cache/grove/downloads/nomad_2.0.7_linux_amd64.zip") + " https://releases.hashicorp.com/nomad/2.0.7/nomad_2.0.7_linux_amd64.zip",
		"systemctl restart docker",
		"systemctl enable nomad.service",
		"systemctl restart grove-gpu-node.service",
	} {
		if !r.CalledWith(want) {
			t.Errorf("never ran %q", want)
		}
	}
	if r.CalledWith("systemctl restart nomad.service") {
		t.Error("Nomad started before the node has its identity")
	}
	read := func(p string) string { b, _ := os.ReadFile(filepath.Join(o.Paths.Root, p)); return string(b) }
	if !strings.Contains(read(nvidiaToolkitList), "signed-by="+nvidiaToolkitKeyring) {
		t.Errorf("apt list: %q", read(nvidiaToolkitList))
	}
	if f := read("/usr/local/sbin/grove-egress-fence"); !strings.Contains(f, "DOCKER-USER") || strings.Contains(f, "dport") {
		t.Errorf("fence: %s", f)
	}
	if u := read("/etc/systemd/system/nomad.service"); !strings.Contains(u, "ConditionPathExists=/etc/nomad.d/grove-node.hcl") {
		t.Errorf("nomad unit: %s", u)
	}
	if c := read("/etc/nomad.d/client.hcl"); !strings.Contains(c, `"driver.allowlist" = "docker"`) {
		t.Errorf("client.hcl: %s", c)
	}
}

func TestGPUNodePlan_RefusesAnotherNVIDIAKey(t *testing.T) {
	r, o := gpuNodeFixture(t, "0000000000000000000000000000000000000000")
	var out bytes.Buffer
	_, err := RunPlan(context.Background(), BuildGPUNodePlan(r, o), PlanOptions{Yes: true, IsRoot: true, Out: &out})
	if err == nil || !strings.Contains(err.Error(), "refusing to trust it") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(o.Paths.Root, nvidiaToolkitList)); err == nil {
		t.Fatal("apt list written for a key that doesn't match")
	}
}

// systemd gives a unit no $HOME, and the agent's config and credential live under root's home: a
// unit without HOME left a joined node unable to find them (it never collected its Nomad identity).
func TestGPUNodeAgentUnit_SetsHome(t *testing.T) {
	unit := GPUNodeAgentUnit("/usr/local/bin/grove")
	if !strings.Contains(unit, "\nEnvironment=HOME=/root\n") {
		t.Fatalf("agent unit sets no HOME:\n%s", unit)
	}
}
