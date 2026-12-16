package sandbox

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/gm2211/grove/internal/fleet"
)

// backend runs one job's steps inside its VM. Runner's job does everything that is the same for
// every guest (packing the bundle, supervising, enforcing the timeout, mapping exit codes,
// uploading artifacts); a backend only says how each step is done there: in a docker container in
// a Linux VM (dockerBackend), or as a plain process tree of the job user in a macOS VM
// (macBackend). Every step is one shell command line run through Orchard's exec, opened from the
// control plane.
type backend interface {
	// paths is where run.sh finds the checkout and grove's files in the VM.
	paths() jobPaths
	// place names where the job runs, for messages ("its container").
	place() string

	// create prepares the job's place in the VM. It returns 0, exitDraining when the VM is
	// shutting down (and was left untouched), or the code Run should fail with.
	create(ctx context.Context, j *job) int
	// push reads the bundle tar (see writeBundle) from stdin and unpacks it into the job's place.
	push(j *job) step
	// start starts run.sh and returns as soon as it runs.
	start(j *job) step
	// newLogs makes the job's resumable log follower.
	newLogs(j *job) jobLogs
	// inspect prints "<state> <exit code>": state "running", or "exited"/"dead" once it is over.
	// It fails (non-zero) when the job is gone.
	inspect(j *job) step
	// stop stops the job, killing it after grace.
	stop(j *job, grace time.Duration) step
	// artifacts writes a tar of the workspace's artifacts directory to stdout, entries named
	// "artifacts/…".
	artifacts(j *job) step
	// noArtifacts reports whether a failed artifacts step only means there was no directory.
	noArtifacts(stderr string) bool
	// remove deletes everything the job left in the VM. It runs whenever create got past the
	// draining check, and must not fail the job.
	remove(j *job)
}

// step is one command line a backend runs in the VM, and the name its failures go by.
type step struct {
	cmd  string
	tool string
}

// jobLogs is one job's output streams as a backend fetches them. command(true) follows them
// until the job ends (or the exchange drops), command(false) fetches what's left once it has;
// both resume from what was already delivered, so a reattach neither repeats nor loses output.
type jobLogs interface {
	streams() (stdout, stderr io.Writer)
	command(follow bool) string
	// reset ends an attach that may have been cut off.
	reset()
	// flush writes out a final line that had no newline, once the job is over.
	flush()
}

// These root-owned claims live on persistent guest storage, outside job directories.
// Bash noclobber exclusively creates a regular file without an external mkdir
// process. A previous claim (including an older directory marker), an ambiguous
// failure or a failed durability barrier must never allow a workload to start.
const linuxSpentMarker = "/var/lib/grove-sandbox-spent"
const macSpentMarker = "/private/var/grove-sandbox-spent"

func claimScript(marker, draining string) string {
	return fmt.Sprintf(`set -e
umask 077
if [ -e %[1]s ] || [ -L %[1]s ] || ! (set -C; printf 'claimed\n' > %[1]s); then
  if [ -e %[1]s ] || [ -L %[1]s ]; then touch %[2]s; exit %[3]d; fi
  exit 1
fi
sync`, shQuote(marker), shQuote(draining), macUsedExit)
}

// readiness uses trusted system binaries and reads the effective guest policy before
// any user payload is copied. It never loads rules or enables guest services.
func (j *job) readiness(ctx context.Context) int {
	script := linuxReadinessScript
	if j.req.OS == OSDarwin {
		script = macReadinessScript
	}
	readyCtx, cancel := context.WithTimeout(ctx, j.r.ReadinessTimeout)
	defer cancel()
	result := ExitSetup
	for {
		out := guestReply{limit: 256 << 10}
		code, err := j.exec(readyCtx, commandTimeout, "/usr/bin/sudo -n /usr/bin/env -i /bin/bash --noprofile --norc -c "+shQuote(script), nil, &out, nil)
		if err == nil && code == 0 && readyOutput(j.req.OS, out.String()) {
			return 0
		}
		if err != nil {
			result = ExitLost
		}
		timer := time.NewTimer(j.r.ReadinessPollInterval)
		select {
		case <-readyCtx.Done():
			timer.Stop()
			j.r.say("guest offline policy did not become ready in %s", j.vm)
			return result
		case <-timer.C:
		}
	}
}

const readinessPrelude = `set -eu
PATH=/usr/sbin:/usr/bin:/sbin:/bin
export PATH
LC_ALL=C
export LC_ALL
[ "$(/usr/bin/id -u)" = 0 ]
printf 'grove-readiness-v1\n'
`

const linuxReadinessScript = readinessPrelude + `for grove_process in nomad tailscaled; do
  if /usr/bin/pgrep -x "$grove_process" >/dev/null; then exit 1; else [ "$?" -eq 1 ]; fi
done
/usr/bin/systemctl is-active --quiet docker.service
printf 'FORWARD\n'
/usr/sbin/iptables -w -S FORWARD
printf 'DOCKERUSER\n'
/usr/sbin/iptables -w -S DOCKER-USER
printf 'EGRESS\n'
/usr/sbin/iptables -w -S GROVE-EGRESS
`

// Require a complete account policy independently of PF, even on an image
// with firewall rules left over from a previous boot.
const macReadinessScript = readinessPrelude + fleet.MacOSPAMCheck + `/usr/bin/security authorizationdb read system.privilege.admin 2>/dev/null | /usr/bin/tr -d '[:space:]' | /usr/bin/grep -qF '<key>class</key><string>deny</string>'
for grove_process in nomad tailscaled; do
  if /usr/bin/pgrep -x "$grove_process" >/dev/null; then exit 1; else [ "$?" -eq 1 ] || exit 1; fi
done
` + macPFListing

const macPFListing = `printf 'JOBUID\n'
/usr/bin/id -u _grovejob
[ "$(/usr/bin/id -g _grovejob)" = 7460 ]
grove_groups=$(/usr/bin/id -G _grovejob)
case " $grove_groups " in
  *" 0 "*|*" 80 "*|*" 10 "*) exit 1 ;;
esac
printf 'PFINFO\n'
/sbin/pfctl -s info 2>/dev/null
printf 'PFROOT\n'
/sbin/pfctl -s rules 2>/dev/null
printf 'PFRULES\n'
/sbin/pfctl -a com.apple/grove-jobs -s rules 2>/dev/null
`

func readyOutput(guestOS, output string) bool {
	sections := map[string][]string{}
	current := ""
	for _, raw := range strings.Split(output, "\n") {
		line := strings.Join(strings.Fields(raw), " ")
		if line == "" {
			continue
		}
		switch line {
		case "grove-readiness-v1", "FORWARD", "DOCKERUSER", "EGRESS", "JOBUID", "PFINFO", "PFROOT", "PFRULES":
			if _, exists := sections[line]; exists {
				return false
			}
			current = line
			sections[current] = nil
		default:
			if current == "" {
				return false
			}
			sections[current] = append(sections[current], line)
		}
	}
	if _, ok := sections["grove-readiness-v1"]; !ok {
		return false
	}
	if guestOS != OSDarwin {
		firstRule := func(lines []string) string {
			for _, line := range lines {
				if strings.HasPrefix(line, "-A ") {
					return line
				}
			}
			return ""
		}
		if firstRule(sections["FORWARD"]) != "-A FORWARD -j DOCKER-USER" || firstRule(sections["DOCKERUSER"]) != "-A DOCKER-USER -j GROVE-EGRESS" {
			return false
		}
		var rules []string
		for _, line := range sections["EGRESS"] {
			if strings.HasPrefix(line, "-A ") {
				rules = append(rules, line)
			}
		}
		prefix := []string{
			"-A GROVE-EGRESS -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN",
			"-A GROVE-EGRESS -o docker0 -j DROP",
			"-A GROVE-EGRESS -o br-+ -j DROP",
			"-A GROVE-EGRESS -j DROP",
		}
		if len(rules) < len(prefix) {
			return false
		}
		// iptables versions emit conntrack states in either canonical order.
		rules[0] = strings.ReplaceAll(rules[0], "ESTABLISHED,RELATED", "RELATED,ESTABLISHED")
		return slices.Equal(rules[:len(prefix)], prefix)
	}
	uidLines := sections["JOBUID"]
	// The managed job identity is created with this UID and primary GID.
	if !slices.Equal(uidLines, []string{"7460"}) {
		return false
	}
	enabled := false
	for _, line := range sections["PFINFO"] {
		if line == "Status: Enabled" || strings.HasPrefix(line, "Status: Enabled ") {
			enabled = true
		}
	}
	// Stock macOS can print a normalization hook before the mandatory filter
	// hook. Accept only that exact prefix. Neither hook can replace the other.
	root := sections["PFROOT"]
	if len(root) > 0 && root[0] == `scrub-anchor "com.apple/*" all fragment reassemble` {
		root = root[1:]
	}
	if !enabled || !slices.Equal(root, []string{`anchor "com.apple/*" all`}) {
		return false
	}
	seen := map[string]bool{}
	for _, line := range sections["PFRULES"] {
		line = strings.ReplaceAll(line, "from any to any", "all")
		line = strings.ReplaceAll(line, "user = ", "user ")
		line = strings.ReplaceAll(line, "user "+uidLines[0], "user "+macJobUser)
		switch line {
		case "block return out quick proto tcp all user " + macJobUser:
			if seen["tcp"] {
				return false
			}
			seen["tcp"] = true
		case "block return out quick proto udp all user " + macJobUser:
			if seen["udp"] {
				return false
			}
			seen["udp"] = true
		case "block return out quick proto { tcp, udp } all user " + macJobUser:
			if seen["tcp"] || seen["udp"] {
				return false
			}
			seen["tcp"], seen["udp"] = true, true
		case "block drop out quick on ! lo0 all":
			if seen["offvm"] {
				return false
			}
			seen["offvm"] = true
		default:
			return false
		}
	}
	return seen["tcp"] && seen["udp"] && seen["offvm"]
}
