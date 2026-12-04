package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/install"
)

func statusWithPeers(peers map[string]string) *install.TailscaleStatus {
	st := &install.TailscaleStatus{BackendState: "Running"}
	st.Self.TailscaleIPs = []string{"100.64.0.9"}
	st.Self.DNSName = "new-mac.ts.net."
	st.Peer = map[string]struct {
		DNSName      string   `json:"DNSName"`
		TailscaleIPs []string `json:"TailscaleIPs"`
		Online       bool     `json:"Online"`
	}{}
	for name, ip := range peers {
		st.Peer[name] = struct {
			DNSName      string   `json:"DNSName"`
			TailscaleIPs []string `json:"TailscaleIPs"`
			Online       bool     `json:"Online"`
		}{name, []string{ip}, true}
	}
	return st
}

// Right after sign-in the Mac sees no peers; a few seconds later the control plane appears.
// Setup must find it rather than report that none exists.
func TestDiscoverGroveWaitingFindsLatePeer(t *testing.T) {
	reads := 0
	refresh := func(context.Context) (*install.TailscaleStatus, error) {
		reads++
		if reads < 3 {
			return statusWithPeers(nil), nil
		}
		return statusWithPeers(map[string]string{"g-studio.ts.net.": "100.101.229.60"}), nil
	}
	probe := func(_ context.Context, base string) bool { return base == "http://100.101.229.60:6130" }
	var out bytes.Buffer
	found, _ := discoverGroveWaiting(context.Background(), statusWithPeers(nil), refresh, probe, &out, time.Second, time.Millisecond)
	if len(found) != 1 || found[0].Name != "g-studio.ts.net" {
		t.Fatalf("found = %+v", found)
	}
	if !strings.Contains(out.String(), "Looking for the Grove control plane") {
		t.Errorf("no progress line: %q", out.String())
	}
}

// When nothing turns up, the error explains what to check and never tells a joining Mac to
// create a control plane (a second one would clash with the one it can't see yet).
func TestNoGroveFoundNeverSuggestsANewControlPlane(t *testing.T) {
	refresh := func(context.Context) (*install.TailscaleStatus, error) { return statusWithPeers(nil), nil }
	found, st := discoverGroveWaiting(context.Background(), statusWithPeers(nil), refresh, func(context.Context, string) bool { return false }, &bytes.Buffer{}, 10*time.Millisecond, time.Millisecond)
	if len(found) != 0 {
		t.Fatalf("found = %+v", found)
	}
	for _, tc := range []struct {
		st   *install.TailscaleStatus
		want string
	}{
		{st, "can't see any other device"},
		{statusWithPeers(map[string]string{"laptop.ts.net.": "100.64.0.2"}), "none answered as Grove"},
	} {
		err := noGroveFound(tc.st)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("err = %v, want %q", err, tc.want)
		}
		if strings.Contains(err.Error(), "control-plane`") || strings.Contains(err.Error(), "--role") {
			t.Fatalf("suggests creating a control plane: %v", err)
		}
	}
	if _, err := chooseGrove(nil, strings.NewReader(""), &bytes.Buffer{}, true, false); err == nil || strings.Contains(err.Error(), "--role") {
		t.Fatalf("chooseGrove(none) = %v", err)
	}
}
