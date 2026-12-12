package cli

import (
	"context"
	"net"
	"testing"
)

func TestNomadRelayTarget(t *testing.T) {
	lookup := func(_ context.Context, _, host string) ([]net.IP, error) {
		return map[string][]net.IP{
			"g-studio.tail.ts.net": {net.ParseIP("fd7a::1"), net.ParseIP("100.101.229.60")},
			"nomad.example":        {net.ParseIP("100.64.0.9")},
		}[host], nil
	}
	for _, tc := range []struct{ nomad, server, want string }{
		{"", "https://g-studio.tail.ts.net:8443", "100.101.229.60:4647"},
		{"https://nomad.example:4646", "https://g-studio.tail.ts.net:8443", "100.64.0.9:4647"},
	} {
		got, err := nomadRelayTarget(tc.nomad, tc.server, lookup)(context.Background())
		if err != nil || got != tc.want {
			t.Errorf("nomad %q server %q: %q, %v; want %q", tc.nomad, tc.server, got, err, tc.want)
		}
	}
	if _, err := nomadRelayTarget("", "", lookup)(context.Background()); err == nil {
		t.Error("no control plane known, yet a target")
	}
}
