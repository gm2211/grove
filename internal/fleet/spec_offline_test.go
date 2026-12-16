package fleet

import (
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/conformance"
	"github.com/gm2211/grove/internal/orchard"
)

// TestSpec_OfflineVM compares the actual admission predicate with the Lean model.
// This checks configuration conformance, not live hypervisor enforcement.
func TestSpec_OfflineVM(t *testing.T) {
	bin := conformance.LeanBinary(t)
	// Use literal policies so a change in the production policy cannot silently
	// change both the generated corpus and the expected accepted baseline.
	policies := [][]string{
		{"out @host", "out 0.0.0.0/0"},
		nil, {}, {"out @host"}, {"out 0.0.0.0/0"},
		{"out 0.0.0.0/0", "out @host"},
		{"out @host", "out 0.0.0.0/0", "out 10.0.0.0/8"},
		{"out @host", "out @host", "out 0.0.0.0/0"},
		{"out @host", "out 0.0.0.0/0", "out 0.0.0.0/0"},
		{"out @host", "out ::/0"},
		{"in @host", "out 0.0.0.0/0"},
		{"out @host ", "out 0.0.0.0/0"},
		{"out @host", " out 0.0.0.0/0"},
		{"OUT @host", "out 0.0.0.0/0"},
		{"out @host", "out 0.0.0.0/00"},
		{"out @host", "out 0.0.0.0/0", ""},
		{""}, {"garbage"},
	}
	var queries, want []string
	accepted := 0
	for mask := 0; mask < 256; mask++ {
		bit := func(n uint) bool { return mask&(1<<n) != 0 }
		for _, label := range []string{"v1", "", "v2"} {
			for _, policy := range policies {
				vm := orchard.VM{Headless: bit(0), NoClipboard: bit(1), NoAudio: bit(2), Nested: bit(3), Softnet: bit(7), SoftnetBlock: policy}
				if label != "" {
					vm.Labels = map[string]string{"grove-offline": label}
				}
				if bit(4) {
					vm.HostDirs = []orchard.HostDir{{Name: "synthetic", Path: "/synthetic", ReadOnly: true}}
				}
				if bit(5) {
					vm.Bridged = "synthetic0"
				}
				if bit(6) {
					vm.SoftnetAllow = []string{"out 192.0.2.1"}
				}
				fields := []string{"vm", label}
				for n := uint(0); n < 8; n++ {
					fields = append(fields, conformance.Bit(bit(n)))
				}
				fields = append(fields, policy...)
				queries = append(queries, strings.Join(fields, "\t"))
				answer := "refused"
				if IsolatedVM(vm) {
					answer = "ok"
					accepted++
				}
				want = append(want, answer)
			}
		}
	}
	if accepted != 1 || len(queries) != 256*3*len(policies) {
		t.Fatalf("corpus must contain exactly one accepted baseline and all combinations: accepted=%d total=%d", accepted, len(queries))
	}
	bin.Compare(t, queries, want)
}
