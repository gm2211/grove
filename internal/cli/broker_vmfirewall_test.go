package cli

import (
	"context"
	"testing"

	"github.com/gm2211/grove/internal/fleet"
)

// The control plane deletes a Mac's idle shared VMs when its broker says "missing", so one odd
// answer must not say it: only two checks in a row do, and a loaded answer clears the count.
func TestCachedVMFirewallNeedsTwoMissesInARow(t *testing.T) {
	answers := []string{fleet.VMFirewallLoaded, fleet.VMFirewallMissing, fleet.VMFirewallLoaded,
		fleet.VMFirewallMissing, fleet.VMFirewallMissing, fleet.VMFirewallLoaded}
	want := []string{fleet.VMFirewallLoaded, fleet.VMFirewallLoaded, fleet.VMFirewallLoaded,
		fleet.VMFirewallLoaded, fleet.VMFirewallMissing, fleet.VMFirewallLoaded}
	i := 0
	state := cachedVMFirewall(0, func(context.Context) string { i++; return answers[i-1] })
	for n, w := range want {
		if got := state(context.Background()); got != w {
			t.Fatalf("report %d = %q, want %q", n, got, w)
		}
	}

	// A broker that starts on a Mac with no firewall says nothing first, then "missing".
	state = cachedVMFirewall(0, func(context.Context) string { return fleet.VMFirewallMissing })
	if got := state(context.Background()); got != "" {
		t.Fatalf("first report = %q, want none", got)
	}
	if got := state(context.Background()); got != fleet.VMFirewallMissing {
		t.Fatalf("second report = %q, want missing", got)
	}
}
