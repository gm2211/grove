package install

import (
	"context"
	"errors"
	"net"

	"github.com/gm2211/grove/internal/fleet"
)

// NomadRelayTarget is where the broker relays job VMs' Nomad RPC: the control plane's, the host
// of nomad.url in this user's config when set, else of the grove server (the control-plane install
// runs Nomad beside it), on Nomad's RPC port. The host is resolved on every call, as the control
// plane resolves the address it gives VMs (fleet.ResolveNomadRPCAddress), so a name follows DNS.
func NomadRelayTarget(nomadURL, serverURL string, lookup func(ctx context.Context, network, host string) ([]net.IP, error)) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		raw := nomadURL
		if raw == "" {
			raw = serverURL
		}
		addr, err := fleet.NomadRPCAddressFromHTTPURL(raw)
		if err != nil {
			return "", err
		}
		if addr == "" {
			return "", errors.New("no control plane known: no nomad.url or server URL")
		}
		return fleet.ResolveNomadRPCAddress(ctx, addr, lookup)
	}
}
