package fleet

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/gm2211/grove/internal/broker"
	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/nomad"
	"github.com/gm2211/grove/internal/orchard"
	"github.com/gm2211/grove/internal/pki"
)

// NodeCertIssuer signs a VM's own Nomad client certificate. *pki.CA implements it.
type NodeCertIssuer interface {
	IssueNode(vmName string, now time.Time, validity time.Duration) (pki.NodeCert, error)
}

// NodeLister lists the Nomad nodes that have registered. The concrete nomad client implements it
// (see nomad.NodePurger).
type NodeLister interface {
	ListNodeSummaries(ctx context.Context) ([]nomad.NodeSummary, error)
}

// RegistryPull supplies the Docker config.json a Linux VM pulls its pool's images with.
// *registryauth.Store implements it.
type RegistryPull interface {
	// PullConfig returns the config.json for a VM that runs images, and a fingerprint that changes
	// exactly when the config does. It returns an empty-auths config when no credential covers any
	// of the images.
	PullConfig(images []string) (config, fingerprint string)
}

const (
	// nodeCertRenewBefore is how close to expiry Enrol renews a VM's certificate: halfway through
	// pki.NodeCertValidity, so a control plane that is down for a while doesn't lose its fleet.
	nodeCertRenewBefore = 12 * time.Hour
	// introTokenTTL bounds a VM's introduction token. Nomad caps it at 30 minutes anyway; a VM
	// that hasn't registered by then is enrolled again, with a fresh token.
	introTokenTTL = 30 * time.Minute
	// enrolExecTimeout bounds one enrolment exec, so one VM that doesn't answer can't hold up the
	// rest of the fleet for long.
	enrolExecTimeout = time.Minute
	// enrolRetryUnregistered is how long Enrol waits for an enrolled VM's Nomad client to
	// register before enrolling it again. Enrolling is idempotent, and a VM whose files were lost
	// (a guest that restarted, an exec that ran nowhere) would otherwise sit waiting until its
	// introduction token expired.
	enrolRetryUnregistered = 5 * time.Minute
)

// EnrolError is one VM's failed enrolment. Its text is "enrol <vm>: <cause>"; the pool lets
// PoolHealth tell which pool cannot get nodes.
type EnrolError struct {
	VM   string
	Pool string
	Err  error
}

func (e *EnrolError) Error() string { return "enrol " + e.VM + ": " + e.Err.Error() }
func (e *EnrolError) Unwrap() error { return e.Err }

// EnrolState is what Enrol remembers between ticks, in process memory only: after a restart every
// VM is simply enrolled again, which renews its certificate.
type EnrolState struct {
	vms   map[string]enrolled
	pools map[string]bool

	// Enrolled lists the VMs the last Enrol gave a certificate (and, if they needed one, an
	// introduction token), so the caller can log each enrolment.
	Enrolled []string

	// Refused is, after each Enrol, why each running VM that waits for its Nomad identity was
	// not given one (VM name → reason), so the caller can say why a VM sits waiting instead of
	// leaving it silent. Empty when every such VM was enrolled or needed nothing.
	Refused map[string]string

	// failed is, after each Enrol, the error of each VM whose enrolment failed on that tick.
	failed map[string]string
}

// NotJoinedReasons is what grove knows, after the last Enrol, about why each VM it enrols may sit
// outside Nomad (VM name → one line for an operator): enrolment refused it, enrolment failed, or,
// for a VM enrolled, the last error or warning its own Nomad client logged this boot. A VM with
// none of these is absent.
func (s *EnrolState) NotJoinedReasons() map[string]string {
	out := map[string]string{}
	for vm, rec := range s.vms {
		if rec.nomadSaid != "" {
			out[vm] = "its Nomad client last logged: " + rec.nomadSaid
		}
	}
	for vm, err := range s.failed {
		out[vm] = "enrolling it into Nomad failed: " + err
	}
	for vm, why := range s.Refused {
		out[vm] = "grove won't enrol it into Nomad: " + why
	}
	return out
}

type enrolled struct {
	// instance is the VM's Orchard UID and restart count: an Orchard restart (restart policy
	// OnFailure) boots a fresh clone of the image under the same UID, with none of the files the
	// last enrolment wrote.
	instance string
	// nomadSaid is the last error or warning the VM's Nomad client had logged at its latest
	// enrolment (nomadSaid), "" for none.
	nomadSaid string
	at        time.Time
	notAfter  time.Time
	// registryFP names the registry login last pushed to the VM ("" when none was); a change
	// pushes the new one.
	registryFP string
}

// Enrol gives every running shared-pool VM its Nomad identity, after boot and over Orchard exec,
// so it is never in the VM's spec, where anything that can read Orchard's VM list would see it:
//
//   - its own client certificate and key (pki.CA.IssueNode, a day long, its name inside), renewed
//     halfway through;
//   - when its Nomad client isn't registered yet, an introduction token bound to its name and its
//     pool's node pool, so it can join that pool and no other, as itself and no one else.
//
// The VM's startup script holds Nomad back until the first enrolment lands
// (nomadEnrolWaitScript). A no-op without Options.NodeTLS. Errors are per VM: one VM that fails
// doesn't stop the others, and the next tick tries it again.
func (r *Reconciler) Enrol(ctx context.Context, state *EnrolState) error {
	o := r.Options
	if o.NodeTLS == nil {
		return nil
	}
	if o.NodeCerts == nil || o.NodeIntros == nil || o.Nodes == nil || o.NodePools == nil {
		return errors.New("enrolment needs a node certificate issuer, an introduction token issuer, a node lister and node pools")
	}
	if state.vms == nil {
		state.vms = map[string]enrolled{}
		state.pools = map[string]bool{}
	}
	state.Refused = map[string]string{}
	state.failed = map[string]string{}
	state.Enrolled = nil

	workers, err := r.Client.ListWorkers(ctx)
	if err != nil {
		return fmt.Errorf("list workers: %w", err)
	}
	byWorker := make(map[string]orchard.Worker, len(workers))
	for _, w := range workers {
		byWorker[w.Name] = w
	}
	vms, err := r.Client.ListVMs(ctx)
	if err != nil {
		return fmt.Errorf("list vms: %w", err)
	}
	nodes, err := o.Nodes.ListNodeSummaries(ctx)
	if err != nil {
		return err
	}
	// Only a ready, eligible node is this VM being registered. Any other node of its name is not:
	// a down or disconnected one is a previous boot's (a restarted VM's Nomad client comes back
	// with a new node ID and the old one lingers, disconnected and eligible, until Nomad marks it
	// down), a draining one was taken out of service by the roll call, and one still initializing
	// has not joined yet. Counting them withheld the token from a VM that needed it and left it
	// out of Nomad for good (spec L9). A VM whose node is draining still gets its certificate
	// renewed, but isn't retried with a fresh token while it drains: the roll call is about to
	// rebuild it.
	registered := map[string]bool{}
	draining := map[string]bool{}
	for _, n := range nodes {
		switch {
		case n.Status == "ready" && n.Eligible:
			registered[n.Name] = true
		case n.Status != "down" && !n.Eligible:
			draining[n.Name] = true
		}
	}

	now := o.now()
	live := map[string]bool{}
	var errs []error
	for _, vm := range vms {
		if vm.Status != "running" || !strings.Contains(vm.StartupScript, nomadEnrolWaitMarker) {
			continue
		}
		pool, worker, _, ok := ParseVMName(vm.Name)
		if !ok {
			continue
		}
		if why := r.enrolRefusal(vm, pool, worker, byWorker); why != "" {
			state.Refused[vm.Name] = why
			continue
		}
		live[vm.Name] = true
		registryConfig, registryFP := r.registryPullConfig(pool)
		rec, have := state.vms[vm.Name]
		// A new boot always gets a token, whatever nodes of its name exist: its Nomad client may
		// register under a new node ID, and a token it doesn't need is harmless (one VM, its own
		// name and pool, introTokenTTL).
		newBoot := !have || rec.instance != vmInstance(vm)
		switch {
		case newBoot:
		case rec.registryFP != registryFP:
		case now.After(rec.notAfter.Add(-nodeCertRenewBefore)):
		case !registered[vm.Name] && !draining[vm.Name] && now.Sub(rec.at) > enrolRetryUnregistered:
		default:
			continue
		}
		notAfter, said, err := r.enrolVM(ctx, state, vm, pool, newBoot || !registered[vm.Name], registryConfig, now)
		if err != nil {
			errs = append(errs, &EnrolError{VM: vm.Name, Pool: pool, Err: err})
			state.failed[vm.Name] = err.Error()
			continue
		}
		state.vms[vm.Name] = enrolled{instance: vmInstance(vm), nomadSaid: said, at: now, notAfter: notAfter, registryFP: registryFP}
		state.Enrolled = append(state.Enrolled, vm.Name)
	}
	for name := range state.vms {
		if !live[name] {
			delete(state.vms, name)
		}
	}
	return errors.Join(errs...)
}

// vmInstance names one boot of an Orchard VM: its UID and how many times Orchard restarted it.
func vmInstance(vm orchard.VM) string {
	return fmt.Sprintf("%s/%d", vm.UID, vm.RestartCount)
}

// enrolRefusal says why vm is not exactly what the reconciler itself would have created for that
// name (a shared pool's VM, on the worker its name pins it to, a worker Orchard lists that the
// pool's selector matches and Plan would put the pool on, not drifted from its spec), or "" when
// it is. Any worker's Orchard credential can create VMs, so a VM that merely looks like one of
// grove's, by its name or its startup script, gets no Nomad identity; and a worker outside a pool
// can't make itself a VM of that pool, with that pool's jobs and secrets (S3, spec/quint/enrol.qnt).
func (r *Reconciler) enrolRefusal(vm orchard.VM, poolName, worker string, workers map[string]orchard.Worker) string {
	if r.Spec == nil {
		return "no fleet spec"
	}
	if host := hostOf(vm, worker); host != worker {
		return fmt.Sprintf("runs on worker %q, not %q its name pins it to", host, worker)
	}
	w, known := workers[worker]
	if !known {
		return fmt.Sprintf("worker %q is not one Orchard lists", worker)
	}
	for _, p := range r.Spec.Pools {
		if p.Name != poolName {
			continue
		}
		if p.Isolated() {
			return "its pool is sealed"
		}
		if !labelsContain(w.Labels, p.Selector()) {
			return fmt.Sprintf("worker %q is outside the pool's worker selector", worker)
		}
		if why := guestPasswordBlock(p, w); why != "" {
			return why
		}
		if why := driftReason(r.vmSpec(p, w, vm.Name), vm); why != "" {
			return "differs from its spec: " + why
		}
		return ""
	}
	return fmt.Sprintf("no pool %q in the fleet spec", poolName)
}

func (r *Reconciler) enrolVM(ctx context.Context, state *EnrolState, vm orchard.VM, pool string, withToken bool, registryConfig string, now time.Time) (time.Time, string, error) {
	o := r.Options
	cert, err := o.NodeCerts.IssueNode(vm.Name, now, pki.NodeCertValidity)
	if err != nil {
		return time.Time{}, "", err
	}
	token := ""
	if withToken {
		// Strict client introduction refuses a pool that doesn't exist yet.
		if !state.pools[pool] {
			if err := o.NodePools.EnsureNodePool(ctx, pool, "grove fleet pool "+pool); err != nil {
				return time.Time{}, "", err
			}
			state.pools[pool] = true
		}
		if token, err = o.NodeIntros.CreateIntroToken(ctx, vm.Name, pool, introTokenTTL); err != nil {
			return time.Time{}, "", err
		}
	}

	nonce, err := enrolNonce()
	if err != nil {
		return time.Time{}, "", err
	}
	ctx, cancel := context.WithTimeout(ctx, enrolExecTimeout)
	defer cancel()
	payload := enrolPayload(nonce, token, registryConfig, cert)
	session, err := r.Client.Exec(ctx, vm.Name, []string{"sudo", "-n", "/bin/sh", "-c", shQuote(enrolScriptFor(r.Options.NomadRPCAddress))},
		orchard.ExecOptions{ExpectedUID: vm.UID, Stdin: strings.NewReader(payload), Wait: enrolExecTimeout / 2})
	if err != nil {
		return time.Time{}, "", err
	}
	defer session.Close()
	var out bytes.Buffer
	if _, err := io.Copy(&out, io.LimitReader(session.Output(), 64<<10)); err != nil {
		return time.Time{}, "", err
	}
	code, err := session.Wait(ctx)
	if err != nil {
		return time.Time{}, "", err
	}
	if code != 0 {
		return time.Time{}, "", fmt.Errorf("enrolment exited %d: %s", code, strings.TrimSpace(out.String()))
	}
	// Only the guest script's last line says the files are in place, and only with this
	// enrolment's nonce, which travels on stdin alone: an exec that reports 0 without it ran
	// somewhere else, or not at all. Matching the bare line was not enough: the script's own
	// source holds it, so anything that echoed the command back (an exec answered before the
	// guest had booted) passed for an enrolment, and the VM then waited out EnrolTimeout.
	if !confirmsEnrolment(out.String(), nonce) {
		return time.Time{}, "", fmt.Errorf("enrolment exited 0 without confirming: %q", strings.TrimSpace(out.String()))
	}
	return cert.NotAfter, nomadSaid(out.String()), nil
}

// enrolPayloadHeader starts what an enrolment exec reads on stdin: then the enrolment's nonce,
// then the introduction token line (empty for a renewal), then the registry login line (the
// base64 of a Docker config.json, empty when the VM takes none), then the certificate and key PEM.
const enrolPayloadHeader = "grove-enrol/3"

// enrolledLine is what enrolGuestScript prints, followed by a space and the enrolment's nonce,
// once the VM's files are in place.
const enrolledLine = "grove: enrolled"

func enrolPayload(nonce, token, registryConfig string, cert pki.NodeCert) string {
	registry := ""
	if registryConfig != "" {
		registry = base64.StdEncoding.EncodeToString([]byte(registryConfig))
	}
	return enrolPayloadHeader + "\n" + nonce + "\n" + token + "\n" + registry + "\n" + cert.Cert + cert.Key
}

// registryPullConfig is the Docker config.json a Linux pool's VM is given, and a label that
// changes when it does. A macOS or sealed pool has no docker to pull with, and a reconciler with
// no registry credential store changes nothing: both return "", "".
func (r *Reconciler) registryPullConfig(poolName string) (config, fingerprint string) {
	if r.Options.RegistryPull == nil || r.Spec == nil {
		return "", ""
	}
	for _, p := range r.Spec.Pools {
		if p.Name != poolName {
			continue
		}
		if p.MacOS() || p.Isolated() {
			return "", ""
		}
		return r.Options.RegistryPull.PullConfig(poolImages(p))
	}
	return "", ""
}

// poolImages are the images a shared Linux pool's VMs pull: its runner image and whatever its
// job environments may name.
func poolImages(p Pool) []string {
	runner := p.RunnerImage
	if runner == "" {
		runner = dispatch.DefaultRunnerImage
	}
	images := []string{runner}
	if p.Environments != nil {
		images = append(images, p.Environments.Allow...)
	}
	return images
}

// enrolNonce is a fresh random value for one enrolment exec. It is not a secret: it only proves
// that the guest script itself ran to its end, since nothing but stdin carries it.
func enrolNonce() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("enrolment nonce: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// confirmsEnrolment reports whether out has the guest script's last line for this nonce, as a
// line of its own.
func confirmsEnrolment(out, nonce string) bool {
	want := enrolledLine + " " + nonce
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimRight(line, "\r") == want {
			return true
		}
	}
	return false
}

// enrolGuestScript runs as root in the VM (sudo -n, which logs its argv: there is nothing secret
// in it) and reads everything secret from stdin. It writes the certificate and key into the TLS
// directory nomadTLSScript made, the introduction token where the Nomad client looks for it on
// first registration, and the enrolled marker last, which lets the startup script restart Nomad.
// On a renewal, the marker is there already: Nomad reloads its TLS files on SIGHUP and reconnects
// with the new certificate.
var enrolGuestScript = `set -eu
umask 077
if [ "$(uname -s)" = "Darwin" ]; then
  grove_nomad_tls=/usr/local/etc/nomad.d/tls
else
  grove_nomad_tls=/etc/nomad.d/tls
fi
grove_intro=/opt/nomad/data/client/intro_token.jwt
IFS= read -r grove_header
if [ "$grove_header" != "` + enrolPayloadHeader + `" ]; then
  echo "grove: unknown enrolment payload" >&2
  exit 2
fi
IFS= read -r grove_nonce
case "$grove_nonce" in
  ""|*[!0-9a-f]*)
    echo "grove: enrolment payload has no nonce" >&2
    exit 2
    ;;
esac
IFS= read -r grove_token
IFS= read -r grove_registry
mkdir -p "$grove_nomad_tls"
chmod 0700 "$grove_nomad_tls"
cat >"$grove_nomad_tls/.enrol"
sed -n '/^-----BEGIN CERTIFICATE-----$/,/^-----END CERTIFICATE-----$/p' "$grove_nomad_tls/.enrol" >"$grove_nomad_tls/.node.pem"
sed -n '/^-----BEGIN EC PRIVATE KEY-----$/,/^-----END EC PRIVATE KEY-----$/p' "$grove_nomad_tls/.enrol" >"$grove_nomad_tls/.node-key.pem"
rm -f "$grove_nomad_tls/.enrol"
if [ ! -s "$grove_nomad_tls/.node.pem" ] || [ ! -s "$grove_nomad_tls/.node-key.pem" ]; then
  rm -f "$grove_nomad_tls/.node.pem" "$grove_nomad_tls/.node-key.pem"
  echo "grove: enrolment payload has no certificate and key" >&2
  exit 2
fi
if [ -n "$grove_token" ]; then
  mkdir -p "$(dirname "$grove_intro")"
  printf '%s' "$grove_token" >"$grove_intro.new"
  mv -f "$grove_intro.new" "$grove_intro"
fi
if [ -n "$grove_registry" ]; then
  # The docker login Nomad's docker driver pulls images with (plugin "docker" auth.config). Root
  # only, written whole and renamed into place, before the enrolled marker lets Nomad start.
  grove_registry_dir=/etc/grove/registry
  mkdir -p "$grove_registry_dir"
  chmod 0700 "$grove_registry_dir"
  printf '%s' "$grove_registry" | base64 -d >"$grove_registry_dir/.config.json.new"
  if [ ! -s "$grove_registry_dir/.config.json.new" ]; then
    rm -f "$grove_registry_dir/.config.json.new"
    echo "grove: enrolment payload has an unreadable registry login" >&2
    exit 2
  fi
  chmod 0600 "$grove_registry_dir/.config.json.new"
  mv -f "$grove_registry_dir/.config.json.new" "$grove_registry_dir/config.json"
fi
` + nomadRelayGuestScript + `
` + nomadRelayMacGuestScript + `
mv -f "$grove_nomad_tls/.node-key.pem" "$grove_nomad_tls/node-key.pem"
mv -f "$grove_nomad_tls/.node.pem" "$grove_nomad_tls/node.pem"
if [ -f "$grove_nomad_tls/enrolled" ]; then
  pkill -HUP -x nomad || true
fi
touch "$grove_nomad_tls/enrolled"
` + nomadSaidGuestScript + `
echo "` + enrolledLine + ` $grove_nonce"
`

// nomadRelayGuestScript, part of enrolGuestScript, sends a Linux guest's Nomad RPC through its
// worker's broker (broker.NomadRelay) once the broker says it relays: a NAT rule in the guest's
// own OUTPUT chain turns every connection the guest makes to port 4647 into one to the broker's
// port on its gateway, which carries it, still under the client's mutual TLS, to the control
// plane. A Mac whose network takes only its own connections to the control plane (a Tailscale
// that doesn't carry vmnet's NAT) then still gets its VMs into Nomad. It covers port 4647 to any
// address because the Nomad client replaces its configured servers with the addresses the servers
// advertise. Jobs' containers are forwarded, not OUTPUT, so the rule never touches their traffic.
// Idempotent: enrolment runs again on every renewal, and the rule goes in once. A broker that
// doesn't answer the marker leaves the guest dialing the control plane directly, as before.
var nomadRelayGuestScript = strings.NewReplacer(
	"@PORT@", strconv.Itoa(broker.Port),
	"@MARKER@", broker.NomadRelayMarker,
	"@RPC@", strconv.Itoa(broker.NomadRPCPort),
).Replace(`if [ "$(uname -s)" = "Linux" ]; then
  grove_gateway=$(ip -4 route show default 2>/dev/null | awk '$1 == "default" && $2 == "via" { print $3; exit }')
  case "$grove_gateway" in
    "" | *[!0-9.]*) grove_gateway="" ;;
  esac
  if [ -n "$grove_gateway" ] &&
    [ "$(curl -fsS --noproxy '*' --max-time 5 --max-filesize 64 "http://$grove_gateway:@PORT@/nomad-relay" 2>/dev/null)" = "@MARKER@" ]; then
    if ! iptables -w -t nat -C OUTPUT -p tcp ! -d 127.0.0.0/8 --dport @RPC@ -j DNAT --to-destination "$grove_gateway:@PORT@" 2>/dev/null; then
      iptables -w -t nat -I OUTPUT 1 -p tcp ! -d 127.0.0.0/8 --dport @RPC@ -j DNAT --to-destination "$grove_gateway:@PORT@" ||
        echo "grove: could not route Nomad RPC through the worker's broker" >&2
    fi
  fi
fi`)

// nomadRPCPlaceholder is where enrolGuestScript takes the control plane's Nomad RPC IP.
const nomadRPCPlaceholder = "@GROVE_NOMAD_RPC_IP@"

// enrolScriptFor is enrolGuestScript for a control plane whose Nomad RPC listener is rpc
// (ip:4647). Only an IPv4 address on the one port the broker relays goes into the script; with
// anything else a macOS guest keeps dialing directly.
func enrolScriptFor(rpc string) string {
	ip := ""
	if ap, err := netip.ParseAddrPort(rpc); err == nil && ap.Addr().Is4() && int(ap.Port()) == broker.NomadRPCPort &&
		!ap.Addr().IsLoopback() && !ap.Addr().IsUnspecified() {
		ip = ap.Addr().String()
	}
	return strings.ReplaceAll(enrolGuestScript, nomadRPCPlaceholder, ip)
}

// nomadRelayMacGuestScript is nomadRelayGuestScript for a macOS guest, whose pf can't send the
// guest's own connections to another host. The guest takes the control plane's Nomad address on
// its own loopback, where launchd listens on 4647 and hands each connection to one
// `nc <gateway> <broker port>`, run as nobody: the broker relays it, still under the client's
// mutual TLS. Only Apple's own binaries run. It is set up only when the broker answers the relay
// marker and a direct connection fails, so a Mac that carries its VMs' traffic is left alone, and
// once: a rerun finds the plist. Jobs gain nothing: the pf fence blocks the job users from tailnet
// and private addresses on every interface, loopback included. The alias doesn't outlive a reboot,
// and neither does the VM: Orchard restarts one onto a fresh clone, which is enrolled again.
var nomadRelayMacGuestScript = strings.NewReplacer(
	"@PORT@", strconv.Itoa(broker.Port),
	"@MARKER@", broker.NomadRelayMarker,
	"@RPC@", strconv.Itoa(broker.NomadRPCPort),
	"@IP@", nomadRPCPlaceholder,
).Replace(`if [ "$(uname -s)" = "Darwin" ]; then
  grove_rpc_ip="@IP@"
  grove_relay_plist=/Library/LaunchDaemons/com.grove.nomad-relay.plist
  grove_gateway=$(route -n get default 2>/dev/null | awk '$1 == "gateway:" { print $2; exit }') || grove_gateway=""
  case "$grove_gateway" in
    "" | *[!0-9.]*) grove_gateway="" ;;
  esac
  if [ -n "$grove_rpc_ip" ] && [ -n "$grove_gateway" ] && [ ! -f "$grove_relay_plist" ] &&
    [ "$(curl -fsS --noproxy '*' --max-time 5 --max-filesize 64 "http://$grove_gateway:@PORT@/nomad-relay" 2>/dev/null)" = "@MARKER@" ] &&
    ! nc -z -G 5 "$grove_rpc_ip" @RPC@ >/dev/null 2>&1; then
    cat >"$grove_relay_plist.new" <<GROVE_RELAY_PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>com.grove.nomad-relay</string>
  <key>UserName</key><string>nobody</string>
  <key>ProgramArguments</key><array><string>/usr/bin/nc</string><string>$grove_gateway</string><string>@PORT@</string></array>
  <key>inetdCompatibility</key><dict><key>Wait</key><false/></dict>
  <key>Sockets</key><dict><key>Listeners</key><dict>
    <key>SockNodeName</key><string>$grove_rpc_ip</string>
    <key>SockServiceName</key><string>@RPC@</string>
    <key>SockType</key><string>stream</string>
  </dict></dict>
</dict>
</plist>
GROVE_RELAY_PLIST
    chmod 0644 "$grove_relay_plist.new"
    if ifconfig lo0 alias "$grove_rpc_ip/32" && mv -f "$grove_relay_plist.new" "$grove_relay_plist" &&
      launchctl bootstrap system "$grove_relay_plist"; then
      :
    else
      # Undone whole, so the next enrolment tries again and the guest meanwhile dials directly.
      rm -f "$grove_relay_plist.new" "$grove_relay_plist"
      ifconfig lo0 -alias "$grove_rpc_ip" 2>/dev/null || true
      echo "grove: could not route Nomad RPC through the worker's broker" >&2
    fi
  fi
fi`)

// nomadSaidLine starts the line enrolGuestScript prints with the last error or warning the guest's
// Nomad client logged this boot.
const nomadSaidLine = "grove: nomad said "

// nomadSaidGuestScript, part of enrolGuestScript, prints the last error or warning the Linux
// guest's Nomad client logged this boot (a client that can't reach its servers says why, e.g.
// "dial tcp 100.101.229.60:4647: i/o timeout"), so the panel can say why a VM never joined. It
// never fails the enrolment.
var nomadSaidGuestScript = `if [ "$(uname -s)" = "Linux" ]; then
  grove_nomad_said=$(journalctl -u nomad -b --no-pager -n 500 -o cat 2>/dev/null | grep -E '\[(ERROR|WARN)\]' | tail -n 1) || grove_nomad_said=""
  if [ -n "$grove_nomad_said" ]; then
    printf '` + nomadSaidLine + `%s\n' "$grove_nomad_said"
  fi
fi`

// maxNomadSaid caps the line nomadSaid keeps.
const maxNomadSaid = 300

// nomadSaid is the Nomad client's line from an enrolment's output, printable ASCII only and at
// most maxNomadSaid bytes; "" when it printed none. The VM wrote it, so it is shown as the VM's
// words, never interpreted.
func nomadSaid(out string) string {
	said := ""
	for _, line := range strings.Split(out, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), nomadSaidLine); ok {
			said = rest
		}
	}
	var b strings.Builder
	for _, r := range said {
		if b.Len() >= maxNomadSaid {
			break
		}
		if r >= 0x20 && r < 0x7f {
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}
