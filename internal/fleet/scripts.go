package fleet

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gm2211/grove/internal/broker"
)

// defaultShutdownTimeout is used when a Pool doesn't set ShutdownTimeout.
const defaultShutdownTimeout = 2*time.Hour + 30*time.Minute

// nomadDrainDeadline bounds how long Nomad itself waits for allocations to finish once told to
// drain, independent of grove's own poll loop below (which is bounded by ShutdownTimeout).
const nomadDrainDeadline = "2h"

// BuildStartupScript renders the guest StartupScript for a VM: it records which pool/worker/VM
// it belongs to (so the Nomad client inside can advertise it as node meta), keeps the VM off the
// tailnet, and restarts the Nomad client so the new meta takes effect. tailscaleAuthKey is
// ignored: no VM joins the tailnet any more. pool.StartupScript, if
// set, is appended verbatim after the generated part (see ARCHITECTURE.md → "Recycling").
func BuildStartupScript(pool Pool, worker, vmName, tailscaleAuthKey string) string {
	return buildStartupScript(pool, worker, vmName, Options{TailscaleAuthKey: tailscaleAuthKey})
}

// buildStartupScript is BuildStartupScript with the Reconciler's full Options. An isolated
// (sealed) pool's VMs get sealedStartupScript instead of any Nomad or Tailscale setup: they run no
// Nomad client and never join the tailnet.
func buildStartupScript(pool Pool, worker, vmName string, opts Options) string {
	return buildStartupScriptFor(pool, worker, vmName, opts, "")
}

// buildStartupScriptFor is buildStartupScript for a VM sharing the host Xcode of xcodeBuild
// (hostXcodeBuild), or none when it is "": only a VM that does gets the shared-Xcode setup and
// checks, and the Nomad restart that goes with it.
func buildStartupScriptFor(pool Pool, worker, vmName string, opts Options, xcodeBuild string) string {
	var b strings.Builder

	b.WriteString("#!/bin/sh\nset -eu\n\n")
	fmt.Fprintf(&b, "grove_pool=%s\n", shQuote(pool.Name))
	fmt.Fprintf(&b, "grove_host=%s\n", shQuote(worker))
	fmt.Fprintf(&b, "grove_vm=%s\n\n", shQuote(vmName))
	if needsGuestPasswordRotation(pool) {
		b.WriteString(guestPasswordScript)
		b.WriteString("\n")
	}
	if pool.Isolated() {
		b.WriteString(sealedStartupScript(pool))
		if pool.MacOS() && xcodeBuild != "" {
			// The shared Xcode check boots Nomad out itself and expects it to stay out, which it
			// does here: nothing brings it back. No components: a sealed VM has no broker to
			// download them through.
			b.WriteString("\n")
			b.WriteString(buildHostXcodeStartupScript(xcodeBuild, nil))
		}
		appendUserScript(&b, "pool.startupScript", pool.StartupScript)
		appendLoginShellExit(&b, pool)
		return b.String()
	}
	if xcodeBuild != "" {
		var components, platforms []string
		if pool.HostXcode != nil {
			components = pool.HostXcode.Components
			platforms = pool.HostXcode.Platforms
		}
		b.WriteString(buildHostXcodeStartupScript(xcodeBuild, components))
		b.WriteString(buildHostXcodePlatformsScript(platforms))
		b.WriteString("\n")
	}

	b.WriteString(nomadMetaScriptFor(pool, xcodeBuild))
	b.WriteString("\n")
	if opts.NodeTokens != nil {
		b.WriteString(nomadClientACLScript)
		b.WriteString("\n")
	}
	if opts.NodeTLS != nil {
		b.WriteString(nomadTLSScript(*opts.NodeTLS))
		b.WriteString("\n")
	}

	// A shared VM stays off the tailnet: its Nomad client reaches the control plane through the
	// host Mac's NAT (the host is on the tailnet), and no tailnet key goes into a VM spec.
	b.WriteString(tailscaleOffScript)
	b.WriteString("\n")

	if pool.MacOS() {
		b.WriteString(macosJobUserScript)
		b.WriteString("\n")
		b.WriteString(macosLockdownScript)
		b.WriteString("\n")
		// The image binds Nomad to loopback. Nomad rejects implicit loopback
		// advertisement, even for a client, so declare it before restarting.
		b.WriteString(macosNomadAdvertiseScript)
		b.WriteString("\n")
		writeNomadRPCConfig(&b, "/usr/local/etc/nomad.d", opts.NomadRPCAddress)
		writeNomadGCConfig(&b, "/usr/local/etc/nomad.d")
		b.WriteString(nomadClientReadinessScript)
		b.WriteString("\n")
	} else {
		writeNomadRPCConfig(&b, "/etc/nomad.d", opts.NomadRPCAddress)
		writeNomadGCConfig(&b, "/etc/nomad.d")
		b.WriteString(linuxDockerAuthScript)
		b.WriteString("\n")
	}

	// Before Nomad comes back with this VM's meta and can take a job.
	b.WriteString(homeFenceScript(pool))
	b.WriteString("\n")
	b.WriteString(brokerScript())
	b.WriteString("\n")
	if pool.MacOS() {
		// Through the broker just found, and before Nomad comes back.
		b.WriteString(macosFormalToolsScript())
		b.WriteString("\n")
	}

	if opts.NodeTLS != nil {
		b.WriteString(nomadEnrolWaitScript)
		b.WriteString("\n")
	}

	if xcodeBuild != "" {
		b.WriteString(nomadRestartWithHostXcodeScript)
	} else if pool.MacOS() {
		b.WriteString(nomadRestartScript)
	} else {
		b.WriteString(nomadRestartScriptV010)
	}

	appendUserScript(&b, "pool.startupScript", pool.StartupScript)
	appendLoginShellExit(&b, pool)

	return b.String()
}

// loginShellExitScript ends every Linux guest's startup script. Orchard runs a startup script by
// writing "set -e", the script and "exit" into a login shell over SSH, and on that exit bash runs
// ~/.bash_logout. Ubuntu's default one runs clear_console, which fails with no terminal, and with
// -e still on, bash then exits 1: a script that finished counts as a failed VM, which Orchard
// restarts onto a fresh clone of the image. By this line everything above has succeeded (an
// explicit exit 1 keeps its status), so errexit has nothing left to guard. macOS guests' admin
// shell is zsh, which has no such file, so their scripts (and specs) stay as they are.
const loginShellExitScript = `
# Orchard's login shell runs ~/.bash_logout after this line; its failure must not fail the VM.
set +e
`

func appendLoginShellExit(b *strings.Builder, pool Pool) {
	if !pool.MacOS() {
		b.WriteString(loginShellExitScript)
	}
}

// writeNomadRPCConfig points the guest's Nomad client at the control plane's RPC listener, an
// address it reaches through its host Mac's NAT.
func writeNomadRPCConfig(b *strings.Builder, dir, address string) {
	if address == "" {
		return
	}
	fmt.Fprintf(b, "grove_priv mkdir -p %[1]s\ngrove_priv tee %[1]s/grove-rpc.hcl >/dev/null <<'GROVE_NOMAD_RPC'\nclient {\n  servers = [%[2]s]\n}\nGROVE_NOMAD_RPC\n\n", dir, strconv.Quote(address))
}

// nomadGCConfig keeps an ended job's log on the VM. By default a Nomad client deletes every ended
// allocation, log included, once its disk is over 80% full, which a VM's image and caches can be on
// their own: a Linux VM lost each log within seconds of its job. What a job leaves is small, since
// its checkout and build output go when it ends (nomad/jobs), and the newest 50 bound it. Past 95%
// Nomad still clears them all, so a running job doesn't run out of disk for old logs.
const nomadGCConfig = `client {
  gc_disk_usage_threshold  = 95
  gc_inode_usage_threshold = 95
  gc_max_allocs            = 50
}
`

func writeNomadGCConfig(b *strings.Builder, dir string) {
	fmt.Fprintf(b, "grove_priv mkdir -p %[1]s\ngrove_priv tee %[1]s/grove-gc.hcl >/dev/null <<'GROVE_NOMAD_GC'\n%[2]sGROVE_NOMAD_GC\n\n", dir, nomadGCConfig)
}

// tailscaleOffScript stops and disables the image's Tailscale daemon, as a sealed guest does
// (sealedStartupScriptTemplate): on Linux the tailscaled unit, on macOS the launchd job
// `brew services` installed. Either may be absent.
const tailscaleOffScript = `# This VM stays off the tailnet: Nomad reaches the control plane through the host Mac's NAT.
if [ "$(uname -s)" = "Darwin" ]; then
  grove_priv launchctl disable system/homebrew.mxcl.tailscale >/dev/null 2>&1 || true
  grove_priv launchctl bootout system/homebrew.mxcl.tailscale >/dev/null 2>&1 || true
  grove_priv pkill -x tailscaled >/dev/null 2>&1 || true
else
  grove_priv systemctl disable --now tailscaled.service >/dev/null 2>&1 || true
fi
`

const guestHostXcodeMountPath = "/Volumes/My Shared Files/grove-xcode.app"

const macosNomadAdvertiseScript = `grove_priv tee /usr/local/etc/nomad.d/grove-advertise.hcl >/dev/null <<'GROVE_NOMAD_ADVERTISE'
advertise {
  http = "127.0.0.1:4646"
  rpc = "127.0.0.1:4647"
  serf = "127.0.0.1:4648"
}
GROVE_NOMAD_ADVERTISE
`

// buildHostXcodeStartupScript is the shared-Xcode setup for a VM whose host's Xcode is build: the
// guest refuses to come up unless the mounted app is exactly that build. components
// (hostXcode.components, validated letters and digits) are downloaded afterwards, best effort.
func buildHostXcodeStartupScript(build string, components []string) string {
	script := strings.NewReplacer(
		"@GUEST_XCODE_MOUNT@", shQuote(guestHostXcodeMountPath),
		"@XCODE_BUILD_VERSION@", shQuote(build),
	).Replace(hostXcodeStartupScript)
	if len(components) == 0 {
		return script
	}
	quoted := make([]string, len(components))
	for i, c := range components {
		quoted[i] = shQuote(c)
	}
	return script + strings.NewReplacer(
		"@COMPONENTS@", strings.Join(quoted, " "),
		"@PORT@", fmt.Sprint(broker.Port),
		"@TRIES@", fmt.Sprint(hostXcodeComponentTries),
	).Replace(hostXcodeComponentsScript)
}

// hostXcodeComponentTries is how many times, ten seconds apart, a booting VM tries to download
// one Xcode component: a minute, for a worker whose broker starts after its VMs.
var hostXcodeComponentTries = 6

// hostXcodeComponentsScript downloads the Xcode components Apple ships outside Xcode.app (the
// Metal Toolchain is a MobileAsset mounted by cryptexd, not a part of the app), which a shared,
// read-only Xcode therefore lacks. The VM's fence lets it reach only the broker on its gateway,
// so the download goes through that proxy; it carries no credential. A component that cannot be
// had is logged and the VM still comes up: a job that needs it fails saying which tool is missing.
const hostXcodeComponentsScript = `
# Xcode components that live outside Xcode.app (hostXcode.components).
grove_xcode_gateway=$(route -n get default 2>/dev/null | awk '$1 == "gateway:" { print $2; exit }')
case "$grove_xcode_gateway" in
  "" | *[!0-9.]*) grove_xcode_gateway="" ;;
esac
for grove_xcode_component in @COMPONENTS@; do
  if xcodebuild -showComponent "$grove_xcode_component" 2>/dev/null | grep -q 'Status: installed'; then
    continue
  fi
  if [ -z "$grove_xcode_gateway" ]; then
    echo "grove: no gateway to download Xcode component $grove_xcode_component through; jobs that need it will fail" >&2
    continue
  fi
  grove_xcode_proxy="http://$grove_xcode_gateway:@PORT@"
  grove_xcode_try=0
  while :; do
    grove_xcode_try=$((grove_xcode_try + 1))
    if env https_proxy="$grove_xcode_proxy" HTTPS_PROXY="$grove_xcode_proxy" http_proxy="$grove_xcode_proxy" HTTP_PROXY="$grove_xcode_proxy" \
        xcodebuild -downloadComponent "$grove_xcode_component" >/dev/null 2>&1; then
      echo "grove: downloaded Xcode component $grove_xcode_component" >&2
      break
    fi
    if [ "$grove_xcode_try" -ge @TRIES@ ]; then
      echo "grove: could not download Xcode component $grove_xcode_component; jobs that need it will fail" >&2
      break
    fi
    sleep 10
  done
done
`

// buildHostXcodePlatformsScript downloads the simulator runtimes hostXcode.platforms names
// (validated against hostXcodePlatforms), or is empty.
func buildHostXcodePlatformsScript(platforms []string) string {
	if len(platforms) == 0 {
		return ""
	}
	quoted := make([]string, len(platforms))
	for i, p := range platforms {
		quoted[i] = shQuote(p)
	}
	return strings.NewReplacer(
		"@PLATFORMS@", strings.Join(quoted, " "),
		"@PORT@", fmt.Sprint(broker.Port),
		"@TRIES@", fmt.Sprint(hostXcodePlatformTries),
	).Replace(hostXcodePlatformsScript)
}

// hostXcodePlatformTries is how many times, thirty seconds apart, a booting VM tries to download
// one simulator runtime (several GB each).
var hostXcodePlatformTries = 3

// hostXcodePlatformsScript installs the simulator runtimes a shared Xcode lacks (they are
// guest-local disk images, never part of Xcode.app), before Nomad starts, so a VM that takes an
// Xcode job already has them: on 2026-12-31 the pool's only Xcode VM listed no runtime at all and
// iPhone tests had nowhere to run but the worker Mac itself, which they overloaded. Installing a
// runtime needs root, which the job user never has, so it happens here, through the broker proxy
// like components. A runtime already installed for this Xcode is kept. Best effort.
const hostXcodePlatformsScript = `
# Simulator runtimes for the shared Xcode (hostXcode.platforms).
grove_platform_gateway=$(route -n get default 2>/dev/null | awk '$1 == "gateway:" { print $2; exit }')
case "$grove_platform_gateway" in
  "" | *[!0-9.]*) grove_platform_gateway="" ;;
esac
for grove_platform in @PLATFORMS@; do
  if grove_priv xcrun simctl list runtimes 2>/dev/null | grep -q "^$grove_platform "; then
    continue
  fi
  if [ -z "$grove_platform_gateway" ]; then
    echo "grove: no gateway to download the $grove_platform simulator through; jobs that need it will fail" >&2
    continue
  fi
  grove_platform_proxy="http://$grove_platform_gateway:@PORT@"
  grove_platform_try=0
  while :; do
    grove_platform_try=$((grove_platform_try + 1))
    if grove_priv env https_proxy="$grove_platform_proxy" HTTPS_PROXY="$grove_platform_proxy" http_proxy="$grove_platform_proxy" HTTP_PROXY="$grove_platform_proxy" \
        xcodebuild -downloadPlatform "$grove_platform" >/dev/null 2>&1; then
      echo "grove: downloaded the $grove_platform simulator" >&2
      break
    fi
    if [ "$grove_platform_try" -ge @TRIES@ ]; then
      echo "grove: could not download the $grove_platform simulator; jobs that need it will fail" >&2
      break
    fi
    sleep 30
  done
done
`

const hostXcodeStartupScript = `# Shared host Xcode must be ready before this guest can accept Nomad jobs.
if [ "$(uname -s)" != "Darwin" ]; then
  echo "grove: hostXcode is configured, but this guest is not macOS" >&2
  exit 1
fi

grove_priv() {
  if [ "$(id -u)" -eq 0 ]; then
    "$@"
  else
    sudo -n "$@"
  fi
}

# Keep this client out of service while the shared app and guest compatibility are checked.
if ! grove_priv true; then
  echo "grove: passwordless privilege is required for shared Xcode setup" >&2
  exit 1
fi
grove_nomad_status=0
grove_priv launchctl print system/com.grove.nomad >/dev/null 2>&1 || grove_nomad_status=$?
if [ "$grove_nomad_status" -eq 0 ]; then
  if ! grove_priv launchctl bootout system/com.grove.nomad; then
    echo "grove: could not stop the Nomad client before shared Xcode setup" >&2
    exit 1
  fi
elif [ "$grove_nomad_status" -ne 113 ]; then
  echo "grove: could not inspect the Nomad launch service (launchctl status $grove_nomad_status)" >&2
  exit 1
fi
grove_nomad_status=0
grove_priv launchctl print system/com.grove.nomad >/dev/null 2>&1 || grove_nomad_status=$?
if [ "$grove_nomad_status" -ne 113 ]; then
  echo "grove: Nomad launch service remained available during shared Xcode setup (launchctl status $grove_nomad_status)" >&2
  exit 1
fi

grove_xcode_app=@GUEST_XCODE_MOUNT@
grove_xcode_expected_build=@XCODE_BUILD_VERSION@
grove_xcode_waited=0
while [ ! -d "$grove_xcode_app" ]; do
  if [ "$grove_xcode_waited" -ge 120 ]; then
    echo "grove: timed out waiting for shared Xcode at $grove_xcode_app" >&2
    exit 1
  fi
  sleep 2
  grove_xcode_waited=$((grove_xcode_waited + 2))
done

grove_xcode_version_plist="$grove_xcode_app/Contents/version.plist"
grove_xcode_info_plist="$grove_xcode_app/Contents/Info.plist"
if [ ! -r "$grove_xcode_version_plist" ] || [ ! -r "$grove_xcode_info_plist" ]; then
  echo "grove: shared Xcode is missing Contents/version.plist or Contents/Info.plist" >&2
  exit 1
fi
if ! grove_xcode_build=$(/usr/libexec/PlistBuddy -c 'Print :ProductBuildVersion' "$grove_xcode_version_plist" 2>/dev/null); then
  echo "grove: could not read ProductBuildVersion from shared Xcode" >&2
  exit 1
fi
case "$grove_xcode_build" in
  ''|*[!A-Za-z0-9]*) echo "grove: shared Xcode reported an invalid ProductBuildVersion" >&2; exit 1 ;;
esac
# An empty pin accepts whatever build this host shares.
if [ -n "$grove_xcode_expected_build" ] && [ "$grove_xcode_build" != "$grove_xcode_expected_build" ]; then
  echo "grove: shared Xcode build mismatch: expected $grove_xcode_expected_build, found $grove_xcode_build" >&2
  exit 1
fi
if ! grove_xcode_min_os=$(/usr/libexec/PlistBuddy -c 'Print :LSMinimumSystemVersion' "$grove_xcode_info_plist" 2>/dev/null); then
  echo "grove: could not read LSMinimumSystemVersion from shared Xcode" >&2
  exit 1
fi
grove_guest_os=$(sw_vers -productVersion)
grove_valid_version() {
  case "$1" in
    ''|*[!0-9.]*|.*|*..*|*.) return 1 ;;
    *.*) return 0 ;;
    *) return 1 ;;
  esac
}
case "$grove_guest_os" in
  *.*.*.*) echo "grove: invalid guest macOS version component count" >&2; exit 1 ;;
esac
case "$grove_xcode_min_os" in
  *.*.*.*) echo "grove: invalid Xcode minimum macOS version component count" >&2; exit 1 ;;
esac
if ! grove_valid_version "$grove_guest_os" || ! grove_valid_version "$grove_xcode_min_os"; then
  echo "grove: invalid macOS version: guest=$grove_guest_os Xcode minimum=$grove_xcode_min_os" >&2
  exit 1
fi
if ! awk -v guest="$grove_guest_os" -v minimum="$grove_xcode_min_os" 'BEGIN {
  ng = split(guest, g, /[.]/); nm = split(minimum, m, /[.]/);
  for (i = 1; i <= 3; i++) {
    have = (i <= ng ? g[i] + 0 : 0);
    need = (i <= nm ? m[i] + 0 : 0);
    if (have > need) exit 0;
    if (have < need) exit 1;
  }
  exit 0;
}'; then
  echo "grove: guest macOS $grove_guest_os is older than shared Xcode minimum $grove_xcode_min_os" >&2
  exit 1
fi

grove_priv xcode-select --switch "$grove_xcode_app/Contents/Developer"
grove_priv xcodebuild -license accept
grove_priv xcodebuild -runFirstLaunch
grove_xcode_version_output=$(grove_priv xcodebuild -version)
case "$grove_xcode_version_output" in
  *"Build version $grove_xcode_build"*) ;;
  *) echo "grove: selected Xcode reported an unexpected build version" >&2; exit 1 ;;
esac
grove_macos_sdk=$(grove_priv xcrun --sdk macosx --show-sdk-path)
if [ ! -d "$grove_macos_sdk" ]; then
  echo "grove: shared Xcode did not provide a usable macOS SDK" >&2
  exit 1
fi
# The share numbers a file when the guest looks it up, and numbers it anew once the guest's vnode
# table has let go of it. Xcode reaches one SDK by two names (MacOSX.sdk, MacOSX27.3.sdk), so a
# header renumbered during a build looks like two files to clang: "redefinition of module
# 'SwiftShims'". The default table (about 195,000) fills up in use; make room for far more.
grove_vnodes=600000
if [ "$(sysctl -n kern.maxvnodes)" -lt "$grove_vnodes" ]; then
  grove_priv sysctl -w "kern.maxvnodes=$grove_vnodes" ||
    echo "grove: could not raise kern.maxvnodes; Xcode builds may fail with redefined modules" >&2
fi
`

// BuildShutdownScript renders the default guest ShutdownScript (for a Nomad without ACLs): drain
// the local Nomad client (`nomad node drain -self` itself waits for the drain), then run
// pollAllocsScript, which waits for nothing. pool.ShutdownScript, if set, is
// appended verbatim after the generated part.
func BuildShutdownScript(pool Pool) (script string, timeout time.Duration) {
	return buildShutdownScript(pool, false)
}

// buildShutdownScript is BuildShutdownScript, or, with Nomad ACLs on (nodeToken), the node-token
// block whose placeholders Reconciler.Apply fills in with a freshly minted per-VM Nomad token, and
// no drain: the token is read-only (nomad.NodeTokenPolicy), and the control plane drains the node
// before the VM is deleted, and does the waiting for its jobs (replace.go).
func buildShutdownScript(pool Pool, nodeToken bool) (script string, timeout time.Duration) {
	timeout = pool.ShutdownTimeout.Std()
	if timeout <= 0 {
		timeout = defaultShutdownTimeout
	}

	var b strings.Builder

	b.WriteString("#!/bin/sh\nset -eu\n\n")
	if pool.Isolated() {
		// A sealed VM has no Nomad client to drain, and no node token.
		fmt.Fprintf(&b, "grove_deadline=$(( $(date +%%s) + %d ))\n", int(timeout.Seconds()))
		if pool.MacOS() {
			b.WriteString(sealedMacOSShutdownScriptBody)
		} else {
			b.WriteString(sealedShutdownScriptBody)
		}
		appendUserScript(&b, "pool.shutdownScript", pool.ShutdownScript)
		return b.String(), timeout
	}
	if nodeToken {
		// Nomad runs with ACLs: the control plane drains this VM's node before deleting it (see
		// Reconciler.Apply and RollCall), and the VM's own token can only watch.
		b.WriteString(nodeTokenBlock)
		b.WriteString("\n")
	} else {
		fmt.Fprintf(&b, "nomad node drain -self -enable -deadline %s -m %s\n\n",
			nomadDrainDeadline, shQuote("grove recycle"))
	}
	fmt.Fprintf(&b, "grove_deadline=$(( $(date +%%s) + %d ))\n", int(timeout.Seconds()))
	b.WriteString(pollAllocsScript)

	appendUserScript(&b, "pool.shutdownScript", pool.ShutdownScript)

	return b.String(), timeout
}

// unenrolledShutdownExit ends a shared VM's shutdown script at once when the control plane never
// enrolled it (enrolGuestScript's marker is missing): its Nomad client never joined, so there are
// no allocations to wait for. Without it, the alloc poll asks a Nomad client that is still
// retrying registration, which can hold the VM's deletion (and with it the Orchard worker's
// whole sync loop) for the full ShutdownTimeout. When sudo isn't available it can't tell, so it
// falls through to the poll.
const unenrolledShutdownExit = `# grove:unenrolled-exit
if [ "$(uname -s)" = "Darwin" ]; then
  grove_nomad_tls=/usr/local/etc/nomad.d/tls
else
  grove_nomad_tls=/etc/nomad.d/tls
fi
if [ "$(id -u)" -eq 0 ] || sudo -n true 2>/dev/null; then
  if [ "$(id -u)" -eq 0 ]; then grove_sudo=; else grove_sudo="sudo -n"; fi
  if ! $grove_sudo test -f "$grove_nomad_tls/enrolled"; then
    echo "grove: this VM was never enrolled into Nomad; nothing to drain"
    exit 0
  fi
fi

`

// withUnenrolledShutdownExit puts unenrolledShutdownExit right after script's shebang and
// `set -eu`, before anything that talks to Nomad.
func withUnenrolledShutdownExit(script string) string {
	const header = "#!/bin/sh\nset -eu\n\n"
	if !strings.HasPrefix(script, header) {
		return script
	}
	return header + unenrolledShutdownExit + strings.TrimPrefix(script, header)
}

func appendUserScript(b *strings.Builder, label, script string) {
	if strings.TrimSpace(script) == "" {
		return
	}

	fmt.Fprintf(b, "\n# --- %s ---\n", label)
	b.WriteString(script)

	if !strings.HasSuffix(script, "\n") {
		b.WriteString("\n")
	}
}

// shQuote wraps s in single quotes for safe interpolation into a POSIX shell script.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Placeholders in nodeTokenBlock. Plan leaves them in place, so a planned spec never holds a
// secret; Apply replaces them right before CreateVM.
const (
	nodeTokenSecretPlaceholder   = "@GROVE_NODE_TOKEN@"
	nodeTokenAccessorPlaceholder = "@GROVE_NODE_TOKEN_ACCESSOR@"
)

// nodeTokenBlock puts the VM's own node-scoped Nomad token (see nomad.NodeTokenPolicy) in the
// shutdown script's environment, and nowhere on the VM's disk, so jobs inside the VM never see it.
// The begin/end markers let specDrifted ignore the block: every VM gets a different token, and a VM
// made before node tokens existed isn't recreated just to get one.
const nodeTokenBlock = `# grove:node-token begin
# grove node token accessor ` + nodeTokenAccessorPlaceholder + ` (node-scoped; revoked once this VM is gone)
NOMAD_TOKEN=` + nodeTokenSecretPlaceholder + `
export NOMAD_TOKEN
# grove:node-token end
`

// nomadClientACLScript turns on ACL enforcement in the VM's own Nomad client (appended to the
// grove-meta.hcl nomadMetaScript just wrote). Without it, anything running in the VM could read
// other allocations' files and logs through the local client API on 127.0.0.1:4646. Only written
// when the control plane runs Nomad with ACLs (Options.NodeTokens set).
const nomadClientACLScript = `# grove:client-acl begin
grove_meta_append <<GROVE_META_ACL
acl {
  enabled = true
}
GROVE_META_ACL
# grove:client-acl end
`

// NodeTLS is the CA certificate (PEM) that signed the Nomad server's certificate: all a VM's
// startup script carries for Nomad's mutual TLS. The VM's own client certificate and key, and its
// introduction token, are never in the spec: Reconciler.Enrol pushes them in over Orchard exec
// once the VM is up (see enrol.go). See internal/pki.
type NodeTLS struct {
	CA string
}

// nomadTLSScript writes the CA next to the meta file, in a root-only directory, and a config file
// turning on TLS for RPC to the server. RPC only: the client's own HTTP API stays plain on
// 127.0.0.1, where the readiness check and the shutdown script's drain reach it and its ACLs
// already apply. It also names the node after its VM and puts it in its pool's node pool, because
// the VM's introduction token is bound to both. The block is the same on every VM of a pool, so a
// new CA shows up as drift and the fleet recreates its VMs.
func nomadTLSScript(t NodeTLS) string {
	return strings.ReplaceAll(nomadTLSScriptTemplate, "@GROVE_NOMAD_CA@", strings.TrimRight(t.CA, "\n"))
}

const nomadTLSScriptTemplate = `# grove:nomad-tls begin
grove_nomad_dir=$(dirname "$grove_meta_file")
grove_nomad_tls="$grove_nomad_dir/tls"
grove_priv mkdir -p "$grove_nomad_tls"
grove_priv chmod 0700 "$grove_nomad_tls"
grove_priv install -m 0600 /dev/null "$grove_nomad_tls/ca.pem"
grove_priv tee "$grove_nomad_tls/ca.pem" >/dev/null <<'GROVE_NOMAD_CA'
@GROVE_NOMAD_CA@
GROVE_NOMAD_CA
grove_priv tee "$grove_nomad_dir/grove-tls.hcl" >/dev/null <<GROVE_NOMAD_TLS
name = "$grove_vm"

client {
  node_pool = "$grove_pool"
}

tls {
  rpc                    = true
  ca_file                = "$grove_nomad_tls/ca.pem"
  cert_file              = "$grove_nomad_tls/node.pem"
  key_file               = "$grove_nomad_tls/node-key.pem"
  verify_server_hostname = true
}
GROVE_NOMAD_TLS
# grove:nomad-tls end
`

// EnrolTimeout is how long a shared VM's startup script waits for its enrolment (see
// nomadEnrolWaitScript) before failing, which makes Orchard restart the VM and, after
// BootLoopRestarts, the fleet rebuild it.
const EnrolTimeout = 30 * time.Minute

// nomadEnrolWaitMarker opens the block that holds Nomad back until the control plane has enrolled
// the VM. Reconciler.Enrol only enrols VMs whose startup script has it.
const nomadEnrolWaitMarker = "# grove:nomad-enrol wait"

// nomadEnrolWaitScript waits, before Nomad restarts onto the TLS config, for the enrolment exec to
// have left the VM's certificate, key and introduction token (enrolGuestScript), which it marks by
// writing tls/enrolled last. A rebooted VM already has the marker and goes straight on.
var nomadEnrolWaitScript = nomadEnrolWaitMarker + `
grove_enrol_deadline=$(( $(date +%s) + ` + strconv.Itoa(int(EnrolTimeout/time.Second)) + ` ))
until grove_priv test -f "$grove_nomad_tls/enrolled"; do
  if [ "$(date +%s)" -ge "$grove_enrol_deadline" ]; then
    echo "grove: the control plane never enrolled this VM into Nomad (is grove serve running?)" >&2
    exit 1
  fi
  sleep 2
done
`

// nomadMetaScriptFor is nomadMetaScript for pool's VM sharing the host Xcode of xcodeBuild ("" if
// it shares none). Every macOS VM of the shared macos pool also advertises whether it has Xcode:
// meta.xcode "true"/"false" (what a job asking for Xcode constrains on, nomad/jobs/*.nomad.hcl)
// and meta.xcode_build, the build or "". xcodeBuild is letters and digits only (hostXcodeBuild),
// so it is safe inside the unquoted heredoc.
func nomadMetaScriptFor(pool Pool, xcodeBuild string) string {
	extra := ""
	if pool.MacOS() {
		has := "false"
		if xcodeBuild != "" {
			has = "true"
		}
		extra = "    xcode = \"" + has + "\"\n    xcode_build = \"" + xcodeBuild + "\"\n"
	}
	return strings.Replace(nomadMetaScriptTemplate, "@GROVE_META_EXTRA@\n", extra, 1)
}

// nomadMetaScript writes the Nomad client meta file naming this VM's pool/host/vm, at the path
// appropriate for the guest OS. On macOS and arm64 Linux it also overrides cpu_total_compute — see docs/IMAGES.md
// "The two-file config contract" and docs/OPERATIONS.md "jobs pending with DimensionExhausted cpu
// on macOS" for why this is necessary and computed here rather than baked into the image. Orchard
// executes StartupScript as the configured guest user, so writes under /etc and /usr/local use the
// noninteractive privilege helper below rather than assuming the guest process is root.
// MacOSJobUser is the unprivileged account macOS jobs run as (the `user` of the "main" task in
// nomad/jobs/build.nomad.hcl, agent.nomad.hcl and shell.nomad.hcl), and MacOSJobHome the
// account's home directory. A shared pool's jobs don't use that home: all of a VM's jobs run as
// this one user, so each gets a HOME of its own inside its allocation (the templates' run.sh; see
// docs/JOBS.md "Jobs sharing a macOS VM"). A sealed macOS VM, which runs one job and is deleted,
// keeps its run directories under it (internal/sandbox).
const (
	MacOSJobUser = "_grovejob"
	MacOSJobHome = "/private/var/grove-job"
)

// macosJobUserScript creates MacOSJobUser on a macOS VM before its Nomad client can take work:
// a hidden account with no password and its own group, so a job's script cannot read root's
// files, a prestart task's root-owned inputs, or the VM's Nomad and Tailscale state. It does not
// keep one job from another: every job in the VM runs as this user. Idempotent, since it runs on
// every boot.
const macosJobUserScript = `# Jobs run as ` + MacOSJobUser + `, never root (see nomad/jobs/*.nomad.hcl).
if ! dscl . -read /Groups/` + MacOSJobUser + ` >/dev/null 2>&1; then
  grove_priv dscl . -create /Groups/` + MacOSJobUser + `
  grove_priv dscl . -create /Groups/` + MacOSJobUser + ` PrimaryGroupID 7460
  grove_priv dscl . -create /Groups/` + MacOSJobUser + ` Password '*'
fi
if ! dscl . -read /Users/` + MacOSJobUser + ` >/dev/null 2>&1; then
  grove_priv dscl . -create /Users/` + MacOSJobUser + `
  grove_priv dscl . -create /Users/` + MacOSJobUser + ` UniqueID 7460
  grove_priv dscl . -create /Users/` + MacOSJobUser + ` PrimaryGroupID 7460
  grove_priv dscl . -create /Users/` + MacOSJobUser + ` UserShell /bin/bash
  grove_priv dscl . -create /Users/` + MacOSJobUser + ` NFSHomeDirectory ` + MacOSJobHome + `
  grove_priv dscl . -create /Users/` + MacOSJobUser + ` RealName "grove job"
  grove_priv dscl . -create /Users/` + MacOSJobUser + ` Password '*'
  grove_priv dscl . -create /Users/` + MacOSJobUser + ` IsHidden 1
fi
grove_priv mkdir -p ` + MacOSJobHome + `
grove_priv chown ` + MacOSJobUser + `:` + MacOSJobUser + ` ` + MacOSJobHome + `
grove_priv chmod 0700 ` + MacOSJobHome + `
`

// linuxCPUTotalComputeScript sets the Linux branch's cpu_total_compute. Nomad reads CPU MHz from
// /proc/cpuinfo, which arm64 Linux doesn't report, so a Linux VM on Apple Silicon fingerprints
// cpu.totalcompute=0 and no job fits ("resources exhausted (cpu=1)" on an idle node; the Studio's
// linux pool, 2026-11-07). Same ncpu * 2000 MHz/core convention as macOS; x86 Linux keeps Nomad's
// own fingerprint. Named so TestBuildStartupScript_LinuxMatchesV010 can list it as an intended change.
const linuxCPUTotalComputeScript = `  case "$(uname -m)" in
    aarch64|arm64) grove_cpu_total_compute=$(( $(nproc) * 2000 )) ;;
    *) grove_cpu_total_compute="" ;;
  esac
`

// LinuxDockerAuthConfigPath is the Docker config.json on a Linux VM that Nomad's docker driver
// pulls images with (plugin "docker" auth.config). Enrol writes it; see linuxDockerAuthScript.
const LinuxDockerAuthConfigPath = "/etc/grove/registry/config.json"

// linuxDockerPluginBlock is the Linux VM's complete `plugin "docker"` block: the same settings as
// images/linux-worker/files/client.hcl (a test keeps the two equal) plus auth.config.
const linuxDockerPluginBlock = `plugin "docker" {
  config {
    volumes {
      enabled = false
    }
    allow_privileged = false
    gc {
      image       = true
      image_delay = "24h"
    }
    auth {
      config = "` + LinuxDockerAuthConfigPath + `"
    }
  }
}
`

// linuxDockerAuthScript makes Nomad's docker driver on a Linux VM pull with the registry login
// Enrol writes to LinuxDockerAuthConfigPath, on VMs whose image predates the auth block in
// client.hcl (no rebake needed). It creates the login file (an empty one if Enrol hasn't written
// yet: the driver fails a pull when the file named by auth.config is missing; O_EXCL, so it never
// clobbers one Enrol just wrote) and a complete docker plugin block in grove-docker.hcl.
//
// Why a COMPLETE block, not just `auth`: Nomad loads the agent's config files in name order and
// merges their plugin blocks by plugin name, but a later block's `config` map REPLACES the
// earlier one's wholesale (nomad/structs/config.PluginConfig.Merge: `if len(o.Config) != 0 {
// m.Config = o.Config }`, read in hashicorp/nomad v1.11.3). A grove-docker.hcl holding only `auth`
// would silently drop client.hcl's volumes.enabled = false and allow_privileged = false, turning
// host bind mounts back on: those are the fence between a job and root on the VM. So
// grove-docker.hcl ("g" sorts after client.hcl) restates every setting and replaces client.hcl's
// block outright. Named so TestBuildStartupScript_LinuxMatchesV010 can list it as an intended
// change.
const linuxDockerAuthScript = `# grove:docker-auth begin
grove_priv mkdir -p /etc/grove/registry
grove_priv chmod 0700 /etc/grove/registry
grove_priv /bin/sh -c 'umask 077; set -C; echo "{\"auths\":{}}" > ` + LinuxDockerAuthConfigPath + `' 2>/dev/null || true
grove_priv chmod 0600 ` + LinuxDockerAuthConfigPath + `
grove_priv tee /etc/nomad.d/grove-docker.hcl >/dev/null <<'GROVE_NOMAD_DOCKER'
` + linuxDockerPluginBlock + `GROVE_NOMAD_DOCKER
# grove:docker-auth end
`

const nomadMetaScriptTemplate = `if [ "$(uname -s)" = "Darwin" ]; then
  grove_meta_file="/usr/local/etc/nomad.d/grove-meta.hcl"
  # Apple Silicon's stock Nomad fingerprinter reports cpu.totalcompute in the single digits of MHz
  # (a real M5 Max fingerprinted cpu.totalcompute=24, cpu.frequency=4, cpu.numcores=18 — it's
  # treating GHz as MHz-per-core rather than deriving a usable total), which fails placement for
  # any job that requests a realistic CPU MHz value (DimensionExhausted cpu). The image is generic
  # across Mac models, so this can't be a fixed value baked into images/macos-worker/files/client.hcl
  # — it's computed here, per boot, from this guest's actual core count: ncpu * 2000 MHz/core,
  # the same 2000-MHz-per-core convention Nomad's own fingerprinter uses on Intel/Linux.
  grove_cpu_total_compute=$(( $(sysctl -n hw.ncpu) * 2000 ))
else
  grove_meta_file="/etc/nomad.d/grove-meta.hcl"
` + linuxCPUTotalComputeScript + `fi

grove_priv() {
  if [ "$(id -u)" -eq 0 ]; then
    "$@"
  else
    sudo -n "$@"
  fi
}

grove_priv mkdir -p "$(dirname "$grove_meta_file")"
grove_meta_header() {
  grove_priv tee "$grove_meta_file" >/dev/null
}
grove_meta_append() {
  grove_priv tee -a "$grove_meta_file" >/dev/null
}

grove_meta_header <<GROVE_META
client {
  meta {
    pool = "$grove_pool"
    host = "$grove_host"
    vm = "$grove_vm"
@GROVE_META_EXTRA@
  }
GROVE_META
if [ -n "$grove_cpu_total_compute" ]; then
  grove_meta_append <<GROVE_META_CPU
  cpu_total_compute = $grove_cpu_total_compute
GROVE_META_CPU
fi
grove_meta_append <<GROVE_META_END
}
GROVE_META_END
`

// nomadRestartScript restarts the Nomad client so a freshly written meta file takes effect.
const nomadRestartScript = `if [ "$(uname -s)" = "Darwin" ]; then
  grove_nomad_status=0
  grove_priv launchctl print system/com.grove.nomad >/dev/null 2>&1 || grove_nomad_status=$?
  if [ "$grove_nomad_status" -eq 113 ]; then
    grove_priv launchctl bootstrap system /Library/LaunchDaemons/com.grove.nomad.plist
  elif [ "$grove_nomad_status" -ne 0 ]; then
    echo "grove: could not inspect the Nomad launch service (launchctl status $grove_nomad_status)" >&2
    exit 1
  fi
  grove_priv launchctl kickstart -k system/com.grove.nomad
  groveWaitForNomadClient
else
  grove_priv systemctl restart nomad
fi
`

// nomadRestartScriptV010 preserves the exact generated Linux startup script used in v0.1.10.
// StartupScript is part of Orchard's VM spec, so changing this text would recreate healthy Linux
// workers during a macOS-only rollout.
const nomadRestartScriptV010 = `if [ "$(uname -s)" = "Darwin" ]; then
  grove_priv launchctl kickstart -k system/com.grove.nomad
else
  grove_priv systemctl restart nomad
fi
`

// nomadClientReadinessScript waits for the local Nomad client to report healthy after a macOS
// launchd restart. The agent health endpoint has no ACL requirement. Inspecting client.ok in the
// response deliberately ignores the server field: an isolated client can be locally ready even
// while it cannot reach the Nomad servers. A fixed retry count and per-request timeout bound this
// wait and prevent a successful launchctl command from being mistaken for a ready worker.
const nomadClientReadinessScript = `groveWaitForNomadClient() {
  if ! command -v curl >/dev/null 2>&1 || ! command -v jq >/dev/null 2>&1; then
    echo "grove: curl and jq are required to verify local Nomad client readiness" >&2
    return 1
  fi
  grove_nomad_attempt=0
  while [ "$grove_nomad_attempt" -lt 40 ]; do
    grove_nomad_health=$(curl --silent --max-time 2 http://127.0.0.1:4646/v1/agent/health 2>/dev/null || true)
    if printf '%s' "$grove_nomad_health" | jq -e '.client.ok == true' >/dev/null 2>&1; then
      return 0
    fi
    grove_nomad_attempt=$((grove_nomad_attempt + 1))
    sleep 1
  done
  echo "grove: Nomad client did not become healthy within 120 seconds" >&2
  return 1
}
`

// A host-shared Xcode setup deliberately bootouts Nomad first; reload its launch daemon only after
// mount, version, guest-OS, license, and first-launch checks all succeeded.
const nomadRestartWithHostXcodeScript = `if [ "$(uname -s)" = "Darwin" ]; then
  grove_priv launchctl bootstrap system /Library/LaunchDaemons/com.grove.nomad.plist
  grove_priv launchctl kickstart -k system/com.grove.nomad
  groveWaitForNomadClient
else
  grove_priv systemctl restart nomad
fi
`

// pollAllocsScript polls "nomad node status -self -json" until no allocation on this node is
// still pending/running, or until grove_deadline (set by the caller) passes. It prefers jq for
// robust JSON parsing but falls back to a grep-based count so it still degrades gracefully on
// images that don't ship jq.
//
// It never counts a job: `node status -self -json` prints the node (api.Node), which has no
// Allocations field, so the loop exits at once. Making it wait would be wrong: Orchard's worker
// runs the script inside its sync loop, and a worker silent for 3 minutes is marked offline. The
// control plane waits instead (replace.go). The text is left as it is: a change to it would drift,
// and so rebuild, every VM.
const pollAllocsScript = `while :; do
  grove_status_json=$(nomad node status -self -json 2>/dev/null || echo '{}')
  if command -v jq >/dev/null 2>&1; then
    grove_remaining=$(printf '%s' "$grove_status_json" | \
      jq '[(.Allocations // [])[] | select(.ClientStatus=="pending" or .ClientStatus=="running")] | length' \
      2>/dev/null || echo "")
  else
    grove_remaining=$(printf '%s' "$grove_status_json" | \
      grep -o '"ClientStatus":"\(pending\|running\)"' | wc -l | tr -d ' ')
  fi
  [ -z "$grove_remaining" ] && grove_remaining=0

  if [ "$grove_remaining" -eq 0 ] 2>/dev/null; then
    break
  fi

  if [ "$(date +%s)" -ge "$grove_deadline" ]; then
    echo "grove: shutdown timeout reached with $grove_remaining allocation(s) still non-terminal" >&2
    break
  fi

  sleep 5
done
`
