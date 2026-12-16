package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/tsauth"
)

// A worker's broker says on every sync whether its Mac's VM firewall is loaded, and the fleet
// reconciler keeps shared VMs off a Mac without one (fleet.VMFirewalls). Only the worker's own
// bound broker credential is listened to, and only the two known words.
func TestBrokerSyncReportsTheVMFirewall(t *testing.T) {
	h := newJoinHarness(t)
	fw := &fleet.VMFirewalls{}
	h.srv.opts.VMFirewalls = fw
	h.tail.nodes["100.64.0.20"] = tsauth.Identity{StableID: "nMAC1", Node: "mac-1.tail1234.ts.net"}
	got := h.join("mac-1", "100.64.0.20", false)

	sync := func(remote, state string) int {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/broker/entries", nil)
		req.Host = "grove.tail1234.ts.net:6120"
		req.RemoteAddr = remote
		req.Header.Set("Authorization", "Bearer "+got.BrokerToken)
		GroveReport{Version: "0.1.102", VMFirewall: state}.SetHeaders(req.Header)
		rec := httptest.NewRecorder()
		h.srv.ServeHTTP(rec, req)
		return rec.Code
	}

	for _, state := range []string{"", "off", "MISSING"} {
		if code := sync("100.64.0.20:5123", state); code != http.StatusOK {
			t.Fatalf("sync with state %q: %d", state, code)
		}
		if s := fw.State("mac-1"); s != "" {
			t.Fatalf("state %q was recorded as %q", state, s)
		}
	}

	// From another machine the credential is refused, and nothing is recorded.
	h.tail.nodes["100.64.0.66"] = tsauth.Identity{StableID: "nEVIL", Node: "laptop.tail1234.ts.net"}
	if code := sync("100.64.0.66:5123", fleet.VMFirewallMissing); code != http.StatusForbidden {
		t.Fatalf("from another machine: %d, want 403", code)
	}
	if s := fw.State("mac-1"); s != "" {
		t.Fatalf("a refused sync recorded %q", s)
	}

	for _, state := range []string{fleet.VMFirewallMissing, fleet.VMFirewallLoaded} {
		if code := sync("100.64.0.20:5123", state); code != http.StatusOK {
			t.Fatalf("sync: %d", code)
		}
		if s := fw.State("mac-1"); s != state {
			t.Fatalf("state = %q, want %q", s, state)
		}
	}
}
