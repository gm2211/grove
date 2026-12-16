//go:build unix

package sandbox

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/orchard"
)

const fakeLinuxReady = `grove-readiness-v1
FORWARD
-P FORWARD DROP
-A FORWARD -j DOCKER-USER
-A FORWARD -j DOCKER-FORWARD
DOCKERUSER
-N DOCKER-USER
-A DOCKER-USER -j GROVE-EGRESS
EGRESS
-N GROVE-EGRESS
-A GROVE-EGRESS -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN
-A GROVE-EGRESS -o docker0 -j DROP
-A GROVE-EGRESS -o br-+ -j DROP
-A GROVE-EGRESS -j DROP
`

const fakeMacReady = `grove-readiness-v1
JOBUID
7460
PFINFO
Status: Enabled for 0 days 00:01:00 Debug: Urgent
PFROOT
scrub-anchor "com.apple/*" all fragment reassemble
anchor "com.apple/*" all
PFRULES
block return out quick proto tcp all user = 7460
block return out quick proto udp all user = 7460
block drop out quick on ! lo0 all
`

func TestGuestReadinessPolicyOutput(t *testing.T) {
	cases := []struct {
		name, os, output string
		ready            bool
	}{
		{"linux ready", "linux", fakeLinuxReady, true},
		{"linux alternate state order", "linux", strings.ReplaceAll(fakeLinuxReady, "RELATED,ESTABLISHED", "ESTABLISHED,RELATED"), true},
		{"linux missing deny", "linux", strings.ReplaceAll(fakeLinuxReady, "-A GROVE-EGRESS -j DROP\n", ""), false},
		{"linux forwarding bypass", "linux", strings.ReplaceAll(fakeLinuxReady, "-A FORWARD -j DOCKER-USER", "-A FORWARD -j ACCEPT\n-A FORWARD -j DOCKER-USER"), false},
		{"linux user chain bypass", "linux", strings.ReplaceAll(fakeLinuxReady, "-A DOCKER-USER -j GROVE-EGRESS", "-A DOCKER-USER -j RETURN\n-A DOCKER-USER -j GROVE-EGRESS"), false},
		{"linux egress exception", "linux", strings.ReplaceAll(fakeLinuxReady, "-A GROVE-EGRESS -j DROP", "-A GROVE-EGRESS -j RETURN\n-A GROVE-EGRESS -j DROP"), false},
		{"mac numeric uid", OSDarwin, fakeMacReady, true},
		{"mac named uid", OSDarwin, strings.ReplaceAll(fakeMacReady, "user = 7460", "user = _grovejob"), true},
		{"mac disabled", OSDarwin, strings.ReplaceAll(fakeMacReady, "Status: Enabled", "Status: Disabled"), false},
		{"mac no scrub hook", OSDarwin, strings.Replace(fakeMacReady, "scrub-anchor \"com.apple/*\" all fragment reassemble\n", "", 1), true},
		{"mac missing root hook", OSDarwin, strings.Replace(fakeMacReady, "\nanchor \"com.apple/*\" all\n", "\n", 1), false},
		{"mac unexpected scrub", OSDarwin, strings.Replace(fakeMacReady, "fragment reassemble", "no-df", 1), false},
		{"mac duplicate scrub", OSDarwin, strings.Replace(fakeMacReady, "PFROOT\n", "PFROOT\nscrub-anchor \"com.apple/*\" all fragment reassemble\n", 1), false},
		{"mac late scrub", OSDarwin, strings.Replace(fakeMacReady, "PFRULES\n", "scrub-anchor \"com.apple/*\" all fragment reassemble\nPFRULES\n", 1), false},
		{"mac root bypass", OSDarwin, strings.ReplaceAll(fakeMacReady, "PFROOT\n", "PFROOT\npass out quick all\n"), false},
		{"mac unexpected account", OSDarwin, strings.ReplaceAll(fakeMacReady, "7460", "501"), false},
		{"mac wrong user", OSDarwin, strings.ReplaceAll(fakeMacReady, "user = 7460", "user = 7463"), false},
		{"mac missing udp", OSDarwin, strings.ReplaceAll(fakeMacReady, "block return out quick proto udp all user = 7460\n", ""), false},
		{"mac missing offvm deny", OSDarwin, strings.ReplaceAll(fakeMacReady, "block drop out quick on ! lo0 all\n", ""), false},
		{"mac unexpected pass", OSDarwin, fakeMacReady + "pass out quick all\n", false},
		{"empty", OSDarwin, "", false},
		{"duplicate section", OSDarwin, fakeMacReady + "PFRULES\n", false},
	}
	combined := strings.ReplaceAll(fakeMacReady, "block return out quick proto tcp all user = 7460\nblock return out quick proto udp all user = 7460", "block return out quick proto { tcp, udp } from any to any user _grovejob")
	cases = append(cases, struct {
		name, os, output string
		ready            bool
	}{"mac combined named rule", OSDarwin, combined, true})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := readyOutput(tc.os, tc.output); got != tc.ready {
				t.Fatalf("ready=%v, want %v", got, tc.ready)
			}
		})
	}
}

func TestReadinessFailureNeverCopiesOrStartsJob(t *testing.T) {
	t.Run("linux", func(t *testing.T) {
		h := newHarness(t)
		h.vm.readinessFailure = true
		h.runner.ReadinessTimeout = 5 * time.Millisecond
		h.runner.ReadinessPollInterval = time.Millisecond
		if code := h.runner.Run(context.Background(), shellRequest()); code != ExitSetup {
			t.Fatalf("Run=%d", code)
		}
		if h.vm.created || h.vm.spent || len(h.vm.pushed) != 0 || h.vm.ran("docker start") {
			t.Fatal("unready VM received job setup or data")
		}
		if !h.orchard.wasDeleted("linux-mac1-1") {
			t.Fatal("unready VM was not retired")
		}
	})
	t.Run("macos", func(t *testing.T) {
		h := newMacHarness(t)
		h.vm.readinessFailure = true
		h.runner.ReadinessTimeout = 5 * time.Millisecond
		h.runner.ReadinessPollInterval = time.Millisecond
		if code := h.runner.Run(context.Background(), macRequest("printf 'fixture'\n")); code != ExitSetup {
			t.Fatalf("Run=%d", code)
		}
		if len(h.vm.pushed) != 0 || h.vm.ran("nohup") || h.vm.ran(macSpentMarker) {
			t.Fatal("unready VM received job setup or data")
		}
		if !h.orchard.wasDeleted("macos-mac1-0") {
			t.Fatal("unready VM was not retired")
		}
	})
}

// Exercise the actual read-only command control flow with shell-function fixtures.
// Absolute system command paths are replaced before executing the script; no
// process inspection, firewall access, or service access occurs on the host.
func TestLinuxReadinessCommandFailures(t *testing.T) {
	cases := []struct {
		name                                         string
		root, process, processCode, docker, firewall int
	}{
		{"ready", 0, -1, 1, 0, 0},
		{"not root", 501, -1, 1, 0, 0},
		{"nomad active", 0, 0, 0, 0, 0},
		{"tailscale active", 0, 1, 0, 0, 0},
		{"process query failed", 0, -1, 2, 0, 0},
		{"docker inactive", 0, -1, 1, 1, 0},
		{"firewall query failed", 0, -1, 1, 0, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script := strings.NewReplacer("/usr/bin/id", "fixture_id", "/usr/bin/pgrep", "fixture_pgrep", "/usr/bin/systemctl", "fixture_systemctl", "/usr/sbin/iptables", "fixture_iptables").Replace(linuxReadinessScript)
			fixtures := fmt.Sprintf(`fixture_id() { echo %d; }
fixture_pgrep() { case "$2" in nomad) [ %d -eq 0 ] && return %d;; tailscaled) [ %d -eq 1 ] && return %d;; esac; return %d; }
fixture_systemctl() { return %d; }
fixture_iptables() { return %d; }
`, tc.root, tc.process, tc.processCode, tc.process, tc.processCode, max(tc.processCode, 1), tc.docker, tc.firewall)
			err := exec.Command("/bin/bash", "-c", fixtures+script).Run()
			if (err == nil) != (tc.name == "ready") {
				t.Fatalf("readiness command error=%v", err)
			}
		})
	}
}

func TestGuestReadinessWaitsForStartup(t *testing.T) {
	for _, guestOS := range []string{"linux", OSDarwin} {
		t.Run(guestOS, func(t *testing.T) {
			var r *Runner
			var req Request
			if guestOS == OSDarwin {
				h := newMacHarness(t)
				h.vm.readinessFailures = 2
				r, req = h.runner, macRequest("printf 'fixture ok\n'\n")
			} else {
				h := newHarness(t)
				h.vm.readinessFailures = 2
				r, req = h.runner, shellRequest()
			}
			r.ReadinessTimeout = time.Second
			r.ReadinessPollInterval = time.Millisecond
			if code := r.Run(context.Background(), req); code != 0 {
				t.Fatalf("Run=%d", code)
			}
		})
	}
}

func TestGuestReadinessRespectsCancellation(t *testing.T) {
	h := newHarness(t)
	h.vm.readinessFailure = true
	h.runner.ReadinessTimeout = time.Minute
	h.runner.ReadinessPollInterval = time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	if code := h.runner.Run(ctx, shellRequest()); code != ExitCanceled {
		t.Fatalf("Run=%d", code)
	}
	if h.vm.created || len(h.vm.pushed) != 0 {
		t.Fatal("canceled readiness started a job")
	}
}

type readinessReplacement struct {
	*fakeOrchard
	calls int
}

func (o *readinessReplacement) Exec(ctx context.Context, vm string, commands []string, opts orchard.ExecOptions) (orchard.ExecSession, error) {
	o.calls++
	o.mu.Lock()
	for i := range o.vms {
		if o.vms[i].Name == vm {
			o.vms[i].UID = "replacement-uid"
		}
	}
	o.mu.Unlock()
	return done("", 1), nil
}

func TestGuestReadinessRefusesReplacementWhileWaiting(t *testing.T) {
	h := newHarness(t)
	o := &readinessReplacement{fakeOrchard: h.orchard}
	h.runner.Orchard = o
	h.runner.ReadinessTimeout = 5 * time.Millisecond
	h.runner.ReadinessPollInterval = time.Millisecond
	previous := macDeleteAttempts
	macDeleteAttempts = 1
	defer func() { macDeleteAttempts = previous }()
	if code := h.runner.Run(context.Background(), shellRequest()); code != ExitLost {
		t.Fatalf("Run=%d", code)
	}
	if o.calls != 1 || len(h.orchard.deleted) != 0 || h.vm.created || len(h.vm.pushed) != 0 {
		t.Fatal("replacement identity was contacted or given job data")
	}
}
