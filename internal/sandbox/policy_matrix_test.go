//go:build unix

package sandbox

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/orchard"
)

// matrixOrchard records contact at the control boundary. It only delegates to
// local fake fixtures; this test has no network client or real worker access.
type matrixOrchard struct {
	*fakeOrchard
	execs, deletes atomic.Int64
}

func (o *matrixOrchard) Exec(ctx context.Context, vm string, command []string, opts orchard.ExecOptions) (orchard.ExecSession, error) {
	o.execs.Add(1)
	return o.fakeOrchard.Exec(ctx, vm, command, opts)
}

func (o *matrixOrchard) DeleteVM(ctx context.Context, vm, expectedUID string) error {
	o.deletes.Add(1)
	return o.fakeOrchard.DeleteVM(ctx, vm, expectedUID)
}

// Each row pairs an independently varied observed VM with a harmless synthetic
// job. This establishes software admission and lifecycle behavior, not physical
// hypervisor or packet-filter enforcement. Only the two valid configurations
// execute a job; all other rows must fail before any guest contact.
func TestRunnerOfflinePolicyMatrix(t *testing.T) {
	rules := [][]string{
		{"out @host", "out 0.0.0.0/0"},
		{"out @host"},
		{"out 0.0.0.0/0"},
		{"out @host", "out 0.0.0.0/0", "out 192.0.2.0/24"},
		{"out 0.0.0.0/0", "out @host"},
		nil,
	}
	type policyCase struct {
		os            string
		mask, network int
	}
	var cases []policyCase
	for _, guestOS := range []string{"linux", OSDarwin} {
		for mask := range 1 << 10 {
			for network := range rules {
				cases = append(cases, policyCase{guestOS, mask, network})
			}
		}
	}
	const expectedCases = 12288
	if len(cases) != expectedCases {
		t.Fatalf("case count = %d", len(cases))
	}
	slots := Slots{Dir: t.TempDir(), PerVM: 32} // old templates cannot admit extra jobs
	accepted, rejected := 0, 0
	for _, tc := range cases {
		caseName := fmt.Sprintf("os=%s mask=%010b network=%d", tc.os, tc.mask, tc.network)
		pool := "linux"
		if tc.os == OSDarwin {
			pool = "macos"
		}
		vm := sealedVM(pool + "-mac1-1")
		enabled := func(bit uint) bool { return tc.mask&(1<<bit) != 0 }
		vm.Headless, vm.NoClipboard, vm.NoAudio = enabled(0), enabled(1), enabled(2)
		vm.Nested = !enabled(3)
		if !enabled(4) {
			vm.HostDirs = []orchard.HostDir{{Name: "fixture", Path: "/fixture/not-mounted", ReadOnly: true}}
		}
		if !enabled(5) {
			vm.Bridged = "fixture-interface"
		}
		if !enabled(6) {
			vm.SoftnetAllow = []string{"out 192.0.2.0/24"}
		}
		vm.Softnet = enabled(7)
		if !enabled(8) {
			vm.Labels = nil
		}
		if !enabled(9) {
			vm.UID = ""
		}
		vm.SoftnetBlock = rules[tc.network]
		req := Request{Kind: KindShell, Pool: pool, OS: tc.os, AllocID: "alloc1", Image: "fixture-image:local", Script: "printf 'fixture ok\\n'\n"}
		safe := tc.mask == (1<<10)-1 && tc.network == 0
		o := &matrixOrchard{fakeOrchard: &fakeOrchard{vms: []orchard.VM{vm}}}
		var linux *fakeVM
		var mac *fakeMacVM
		if safe {
			if tc.os == OSDarwin {
				mac = newFakeMacVM(t)
				o.mac = map[string]*fakeMacVM{vm.Name: mac}
			} else {
				linux = newFakeVM()
				o.docker = map[string]*fakeVM{vm.Name: linux}
			}
		}
		r := &Runner{Orchard: o, Slots: slots, Stdout: io.Discard, Stderr: io.Discard, NoVMTimeout: time.Nanosecond, PollInterval: time.Millisecond, SlotWait: time.Millisecond}
		// Bound even a regression that accidentally selects an unsafe VM.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		code := r.Run(ctx, req)
		cancel()
		if !safe {
			rejected++
			if code != ExitLost || o.execs.Load() != 0 || o.deletes.Load() != 0 {
				t.Fatalf("%s: unsafe VM result=%d execs=%d deletes=%d", caseName, code, o.execs.Load(), o.deletes.Load())
			}
			continue
		}
		accepted++
		if code != 0 || o.execs.Load() == 0 || o.deletes.Load() != 1 || !o.wasDeleted(vm.Name) {
			t.Fatalf("%s: safe VM result=%d execs=%d deletes=%d", caseName, code, o.execs.Load(), o.deletes.Load())
		}
		if linux != nil {
			if !linux.spent || !linux.removed {
				t.Fatalf("%s: missing one-shot cleanup", caseName)
			}
			var create string
			for _, cmd := range linux.commands {
				if strings.Contains(cmd, "docker create ") {
					create = cmd
				}
			}
			for _, want := range []string{"--network none", "--pull never", "--cap-drop ALL", "--security-opt no-new-privileges"} {
				if !strings.Contains(create, want) {
					t.Fatalf("%s: missing %s", caseName, want)
				}
			}
		} else if !mac.ran(macSpentMarker) || !mac.ran("nohup /bin/bash -c ") || mac.ran("docker ") {
			t.Fatalf("%s: incorrect macOS lifecycle", caseName)
		}
		if claimed, err := slots.claim(vm.UID); claimed || err != nil {
			t.Fatalf("%s: retired identity reusable: claimed=%v err=%v", caseName, claimed, err)
		}
	}
	if accepted != 2 || rejected != 12286 {
		t.Fatalf("accepted=%d rejected=%d", accepted, rejected)
	}
	t.Logf("Executed %d distinct OS/policy/request cases: %d rejected before guest contact; %d complete fake job lifecycles retired", len(cases), rejected, accepted)
}
