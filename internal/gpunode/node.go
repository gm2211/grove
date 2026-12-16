package gpunode

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/gm2211/grove/internal/fleet"
)

// Paths are where a GPU node keeps its Nomad files. Root prefixes every one (tests).
type Paths struct {
	Root string
}

func (p Paths) at(path string) string { return filepath.Join(p.Root, path) }

// NomadConfigDir is the Nomad client's config directory (`nomad agent -config`).
func (p Paths) NomadConfigDir() string { return p.at("/etc/nomad.d") }

// TLSDir holds ca.pem, node.pem and node-key.pem, root only.
func (p Paths) TLSDir() string { return p.at("/etc/nomad.d/tls") }

// NodeConfig is the identity half of the client config: name, node pool, servers, TLS.
func (p Paths) NodeConfig() string { return p.at("/etc/nomad.d/grove-node.hcl") }

// StaticConfig is the half that never changes with the identity (RenderStaticConfig).
func (p Paths) StaticConfig() string { return p.at("/etc/nomad.d/client.hcl") }

// IntroToken is where the Nomad client reads its introduction token on first registration.
func (p Paths) IntroToken() string { return p.at("/opt/nomad/data/client/intro_token.jwt") }

// DataDir is Nomad's data_dir; PluginDir holds nomad-device-nvidia.
func (p Paths) DataDir() string   { return p.at("/opt/nomad/data") }
func (p Paths) PluginDir() string { return p.at("/opt/nomad/plugins") }

// PluginBinary is the NVIDIA device plugin's path.
func (p Paths) PluginBinary() string { return filepath.Join(p.PluginDir(), "nomad-device-nvidia") }

// RenewBefore is how long before its certificate ends a node asks for a new identity: half of
// pki.NodeCertValidity, as Enrol renews a VM's.
const RenewBefore = 12 * time.Hour

var safeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// Validate refuses an identity a GPU node must not write: names that aren't plain, servers that
// aren't an IP on Nomad's RPC port, and PEM that isn't a certificate and key that belong together
// and chain to the CA. It is the node's own check of what its control plane sent.
func Validate(id *fleet.NodeIdentity, now time.Time) error {
	if id == nil {
		return errors.New("no identity")
	}
	if !safeName.MatchString(id.Name) || !safeName.MatchString(id.NodePool) {
		return fmt.Errorf("identity names %q in %q: not a plain name", id.Name, id.NodePool)
	}
	if len(id.Servers) == 0 {
		return errors.New("identity names no Nomad server")
	}
	for _, s := range id.Servers {
		ap, err := netip.ParseAddrPort(s)
		if err != nil || ap.Port() != 4647 {
			return fmt.Errorf("Nomad server %q: want ip:4647", s)
		}
	}
	if strings.ContainsAny(id.IntroToken, " \t\r\n\"'\\") {
		return errors.New("introduction token is malformed")
	}
	pair, err := tls.X509KeyPair([]byte(id.Cert), []byte(id.Key))
	if err != nil {
		return fmt.Errorf("node certificate and key: %w", err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return fmt.Errorf("node certificate: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(id.CA)) {
		return errors.New("identity has no CA certificate")
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return fmt.Errorf("node certificate does not chain to the CA: %w", err)
	}
	return nil
}

// RenderNodeConfig is grove-node.hcl for id: the node's name and node pool (its introduction token
// is bound to both), its servers, and mutual TLS on RPC and on its own HTTP API (127.0.0.1, which
// WSL2's mirrored networking shares with Windows: verify_https_client keeps Windows programs out).
func RenderNodeConfig(p Paths, id *fleet.NodeIdentity) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Written by grove gpu-node (internal/gpunode) from this node's identity; do not edit.\n")
	fmt.Fprintf(&b, "name = %q\n\n", id.Name)
	fmt.Fprintf(&b, "client {\n  node_pool = %q\n  servers   = [", id.NodePool)
	for i, s := range id.Servers {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%q", s)
	}
	b.WriteString("]\n}\n\n")
	fmt.Fprintf(&b, "tls {\n  http                   = true\n  rpc                    = true\n  ca_file                = %q\n  cert_file              = %q\n  key_file               = %q\n  verify_server_hostname = true\n  verify_https_client    = true\n}\n",
		filepath.Join(p.TLSDir(), "ca.pem"), filepath.Join(p.TLSDir(), "node.pem"), filepath.Join(p.TLSDir(), "node-key.pem"))
	return b.String()
}

// RenderStaticConfig is client.hcl (Apply keeps it current too, so a node installed by an older
// grove gets a fix without reinstalling): a client only (no server), docker the only task driver (no
// raw_exec: on a GPU node that would be root on the machine holding its key), the NVIDIA device
// plugin, and the same docker fence as a Linux VM's (no volumes, no privileged), with only the
// runc and nvidia runtimes.
func RenderStaticConfig(p Paths) string {
	return fmt.Sprintf(`# Written by grove gpu-node install (internal/gpunode); do not edit.
data_dir   = %q
plugin_dir = %q
bind_addr  = "127.0.0.1"
log_level  = "INFO"

# Nomad refuses to start when it would default its advertise addresses to loopback, so say so
# outright. The servers never dial a client (it holds its own RPC connection to them), so
# loopback costs nothing; a macOS VM's client does the same (fleet macosNomadAdvertiseScript).
advertise {
  http = "127.0.0.1:4646"
  rpc  = "127.0.0.1:4647"
  serf = "127.0.0.1:4648"
}

client {
  enabled    = true
  node_class = "gpu"

  options = {
    "driver.allowlist" = "docker"
  }

  meta {
    %s = "true"
  }
}

acl {
  enabled = true
}

plugin "docker" {
  config {
    volumes {
      enabled = false
    }
    allow_privileged = false
    allow_runtimes   = ["runc", "nvidia"]
    gc {
      image       = true
      image_delay = "24h"
    }
  }
}

plugin "raw_exec" {
  config {
    enabled = false
  }
}

plugin "nomad-device-nvidia" {
  config {
    enabled            = true
    fingerprint_period = "1m"
  }
}
`, p.DataDir(), p.PluginDir(), GPUNodeMetaKey)
}

// RenderCloudStaticConfig is a cloud node's client.hcl (docs/CLOUD.md): RenderStaticConfig without
// the GPU (no NVIDIA plugin, runc the only runtime), with CloudNodeMetaKey instead of
// GPUNodeMetaKey. Its servers are the control plane's Nomad RPC address, which on a cloud node is an
// alias on lo carried home by the SSH tunnel the control plane holds (internal/cloudnode).
func RenderCloudStaticConfig(p Paths) string {
	gpu := RenderStaticConfig(p)
	return strings.NewReplacer(
		"# Written by grove gpu-node install (internal/gpunode); do not edit.", "# Written by grove cloud-node (internal/gpunode, internal/cloudnode); do not edit.",
		`node_class = "gpu"`, `node_class = "cloud"`,
		GPUNodeMetaKey+` = "true"`, CloudNodeMetaKey+` = "true"`,
		`allow_runtimes   = ["runc", "nvidia"]`, `allow_runtimes   = ["runc"]`,
		`
plugin "nomad-device-nvidia" {
  config {
    enabled            = true
    fingerprint_period = "1m"
  }
}
`, "",
	).Replace(gpu)
}

// CloudNodeMetaKey is the client meta a cloud node's Nomad client carries (server.CloudNodeMeta;
// the cutoff drains nodes carrying it).
const CloudNodeMetaKey = "grove_cloud_node"

// GPUNodeMetaKey is server.GPUNodeMeta (the cutoff drains nodes carrying it); a test keeps them
// equal.
const GPUNodeMetaKey = "grove_gpu_node"

// Applied says what Apply changed.
type Applied struct {
	// Config is true when grove-node.hcl changed (Nomad must restart).
	Config bool
	// Cert is true when the certificate, key or CA changed (a SIGHUP reloads them).
	Cert bool
	// Intro is true when an introduction token was written.
	Intro bool
}

// Apply writes id into p: the TLS files (0600, in a 0700 directory), the introduction token when
// there is one, and grove-node.hcl; and brings client.hcl up to this grove's RenderStaticConfig. Each file is written whole and renamed into place, and a file
// that is a symlink is refused.
func Apply(p Paths, id *fleet.NodeIdentity, now time.Time) (Applied, error) {
	return ApplyWith(p, id, now, RenderStaticConfig(p))
}

// ApplyWith is Apply with the client.hcl to keep current: RenderStaticConfig on a GPU node,
// RenderCloudStaticConfig on a cloud node.
func ApplyWith(p Paths, id *fleet.NodeIdentity, now time.Time, static string) (Applied, error) {
	var a Applied
	if err := Validate(id, now); err != nil {
		return a, err
	}
	if err := os.MkdirAll(p.TLSDir(), 0o700); err != nil {
		return a, err
	}
	if err := os.Chmod(p.TLSDir(), 0o700); err != nil {
		return a, err
	}
	for _, f := range []struct{ name, content string }{{"ca.pem", id.CA}, {"node.pem", id.Cert}, {"node-key.pem", id.Key}} {
		changed, err := writeFile(filepath.Join(p.TLSDir(), f.name), f.content)
		if err != nil {
			return a, err
		}
		a.Cert = a.Cert || changed
	}
	if id.IntroToken != "" {
		if err := os.MkdirAll(filepath.Dir(p.IntroToken()), 0o700); err != nil {
			return a, err
		}
		changed, err := writeFile(p.IntroToken(), id.IntroToken)
		if err != nil {
			return a, err
		}
		a.Intro = changed
	}
	changed, err := writeFile(p.NodeConfig(), RenderNodeConfig(p, id))
	if err != nil {
		return a, err
	}
	a.Config = changed
	if err := os.MkdirAll(p.NomadConfigDir(), 0o755); err != nil {
		return a, err
	}
	if changed, err = writeStaticFile(p.StaticConfig(), static); err != nil {
		return a, err
	}
	a.Config = a.Config || changed
	return a, nil
}

// writeStaticFile is writeFile for client.hcl, which holds no secret and stays 0644 as the install
// wrote it.
func writeStaticFile(path, content string) (bool, error) {
	changed, err := writeFile(path, content)
	if err != nil {
		return changed, err
	}
	return changed, os.Chmod(path, 0o644)
}

// writeFile writes content to path (0600) unless it already holds exactly that, and says whether
// it wrote.
func writeFile(path, content string) (bool, error) {
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return false, fmt.Errorf("%s is not a regular file; refusing to write through it", path)
		}
		if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, []byte(content)) {
			return false, os.Chmod(path, 0o600)
		}
	}
	tmp := path + ".grove-new"
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false, err
	}
	if _, err := f.WriteString(content); err != nil {
		f.Close()
		os.Remove(tmp)
		return false, err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return false, err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return false, err
	}
	return true, nil
}

// CertNotAfter is when the node certificate on disk ends; zero when there is none (or it can't be
// read).
func CertNotAfter(p Paths) time.Time {
	b, err := os.ReadFile(filepath.Join(p.TLSDir(), "node.pem"))
	if err != nil {
		return time.Time{}
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return time.Time{}
	}
	c, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return time.Time{}
	}
	return c.NotAfter
}

// Reload makes the Nomad client use what Apply wrote: a restart when its config changed (or it
// isn't running), else a reload (SIGHUP: Nomad rereads its TLS files) when only the certificate
// did.
func Reload(ctx context.Context, r Runner, a Applied) error {
	if a.Config || a.Intro {
		if _, stderr, err := r.Run(ctx, "systemctl", "restart", "nomad"); err != nil {
			return fmt.Errorf("restart nomad: %v %s", err, strings.TrimSpace(stderr))
		}
		return nil
	}
	if a.Cert {
		if _, stderr, err := r.Run(ctx, "systemctl", "reload-or-restart", "nomad"); err != nil {
			return fmt.Errorf("reload nomad: %v %s", err, strings.TrimSpace(stderr))
		}
	}
	return nil
}
