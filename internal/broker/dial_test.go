package broker

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
)

func TestPublic(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8":              true,
		"140.82.112.6":         true,
		"2606:4700:4700::1111": true,
		"10.1.2.3":             false,
		"172.16.0.1":           false,
		"192.168.1.10":         false,
		"192.168.64.1":         false, // the VM bridge, i.e. the host
		"100.100.100.100":      false, // tailnet
		"100.64.0.1":           false,
		"127.0.0.1":            false,
		"169.254.169.254":      false,
		"0.0.0.0":              false,
		"224.0.0.1":            false,
		"255.255.255.255":      false,
		"198.18.0.1":           false,
		"::1":                  false,
		"::":                   false,
		"fd7a:115c:a1e0::1":    false, // tailnet
		"fc00::1":              false,
		"fe80::1":              false,
		"::ffff:10.0.0.1":      false,
		"::ffff:8.8.8.8":       true,
		"64:ff9b::a00:1":       false, // NAT64 of 10.0.0.1
		"2002:a00:1::1":        false, // 6to4 of 10.0.0.1
		"2001:0:4136:e378::1":  false, // Teredo
		"2001:db8::1":          false,
		"ff02::1":              false,
	} {
		if got := Public(netip.MustParseAddr(addr)); got != want {
			t.Errorf("Public(%s) = %t, want %t", addr, got, want)
		}
	}
}

func TestDialerOnlyDialsPublicAddresses(t *testing.T) {
	var dialed []string
	d := &Dialer{
		Lookup: func(_ context.Context, host string) ([]netip.Addr, error) {
			switch host {
			case "mixed.test":
				return []netip.Addr{netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("93.184.216.34")}, nil
			case "private.test":
				return []netip.Addr{netip.MustParseAddr("192.168.1.1"), netip.MustParseAddr("100.101.102.103")}, nil
			}
			return nil, errors.New("no such host")
		},
		Dial: func(_ context.Context, network, addr string) (net.Conn, error) {
			dialed = append(dialed, addr)
			a, b := net.Pipe()
			b.Close()
			return a, nil
		},
	}
	ctx := context.Background()
	if c, err := d.DialContext(ctx, "tcp", "mixed.test:443"); err != nil {
		t.Fatalf("mixed: %v", err)
	} else {
		c.Close()
	}
	if len(dialed) != 1 || dialed[0] != "93.184.216.34:443" {
		t.Fatalf("dialed %v, want only the public address, by IP", dialed)
	}
	for _, addr := range []string{"private.test:443", "10.0.0.1:22", "[::1]:80", "localhost:80", "foo.localhost:80", "192.168.64.1:3128"} {
		if _, err := d.DialContext(ctx, "tcp", addr); !errors.Is(err, ErrNotPublic) {
			t.Fatalf("%s: err = %v, want ErrNotPublic", addr, err)
		}
	}
	if _, err := d.DialContext(ctx, "udp", "8.8.8.8:53"); err == nil {
		t.Fatal("udp dial allowed")
	}
	if len(dialed) != 1 {
		t.Fatalf("refused destinations were dialed: %v", dialed)
	}
}

// A job must not reach the worker Mac or its neighbours through the broker by an address that
// happens to be public: the Mac's own global IPv6 address (which a job learns from any "what is my
// address" service), a public IPv4 address on one of its interfaces, or anything over IPv6.
func TestDialerRefusesThisMachineAndIPv6(t *testing.T) {
	var dialed []string
	d := &Dialer{
		Local: func() ([]netip.Prefix, error) {
			return []netip.Prefix{
				netip.MustParsePrefix("192.168.1.0/24"),
				netip.MustParsePrefix("203.0.114.0/24"), // a public IPv4 network this machine is on
				netip.MustParsePrefix("2600:1700:abcd:1200::/64"),
			}, nil
		},
		Lookup: func(_ context.Context, host string) ([]netip.Addr, error) {
			switch host {
			case "dual.test":
				return []netip.Addr{netip.MustParseAddr("2606:4700:4700::1111"), netip.MustParseAddr("1.1.1.1")}, nil
			case "v6only.test":
				return []netip.Addr{netip.MustParseAddr("2606:4700:4700::1111")}, nil
			case "points-home.test":
				return []netip.Addr{netip.MustParseAddr("203.0.114.7"), netip.MustParseAddr("2600:1700:abcd:1200::5")}, nil
			}
			return nil, errors.New("no such host")
		},
		Dial: func(_ context.Context, network, addr string) (net.Conn, error) {
			dialed = append(dialed, addr)
			a, b := net.Pipe()
			b.Close()
			return a, nil
		},
	}
	ctx := context.Background()
	for _, addr := range []string{
		"[2600:1700:abcd:1200:1c2d:3e4f:5a6b:7c8d]:22", // this Mac's own global IPv6 address
		"[2600:1700:abcd:1200::5]:445",                 // a neighbour on its IPv6 network
		"[2606:4700:4700::1111]:443",                   // IPv6 anywhere
		"[::ffff:203.0.114.9]:22",                      // its public IPv4 network, IPv4-mapped
		"203.0.114.9:22",
		"v6only.test:443",
		"points-home.test:22",
	} {
		if _, err := d.DialContext(ctx, "tcp", addr); !errors.Is(err, ErrNotPublic) {
			t.Errorf("%s: err = %v, want ErrNotPublic", addr, err)
		}
	}
	if len(dialed) != 0 {
		t.Fatalf("refused destinations were dialed: %v", dialed)
	}
	c, err := d.DialContext(ctx, "tcp", "dual.test:443")
	if err != nil {
		t.Fatalf("dual-stack host: %v", err)
	}
	c.Close()
	if len(dialed) != 1 || dialed[0] != "1.1.1.1:443" {
		t.Fatalf("dialed %v, want only the IPv4 address", dialed)
	}

	d.Local = func() ([]netip.Prefix, error) { return nil, errors.New("no interfaces") }
	if _, err := d.DialContext(ctx, "tcp", "1.1.1.1:443"); err == nil {
		t.Fatal("dialed without knowing this machine's addresses")
	}
}

// The real interface list must name this machine's own addresses, and never a network so wide it
// would make the internet local.
func TestInterfacePrefixes(t *testing.T) {
	prefixes, err := interfacePrefixes()
	if err != nil {
		t.Fatal(err)
	}
	if !onAttachedNetwork(netip.MustParseAddr("127.0.0.1"), prefixes) {
		t.Errorf("loopback is not in %v", prefixes)
	}
	for _, public := range []string{"1.1.1.1", "140.82.112.6", "93.184.216.34"} {
		if onAttachedNetwork(netip.MustParseAddr(public), prefixes) {
			t.Errorf("%s counts as attached: %v", public, prefixes)
		}
	}
	for _, p := range prefixes {
		if p.Bits() < 8 {
			t.Errorf("prefix %s is wider than /8", p)
		}
	}
}
