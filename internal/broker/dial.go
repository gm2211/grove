package broker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
)

// nonPublic lists the ranges a job may never reach through the broker: the tailnet, the home LAN,
// the host itself and every other special-purpose block. A job VM is already fenced off these by
// its own firewall; the broker dials from the host, which is not, so it must refuse them itself.
var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // CGNAT, and the tailnet
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("64:ff9b::/96"),   // NAT64: embeds an IPv4 address of any kind
	netip.MustParsePrefix("64:ff9b:1::/48"), // local NAT64
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001::/32"), // Teredo
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"), // 6to4: embeds an IPv4 address of any kind
	netip.MustParsePrefix("fc00::/7"),  // ULA, and the tailnet
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("ff00::/8"),
}

// Public reports whether a is an address on the public internet, the only kind of address the
// broker connects a job to.
func Public(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || !a.IsGlobalUnicast() {
		return false
	}
	for _, p := range nonPublic {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// ErrNotPublic is returned when a destination resolves to no public address.
var ErrNotPublic = errors.New("destination is not on the public internet")

// Dialer connects only to public IPv4 addresses that are neither this machine's own nor on a
// network it is attached to. It resolves a host name itself and dials the address it checked, so
// a name that re-resolves to a private address between check and dial (DNS rebinding) can't slip
// through.
//
// A public address is not enough: the broker dials from the host, so the host's own global
// address reaches every service it listens on, and a neighbour's global address reaches a machine
// the router's firewall hides from the internet. IPv6 makes both ordinary (every Mac on a home
// network with IPv6 has a global address), and no list of ranges tells a home's other IPv6
// networks from the internet's, so IPv6 is not dialed at all: the guests are IPv4-only, and the
// host firewall closes IPv6 to them for the same reason (internal/install/hostfirewall.go).
type Dialer struct {
	// Local lists this machine's addresses with the networks they are on; nil means its
	// interfaces. A failure refuses every destination.
	Local func() ([]netip.Prefix, error)
	// Lookup resolves a host name; nil means the system resolver.
	Lookup func(ctx context.Context, host string) ([]netip.Addr, error)
	// Dial opens the connection; nil means a net.Dialer with a 30-second timeout.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
}

// DialContext dials addr ("host:port") over TCP if host is, or resolves to, a public address.
// Addresses that aren't public are skipped; if none is left, it fails with ErrNotPublic.
func (d *Dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, fmt.Errorf("broker: refusing %s connection", network)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	addrs, err := d.ResolvePublicIPv4(ctx, host)
	if err != nil {
		return nil, err
	}
	dial := d.Dial
	if dial == nil {
		dial = (&net.Dialer{Timeout: dialTimeout}).DialContext
	}
	var firstErr error
	for _, a := range addrs {
		conn, err := dial(ctx, "tcp", net.JoinHostPort(a.String(), port))
		if err == nil {
			return conn, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return nil, firstErr
}

// ResolvePublicIPv4 returns only non-local public IPv4 addresses. The caller
// must pin the returned address for the connection instead of resolving again.
func (d *Dialer) ResolvePublicIPv4(ctx context.Context, host string) ([]netip.Addr, error) {
	host = strings.TrimSuffix(strings.Trim(host, "[]"), ".")
	var addrs []netip.Addr
	if a, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{a}
	} else {
		if host == "" || strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
			return nil, fmt.Errorf("%w: %q", ErrNotPublic, host)
		}
		lookup := d.Lookup
		if lookup == nil {
			lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
				return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			}
		}
		if addrs, err = lookup(ctx, host); err != nil {
			return nil, err
		}
	}
	local := d.Local
	if local == nil {
		local = interfacePrefixes
	}
	attached, err := local()
	if err != nil {
		return nil, fmt.Errorf("broker: cannot list this machine's addresses, so no destination is known to be away from it: %w", err)
	}
	public := addrs[:0:0]
	ipv6 := false
	for _, a := range addrs {
		a = a.Unmap()
		switch {
		case !Public(a) || onAttachedNetwork(a, attached):
		case !a.Is4():
			ipv6 = true
		default:
			public = append(public, a)
		}
	}
	if len(public) == 0 {
		if ipv6 {
			return nil, fmt.Errorf("%w: %s has only IPv6 addresses, which the broker does not connect to", ErrNotPublic, host)
		}
		return nil, fmt.Errorf("%w: %s", ErrNotPublic, host)
	}
	return public, nil
}

// onAttachedNetwork reports whether a is one of this machine's addresses or on a network one of
// its interfaces is attached to.
func onAttachedNetwork(a netip.Addr, attached []netip.Prefix) bool {
	for _, p := range attached {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// interfacePrefixes lists every address of this machine's interfaces, each with the network it is
// on. A mask shorter than /8 (a tunnel that claims the whole internet) counts as the address alone,
// so it can't make every destination local.
func interfacePrefixes() ([]netip.Prefix, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, ia := range addrs {
		n, ok := ia.(*net.IPNet)
		if !ok {
			continue
		}
		ip, ok := netip.AddrFromSlice(n.IP)
		if !ok {
			continue
		}
		ip = ip.Unmap()
		bits := ip.BitLen()
		if ones, size := n.Mask.Size(); size != 0 {
			// A 16-byte mask on an IPv4 address counts its first 96 bits too.
			if ones -= size - ip.BitLen(); ones >= 8 && ones <= bits {
				bits = ones
			}
		}
		out = append(out, netip.PrefixFrom(ip, bits).Masked())
	}
	return out, nil
}
