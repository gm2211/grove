package fleet

import (
	"fmt"
	"slices"
	"strings"

	"github.com/gm2211/grove/internal/broker"
	"github.com/gm2211/grove/internal/orchard"
)

// Network modes for Pool.Network.
const (
	NetworkShared   = "shared"
	NetworkIsolated = "isolated"
)

// softnetBlockHost refuses connections an isolated guest opens to its host Mac. Softnet's default
// policy allows the host (the vmnet gateway) on purpose, which would leave every host service
// listening on all interfaces reachable from a job. Blocking only the "out" direction keeps
// host-initiated replies possible. Grove uses the guest agent for control.
// Directional rules need Softnet 0.22.0 or newer.
const softnetBlockHost = "out @host"
const softnetBlockAll = "out 0.0.0.0/0"

// IsolatedSoftnetBlock returns the exact offline policy for an isolated VM.
// Replies to host-initiated control connections remain available.
func IsolatedSoftnetBlock() []string {
	return []string{softnetBlockHost, softnetBlockAll}
}

// isolatedDNSServers replace the DHCP-provided resolver, which is the host Mac: unreachable once
// softnetBlockHost applies, and on a shared guest a host service no job should reach. nomad/jobs'
// dns_servers name the same two for job containers.
var isolatedDNSServers = []string{"1.1.1.1", "8.8.8.8"}

// Isolated defaults VM pools to isolation. Cloud machines have no VM boundary.
func (p Pool) Isolated() bool { return !p.CloudNodes() && p.Network != NetworkShared }

// isolationProblem explains why grove can't build VMs for pool, or returns "" when it can. Every
// pool can be sealed today: a Linux VM's jobs run in containers, a macOS VM's as plain processes
// of its job user, one job per VM (see internal/sandbox). Plan still reports a problem here as
// Plan.Blocked, should a pool ever ask for isolation grove can't provide.
func isolationProblem(pool Pool) string {
	return ""
}

// IsolatedVM checks the observed Orchard spec against the complete offline VM policy.
// Missing integration flags and any unrecognized network policy fail closed. This is a
// configuration admission check, not evidence that the hypervisor enforces the policy.
func IsolatedVM(vm orchard.VM) bool {
	return vm.Labels[WorkerLabelOffline] == WorkerOfflineVersion && vm.Headless && vm.NoClipboard && vm.NoAudio && !vm.Nested &&
		len(vm.HostDirs) == 0 && vm.Bridged == "" && len(vm.SoftnetAllow) == 0 &&
		vm.Softnet && slices.Equal(vm.SoftnetBlock, IsolatedSoftnetBlock())
}

// sealedStartupScript renders the generated part of a network: isolated (sealed) guest's startup
// script, which replaces the shared pools' Nomad and Tailscale setup entirely. The macos pool gets
// sealedMacOSStartupScript.
func sealedStartupScript(pool Pool) string {
	if pool.MacOS() {
		return sealedMacOSStartupScript()
	}
	return strings.NewReplacer(
		"@GROVE_PRIV@", strings.TrimSuffix(grovePrivFunc, "\n"),
		"@RESOLV_CONF@", "nameserver 127.0.0.1",
		"@EGRESS_FENCE_SCRIPT@", strings.TrimSuffix(egressFenceScript, "\n"),
		"@EGRESS_FENCE_DROPIN@", strings.TrimSuffix(egressFenceDockerDropIn, "\n"),
	).Replace(sealedStartupScriptTemplate)
}

// sealedMacOSStartupScript is sealedStartupScript for a macOS guest.
func sealedMacOSStartupScript() string {
	return strings.NewReplacer(
		"@GROVE_PRIV@", strings.TrimSuffix(grovePrivFunc, "\n"),
		"@PUBLIC_DNS@", strings.TrimSuffix(macosDNSScript("127.0.0.1"), "\n"),
		"@JOB_USER@", strings.TrimSuffix(macosJobUserScript, "\n"),
		"@LOCKDOWN@", strings.TrimSuffix(MacOSPAMCheck+macosAuthorizationScript, "\n"),
		"@SSH_FENCE@", strings.TrimSuffix(macosPFInstall(sealedMacOSFenceRules, macosFenceLoader(false)), "\n"),
	).Replace(sealedMacOSStartupScriptTemplate)
}

// grovePrivFunc runs a command as root: directly when the script already is, else via sudo.
const grovePrivFunc = `grove_priv() {
  if [ "$(id -u)" -eq 0 ]; then
    "$@"
  else
    sudo -n "$@"
  fi
}
`

// SealedDrainingMarker tells grove's job runners (internal/sandbox) to place no new job in a
// Linux VM whose shutdown script has started; they check for it right before creating a job's
// container. SealedDrainingMarkerMacOS is the same marker in a macOS VM, which has no /run; the
// runner also sets it itself once a macOS VM's one job is over.
const (
	SealedDrainingMarker      = "/run/grove-draining"
	SealedDrainingMarkerMacOS = "/private/var/run/grove-draining"
)

const sealedStartupScriptTemplate = `# --- network: isolated (sealed) ---
# Softnet blocks guest-initiated traffic. Orchard initiates management operations. It runs no Nomad client and holds no
# credential for anything at home: grove's control plane drives each job from outside, pushing
# the job into a fresh container here, polling it and pulling its results back out (see
# docs/OPERATIONS.md "Isolating a pool's network").
if [ "$(uname -s)" != "Linux" ]; then
  echo "grove: network: isolated is only supported on Linux guests" >&2
  exit 1
fi

@GROVE_PRIV@

# The image's Nomad client and Tailscale would try to reach home; they stay off here.
for grove_unit in nomad.service tailscaled.service; do
  grove_priv systemctl disable --now "$grove_unit" >/dev/null 2>&1 || true
done
grove_priv rm -f ` + SealedDrainingMarker + `

# DHCP names the host Mac as the DNS server, and Softnet blocks the host. A plain file rather
# than systemd-resolved's stub is also what Docker copies into job containers.
grove_priv rm -f /etc/resolv.conf
grove_priv tee /etc/resolv.conf >/dev/null <<'GROVE_RESOLV_CONF'
@RESOLV_CONF@
GROVE_RESOLV_CONF

# The fence runs every time Docker starts (Docker refuses to start if it fails), and right now
# for the Docker that is already running.
grove_priv mkdir -p /usr/local/sbin /etc/systemd/system/docker.service.d
grove_priv tee /usr/local/sbin/grove-egress-fence >/dev/null <<'GROVE_EGRESS_FENCE'
@EGRESS_FENCE_SCRIPT@
GROVE_EGRESS_FENCE
grove_priv chmod 0755 /usr/local/sbin/grove-egress-fence
grove_priv tee /etc/systemd/system/docker.service.d/grove-egress-fence.conf >/dev/null <<'GROVE_EGRESS_FENCE_DROPIN'
@EGRESS_FENCE_DROPIN@
GROVE_EGRESS_FENCE_DROPIN
grove_priv systemctl daemon-reload
grove_priv /usr/local/sbin/grove-egress-fence
grove_priv systemctl enable --now docker.service
`

// sealedShutdownScriptBody stops new jobs from landing in the VM, then waits (until
// grove_deadline, set by the caller) for the jobs still running in it to finish: their runners on
// the control plane collect each one's output and remove its container.
const sealedShutdownScriptBody = grovePrivFunc + `
grove_priv touch ` + SealedDrainingMarker + `
while [ "$(date +%s)" -lt "$grove_deadline" ]; do
  grove_remaining=$(grove_priv docker ps --quiet --filter label=grove.alloc 2>/dev/null | wc -l | tr -d ' ')
  if [ "$grove_remaining" = "0" ]; then
    break
  fi
  sleep 10
done
`

// sealedMacOSShutdownScriptBody is sealedShutdownScriptBody for a macOS VM, whose job runs as a
// process tree of the job user rather than in a container: it waits until that user runs nothing.
// The runner normally ends and kills the job (and deletes the VM) before this runs.
const sealedMacOSShutdownScriptBody = grovePrivFunc + `
grove_priv touch ` + SealedDrainingMarkerMacOS + `
while [ "$(date +%s)" -lt "$grove_deadline" ]; do
  if ! pgrep -U ` + MacOSJobUser + ` >/dev/null 2>&1; then
    break
  fi
  sleep 10
done
`

// sealedMacOSStartupScriptTemplate is the macOS counterpart of sealedStartupScriptTemplate. The
// guest's services are launchd jobs: the image's Nomad client (com.grove.nomad, see
// nomadRestartScript) and Tailscale's daemon (homebrew.mxcl.tailscale, which `brew services`
// installed). Each is disabled, so launchd doesn't load it again at the next boot, and booted out,
// which stops it now; either may be absent.
const sealedMacOSStartupScriptTemplate = `# --- network: isolated (sealed, macOS) ---
# Softnet blocks guest-initiated traffic. Orchard initiates management operations. It runs no Nomad client and holds no
# credential for anything at home: grove's control plane drives its one job from outside, as the
# unprivileged job user, then deletes the VM (see docs/OPERATIONS.md "Isolating a pool's
# network").
if [ "$(uname -s)" != "Darwin" ]; then
  echo "grove: this pool's sealed setup is for macOS guests" >&2
  exit 1
fi

@GROVE_PRIV@

# The image's Nomad client and Tailscale would try to reach home; they stay off here.
for grove_service in com.grove.nomad homebrew.mxcl.tailscale; do
  grove_priv launchctl disable "system/$grove_service" >/dev/null 2>&1 || true
  grove_priv launchctl bootout "system/$grove_service" >/dev/null 2>&1 || true
done
grove_priv pkill -x nomad >/dev/null 2>&1 || true
grove_priv pkill -x tailscaled >/dev/null 2>&1 || true
grove_priv rm -f ` + SealedDrainingMarkerMacOS + `

# DHCP names the host Mac as the DNS server, and Softnet blocks the host.
@PUBLIC_DNS@

@JOB_USER@

@LOCKDOWN@

# Block all outbound job sockets and off-VM traffic, including resolver traffic.
@SSH_FENCE@
`

// egressFenceScript is installed in isolated guests as /usr/local/sbin/grove-egress-fence. It is
// idempotent: it rebuilds grove's own chains from scratch and adds each jump only once.
//
// Sealed guests have no reason to forward traffic, even on a Docker bridge.
// Containers also start with --network none. The INPUT fence protects the guest.
var egressFenceScript = strings.Replace(egressFenceTemplate, "@BROKER_EXCEPTION@\n", "iptables -w -A GROVE-EGRESS -j DROP\n", 1)

const egressFenceTemplate = `#!/bin/sh
# Installed by grove's fleet startup script for pools with network: isolated, and re-run before
# every Docker start (see /etc/systemd/system/docker.service.d/grove-egress-fence.conf).
set -eu

iptables -w -N GROVE-EGRESS 2>/dev/null || true
iptables -w -F GROVE-EGRESS
iptables -w -A GROVE-EGRESS -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN
iptables -w -A GROVE-EGRESS -o docker0 -j DROP
iptables -w -A GROVE-EGRESS -o br-+ -j DROP
@BROKER_EXCEPTION@
for grove_cidr in 10.0.0.0/8 100.64.0.0/10 169.254.0.0/16 172.16.0.0/12 192.168.0.0/16; do
  iptables -w -A GROVE-EGRESS -d "$grove_cidr" -j REJECT --reject-with icmp-admin-prohibited
done
iptables -w -N DOCKER-USER 2>/dev/null || true
iptables -w -C DOCKER-USER -j GROVE-EGRESS 2>/dev/null || iptables -w -I DOCKER-USER 1 -j GROVE-EGRESS

iptables -w -N GROVE-INGRESS 2>/dev/null || true
iptables -w -F GROVE-INGRESS
iptables -w -A GROVE-INGRESS -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN
iptables -w -A GROVE-INGRESS -i docker0 -j DROP
iptables -w -A GROVE-INGRESS -i br-+ -j DROP
iptables -w -C INPUT -j GROVE-INGRESS 2>/dev/null || iptables -w -I INPUT 1 -j GROVE-INGRESS
`

// egressFenceDockerDropIn makes Docker run egressFenceScript before every start. A rebooted guest's
// Docker comes back, and grove can place a job in it, before Orchard reruns the startup script, so
// the fence can't wait for that; and if the fence fails, Docker (and so every job) stays down.
const egressFenceDockerDropIn = `# Installed by grove's fleet startup script for pools with network: isolated.
[Service]
ExecStartPre=/usr/local/sbin/grove-egress-fence
`

// homeFenceScript renders the part of a shared pool's startup script that keeps its jobs off home:
// they reach the public internet, but not private, tailnet (CGNAT) or link-local addresses, so not
// the LAN, the host Mac, the control plane or any tailnet device. It filters only job traffic: the
// VM's own Nomad client and Tailscale are untouched. On Linux jobs are containers, fenced in
// DOCKER-USER exactly as a sealed guest's are, and resolve through public resolvers (dns_servers in
// nomad/jobs). On macOS jobs are processes of the job user, fenced by a pf anchor matching that
// user, and the guest resolves through public resolvers.
func homeFenceScript(pool Pool) string {
	if pool.MacOS() {
		return strings.NewReplacer(
			"@PUBLIC_DNS@", strings.TrimSuffix(macosPublicDNSScript, "\n"),
			"@PF_INSTALL@", strings.TrimSuffix(macosPFInstall(macosHomeFenceRules, macosHomeFenceLoader), "\n"),
			"@SOURCE_USER@", strings.TrimSuffix(macosSourceUserScript, "\n"),
			"@TOOLCHAIN_USER@", strings.TrimSuffix(macosToolchainUserScript, "\n"),
		).Replace(macosHomeFenceTemplate)
	}
	return strings.NewReplacer(
		"@EGRESS_FENCE_SCRIPT@", strings.TrimSuffix(sharedEgressFenceScript(), "\n"),
		"@EGRESS_FENCE_DROPIN@", strings.TrimSuffix(sharedEgressFenceDropIn, "\n"),
	).Replace(linuxHomeFenceTemplate)
}

// sharedEgressFenceScript is egressFenceScript for a shared pool, with one exception ahead of the
// rejects: TCP to the default gateway's broker.Port, the host's credential broker, which listens
// only there. A sealed VM's Softnet fence can't filter by port, so a sealed VM reaches no host
// port at all, the broker's included. The gateway is
// read every time the fence runs (it is whatever DHCP handed out this boot); with no IPv4 default
// route there is no exception, and jobs simply can't reach the broker. A shared guest's resolver
// is usually its host Mac too, and there is no exception for it: job containers get public
// resolvers instead (dns_servers in nomad/jobs).
func sharedEgressFenceScript() string {
	return strings.NewReplacer(
		"for pools with network: isolated", "for shared pools",
		"@BROKER_EXCEPTION@\n", linuxBrokerException,
	).Replace(egressFenceTemplate)
}

var linuxBrokerException = `grove_gateway=$(ip -4 route show default 2>/dev/null | awk '$1 == "default" && $2 == "via" { print $3; exit }')
case "$grove_gateway" in
  "" | *[!0-9.]*) ;;
  *) iptables -w -A GROVE-EGRESS -d "$grove_gateway/32" -p tcp --dport ` + fmt.Sprint(broker.Port) + ` -j RETURN ;;
esac
`

const sharedEgressFenceDropIn = `# Installed by grove's fleet startup script for shared pools.
[Service]
ExecStartPre=/usr/local/sbin/grove-egress-fence
`

const linuxHomeFenceTemplate = `# --- jobs reach the internet, not home ---
# Job containers may not open connections to private, tailnet or link-local addresses, except TCP
# to the host's credential broker on the default gateway; this VM's own Nomad client and Tailscale
# are not affected. The fence runs before every Docker start
# (Docker refuses to start if it fails), and right now for the Docker that is already running.
grove_priv mkdir -p /usr/local/sbin /etc/systemd/system/docker.service.d
grove_priv tee /usr/local/sbin/grove-egress-fence >/dev/null <<'GROVE_EGRESS_FENCE'
@EGRESS_FENCE_SCRIPT@
GROVE_EGRESS_FENCE
grove_priv chmod 0755 /usr/local/sbin/grove-egress-fence
grove_priv tee /etc/systemd/system/docker.service.d/grove-egress-fence.conf >/dev/null <<'GROVE_EGRESS_FENCE_DROPIN'
@EGRESS_FENCE_DROPIN@
GROVE_EGRESS_FENCE_DROPIN
grove_priv systemctl daemon-reload
grove_priv /bin/sh -s <<'GROVE_EGRESS_FENCE_NOW'
@EGRESS_FENCE_SCRIPT@
GROVE_EGRESS_FENCE_NOW
`

// macosHomeFenceRules is the pf anchor that fences the job user. pf can match a socket's owner
// only for TCP and UDP, which is all a job can open without root. There is no DNS exception: the
// guest resolves through public resolvers (macosPublicDNSScript), never its host Mac.
//
// It also keeps both users off SSH anywhere, the VM itself included: an SSH login as admin is the
// one way a process without root could use admin's password, should it ever learn it.
var macosHomeFenceRules = `grove_home = "{ 10.0.0.0/8, 100.64.0.0/10, 169.254.0.0/16, 172.16.0.0/12, 192.168.0.0/16, fc00::/7, fe80::/10 }"
block return out quick proto { tcp, udp } from any to $grove_home user { ` + MacOSJobUser + `, ` + MacOSSourceUser + `, ` + MacOSToolchainUser + ` }
` + macosSSHBlockRule(MacOSJobUser, MacOSSourceUser, MacOSToolchainUser)

// macosSSHBlockRule is the pf rule that keeps users off SSH (TCP port 22), to any address.
func macosSSHBlockRule(users ...string) string {
	return "block return out quick proto tcp from any to any port 22 user { " + strings.Join(users, ", ") + " }\n"
}

// The job user cannot open TCP or UDP sockets even on loopback. Other
// processes, including system resolvers, cannot originate off-VM traffic.
// PF state preserves replies to management connections opened from outside.
var sealedMacOSFenceRules = `block return out quick proto { tcp, udp } from any to any user ` + MacOSJobUser + `
block drop out quick on ! lo0 all
`

// macosPublicDNSScript points every network service of a macOS guest at isolatedDNSServers instead
// of the DHCP-provided resolver, which is the host Mac. A job's lookups go through mDNSResponder
// (root, so past the pf fence), which would otherwise relay them to the host. The first line of
// the listing is a legend; a leading * marks a disabled service.
var macosPublicDNSScript = macosDNSScript(strings.Join(isolatedDNSServers, " "))

func macosDNSScript(servers string) string {
	return `grove_dns_services=$(networksetup -listallnetworkservices | sed -e 1d -e 's/^\*//')
printf '%s\n' "$grove_dns_services" | while IFS= read -r grove_dns_service; do
  [ -n "$grove_dns_service" ] || continue
  grove_priv networksetup -setdnsservers "$grove_dns_service" ` + servers + `
done
grove_priv dscacheutil -flushcache >/dev/null 2>&1 || true
grove_priv killall -HUP mDNSResponder >/dev/null 2>&1 || true
`
}

// MacOSSourceUser is the unprivileged account a macOS job's "source" task runs git as
// (nomad/jobs/*.nomad.hcl): the task itself must be root to hide the clone token from the job, and
// root can't be fenced, since the VM's Nomad client is root too.
const MacOSSourceUser = "_grovesrc"

// macosSourceUserScript creates MacOSSourceUser: hidden, no password, no shell, no home.
const macosSourceUserScript = `if ! dscl . -read /Groups/` + MacOSSourceUser + ` >/dev/null 2>&1; then
  grove_priv dscl . -create /Groups/` + MacOSSourceUser + `
  grove_priv dscl . -create /Groups/` + MacOSSourceUser + ` PrimaryGroupID 7461
  grove_priv dscl . -create /Groups/` + MacOSSourceUser + ` Password '*'
fi
if ! dscl . -read /Users/` + MacOSSourceUser + ` >/dev/null 2>&1; then
  grove_priv dscl . -create /Users/` + MacOSSourceUser + `
  grove_priv dscl . -create /Users/` + MacOSSourceUser + ` UniqueID 7461
  grove_priv dscl . -create /Users/` + MacOSSourceUser + ` PrimaryGroupID 7461
  grove_priv dscl . -create /Users/` + MacOSSourceUser + ` UserShell /usr/bin/false
  grove_priv dscl . -create /Users/` + MacOSSourceUser + ` NFSHomeDirectory /var/empty
  grove_priv dscl . -create /Users/` + MacOSSourceUser + ` RealName "grove source"
  grove_priv dscl . -create /Users/` + MacOSSourceUser + ` Password '*'
  grove_priv dscl . -create /Users/` + MacOSSourceUser + ` IsHidden 1
fi
`

// macosFenceLoader loads /etc/pf.conf (whose anchor "com.apple/*" is the hook grove's anchor
// hangs from), then grove's anchor, then enables pf, and fails unless the anchor's rules are live.
// The startup script runs it inline (so a failure stops the script before Nomad takes work), and a
// LaunchDaemon reruns it at every boot.
//
// withBroker (shared pools) lets the job user and the clone's git user (MacOSSourceUser, whose
// clone credential is a placeholder only the broker can use), and no one else, reach the default
// gateway's broker.Port ahead of the fence: the host's credential broker. The gateway is read when the
// anchor loads (at boot it waits up to a minute for DHCP); with none there is no exception, and
// jobs can't reach the broker. A sealed guest can't reach its host at all, so it gets no exception.
func macosFenceLoader(withBroker bool) string {
	gateway, pass := "", ""
	if withBroker {
		gateway = `grove_gateway=""
grove_waited=0
while :; do
  grove_gateway=$(route -n get default 2>/dev/null | awk '$1 == "gateway:" { print $2; exit }')
  case "$grove_gateway" in
    "" | *[!0-9.]*) grove_gateway="" ;;
    *) break ;;
  esac
  [ "$grove_waited" -lt 60 ] || break
  grove_waited=$((grove_waited + 1))
  sleep 1
done
`
		pass = `  if [ -n "$grove_gateway" ]; then
    printf 'pass out quick proto tcp from any to %s port ` + fmt.Sprint(broker.Port) + ` user ` + MacOSJobUser + `\n' "$grove_gateway"
    printf 'pass out quick proto tcp from any to %s port ` + fmt.Sprint(broker.Port) + ` user ` + MacOSSourceUser + `\n' "$grove_gateway"
  fi
`
	}
	return `#!/bin/sh
# Installed by grove's fleet startup script for macOS guests.
set -eu
` + gateway + `pfctl -q -f /etc/pf.conf
{
` + pass + `  cat /usr/local/etc/grove/pf-jobs.conf
} | pfctl -q -a com.apple/grove-jobs -f -
pfctl -q -E >/dev/null 2>&1 || pfctl -q -e >/dev/null 2>&1 || true
pfctl -q -a com.apple/grove-jobs -s rules | grep -q 'user'
pfctl -s info 2>/dev/null | grep -q 'Status: Enabled'
`
}

// macosHomeFenceLoader is a shared macOS guest's loader.
var macosHomeFenceLoader = macosFenceLoader(true)

// macosPFInstall renders the part of a macOS startup script that installs a pf anchor's rules and
// loader, a LaunchDaemon that reloads it at every boot, and loads it now.
func macosPFInstall(rules, loader string) string {
	return strings.NewReplacer(
		"@PF_RULES@", strings.TrimSuffix(rules, "\n"),
		"@PF_LOADER@", strings.TrimSuffix(loader, "\n"),
	).Replace(macosPFInstallTemplate)
}

const macosHomeFenceTemplate = `# --- jobs reach the internet, not home ---
# Processes of the job user, and of the users each job's clone and toolchain install run as, may not open connections to
# private, tailnet or link-local addresses (the job user may reach the host's credential broker on
# the default gateway, and nothing else there); this VM's own Nomad client and Tailscale are not
# affected. Name lookups go to public resolvers, not the host Mac.
@PUBLIC_DNS@
@SOURCE_USER@
@TOOLCHAIN_USER@
@PF_INSTALL@
`

const macosPFInstallTemplate = `grove_priv mkdir -p /usr/local/etc/grove /usr/local/sbin
grove_priv tee /usr/local/etc/grove/pf-jobs.conf >/dev/null <<'GROVE_PF_JOBS'
@PF_RULES@
GROVE_PF_JOBS
grove_priv tee /usr/local/sbin/grove-pf-jobs >/dev/null <<'GROVE_PF_LOADER'
@PF_LOADER@
GROVE_PF_LOADER
grove_priv chmod 0755 /usr/local/sbin/grove-pf-jobs
grove_priv tee /Library/LaunchDaemons/com.grove.pf-jobs.plist >/dev/null <<'GROVE_PF_PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>com.grove.pf-jobs</string>
  <key>ProgramArguments</key><array><string>/usr/local/sbin/grove-pf-jobs</string></array>
  <key>RunAtLoad</key><true/>
</dict>
</plist>
GROVE_PF_PLIST
grove_priv /bin/sh -s <<'GROVE_PF_LOADER_NOW'
@PF_LOADER@
GROVE_PF_LOADER_NOW
`

// GPUNodeEgressFence is the egress fence script a GPU node (internal/install gpunode.go) installs
// at /usr/local/sbin/grove-egress-fence and runs before every Docker start: a Linux VM's fence
// with no broker exception, since a GPU node runs no broker.
func GPUNodeEgressFence() string {
	return strings.NewReplacer(
		"Installed by grove's fleet startup script for pools with network: isolated, and re-run before\n# every Docker start",
		"Installed by grove gpu-node install, and re-run before\n# every Docker start",
		"@BROKER_EXCEPTION@\n", "",
	).Replace(egressFenceTemplate)
}
