package install

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/gm2211/grove/internal/gpunode"
)

func controlPlaneKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	k, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k))) + " grove-control-plane"
}

func TestCloudNodeAuthorizedKeys_ForcedAndNarrow(t *testing.T) {
	key := controlPlaneKey(t)
	got, err := CloudNodeAuthorizedKeys(key)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"restrict,", "port-forwarding", `permitlisten="*:4647"`, `command="sudo -n /usr/local/bin/grove cloud-node apply"`} {
		if !strings.Contains(got, want) {
			t.Errorf("authorized_keys lacks %q:\n%s", want, got)
		}
	}
	// The line parses as one key with exactly those options.
	var line string
	for _, l := range strings.Split(got, "\n") {
		if strings.HasPrefix(l, "restrict") {
			line = l
		}
	}
	if _, _, opts, _, err := ssh.ParseAuthorizedKey([]byte(line)); err != nil || len(opts) != 4 {
		t.Fatalf("options = %v, %v", opts, err)
	}
	for _, bad := range []string{
		`command="sh" ` + key,
		key + "\nssh-ed25519 AAAA second",
		"not a key",
	} {
		if out, err := CloudNodeAuthorizedKeys(bad); err == nil && strings.Count(out, "ssh-") != 1 {
			t.Errorf("%q: accepted as %q", bad, out)
		} else if err == nil && strings.Contains(bad, `command="sh"`) {
			t.Errorf("%q: accepted a key carrying its own options", bad)
		}
	}
}

func TestCloudNodePlan_LocksTheAccountDown(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	o := CloudNodeOptions{AuthorizedKey: controlPlaneKey(t), Paths: gpunode.Paths{Root: root}, Install: Options{GOOS: "linux", GOARCH: "amd64", Home: home}}
	r := NewFakeRunner()
	r.Script("dpkg-query -W -f=${Status} docker.io", FakeResult{Err: errors.New("not installed")})
	r.Script("id -u grove", FakeResult{Err: errors.New("no such user")})
	dl := filepath.Join(home, ".cache", "grove", "downloads")
	r.Script("sha256sum "+filepath.Join(dl, "nomad_2.0.7_linux_amd64.zip"), FakeResult{Stdout: nomadZipSHA256["linux/amd64"] + "  x\n"})
	r.Script(filepath.Join(root, "usr/local/bin/nomad")+" version", FakeResult{Err: errors.New("missing")})
	os.MkdirAll(filepath.Join(root, "usr/local/bin"), 0o755)
	os.WriteFile(filepath.Join(root, "usr/local/bin/nomad"), nil, 0o644)
	os.MkdirAll(filepath.Join(root, "etc/ssh"), 0o755)
	os.WriteFile(filepath.Join(root, "etc/ssh/sshd_config"), []byte("Include /etc/ssh/sshd_config.d/*.conf\n"), 0o644)

	steps, err := BuildCloudNodePlan(r, o)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := RunPlan(context.Background(), steps, PlanOptions{Yes: true, IsRoot: true, Out: &out}); err != nil {
		t.Fatalf("plan: %v\n%s", err, out.String())
	}
	for _, want := range []string{
		"useradd --system --no-create-home --home-dir /var/lib/grove-cloud --shell /bin/sh grove",
		"usermod -p * grove",
		"/usr/sbin/sshd -t",
		"systemctl reload ssh",
		"systemctl restart docker",
		"systemctl enable nomad.service",
	} {
		if !r.CalledWith(want) {
			t.Errorf("never ran %q", want)
		}
	}
	for _, call := range r.Calls {
		if c := call.String(); strings.HasPrefix(c, "visudo -cf ") && !strings.HasSuffix(c, ".grove-check") {
			t.Errorf("visudo checked %q, not the staged file", c)
		}
	}
	if r.CalledWith("systemctl restart nomad.service") {
		t.Error("Nomad started before the control plane pushed the node's identity")
	}
	read := func(p string) (string, os.FileMode) {
		fi, _ := os.Stat(filepath.Join(root, p))
		b, _ := os.ReadFile(filepath.Join(root, p))
		if fi == nil {
			return string(b), 0
		}
		return string(b), fi.Mode().Perm()
	}
	if s, mode := read("/etc/sudoers.d/grove-cloud"); !strings.Contains(s, "grove ALL=(root) NOPASSWD: /usr/local/bin/grove cloud-node apply\n") || mode != 0o440 || strings.Count(s, "NOPASSWD") != 1 {
		t.Errorf("sudoers (%o):\n%s", mode, s)
	}
	if s, _ := read("/etc/ssh/sshd_config.d/grove-cloud.conf"); !strings.Contains(s, "Match User grove") || !strings.Contains(s, "AllowTcpForwarding remote") || !strings.Contains(s, "PermitTTY no") || !strings.Contains(s, "PasswordAuthentication no") {
		t.Errorf("sshd drop-in:\n%s", s)
	}
	if s, mode := read("/var/lib/grove-cloud/.ssh/authorized_keys"); !strings.Contains(s, "cloud-node apply") || mode&0o022 != 0 {
		t.Errorf("authorized_keys (%o):\n%s", mode, s)
	}
	if s, _ := read("/etc/nomad.d/client.hcl"); !strings.Contains(s, gpunode.CloudNodeMetaKey) || strings.Contains(s, "nvidia") {
		t.Errorf("client.hcl:\n%s", s)
	}
	if s, _ := read("/usr/local/sbin/grove-egress-fence"); !strings.Contains(s, "169.254.0.0/16") || !strings.Contains(s, "GROVE-INGRESS") {
		t.Errorf("fence:\n%s", s)
	}
}

func TestCloudNodePlan_RefusesAnSSHDWithoutDropIns(t *testing.T) {
	root := t.TempDir()
	o := CloudNodeOptions{AuthorizedKey: controlPlaneKey(t), Paths: gpunode.Paths{Root: root}, Install: Options{GOOS: "linux", GOARCH: "amd64", Home: t.TempDir()}}
	os.MkdirAll(filepath.Join(root, "etc/ssh"), 0o755)
	os.WriteFile(filepath.Join(root, "etc/ssh/sshd_config"), []byte("PermitRootLogin no\n"), 0o644)
	steps, err := BuildCloudNodePlan(NewFakeRunner(), o)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range steps {
		if s.Name == "sshd" {
			if err := s.Apply(context.Background()); err == nil || !strings.Contains(err.Error(), "Include") {
				t.Fatalf("err = %v", err)
			}
			if _, err := os.Stat(filepath.Join(root, cloudNodeSSHDropIn)); err == nil {
				t.Fatal("wrote a drop-in sshd never reads")
			}
		}
	}
}
