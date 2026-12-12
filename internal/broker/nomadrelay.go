package broker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"
)

// NomadRPCTLSByte is the first byte a Nomad client sends on an RPC connection it is about to wrap
// in TLS (Nomad's helper/pool RpcTLS). grove's Nomad runs with mutual TLS on RPC, so it is the
// only RPC connection a shared VM's client makes; no HTTP request starts with it.
const NomadRPCTLSByte = 0x04

// NomadRPCPort is the only port a relayed connection goes to: Nomad RPC on the control plane.
const NomadRPCPort = 4647

// NomadRelayMarker is what GET /nomad-relay answers when this broker relays Nomad RPC. A VM's
// enrolment redirects its Nomad client's RPC to the broker only after seeing it, so a VM on a
// worker whose broker predates the relay keeps dialing the control plane directly.
const NomadRelayMarker = "grove-nomad-relay/1"

const (
	// relaySniffTimeout is how long a new connection on the broker's port may wait before sending
	// its first byte. HTTP clients and Nomad's client both speak first.
	relaySniffTimeout = 10 * time.Second
	// maxRelays caps the Nomad RPC connections relayed at once. A Nomad client multiplexes its RPC
	// over one or two connections, so this is many VMs' worth.
	maxRelays = 256
)

// NomadRelay carries a job VM's Nomad RPC to the control plane from this Mac, for a Mac whose
// network doesn't carry its VMs' NAT'd traffic to the control plane (a Tailscale whose tunnel
// takes only the Mac's own connections). It is a byte relay: the client's mutual TLS with the
// Nomad server runs end to end through it, so it sees no key and can't impersonate either side,
// and the server still admits only a client with grove's certificate and an introduction token.
//
// The destination is fixed by this worker's configuration (Target), never by the connection, and
// is always port NomadRPCPort: the relay reaches nothing a VM couldn't already reach directly
// through the host firewall's Nomad RPC pass.
type NomadRelay struct {
	// Target is the control plane's Nomad RPC address, ip:port. It is asked on every connection,
	// so a control plane whose address changes is followed.
	Target func(ctx context.Context) (string, error)
	// Dial dials the target; nil means a net.Dialer with dialTimeout. Tests replace it.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
	Log  *slog.Logger

	mu     sync.Mutex
	active int
}

// Split serves Nomad RPC connections of l itself and returns a listener of every other connection,
// each with its first byte put back, for the HTTP proxy. Closing the returned listener closes l.
// A nil relay relays nothing: every connection goes to the proxy.
func (r *NomadRelay) Split(ctx context.Context, l net.Listener) net.Listener {
	s := &splitListener{Listener: l, conns: make(chan net.Conn), done: make(chan struct{})}
	go s.run(ctx, r)
	return s
}

func (r *NomadRelay) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.Default()
}

func (r *NomadRelay) acquire() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active >= maxRelays {
		return false
	}
	r.active++
	return true
}

func (r *NomadRelay) release() {
	r.mu.Lock()
	r.active--
	r.mu.Unlock()
}

// relay carries client, whose first byte was first, to the control plane's Nomad RPC.
func (r *NomadRelay) relay(ctx context.Context, client net.Conn, first byte) {
	defer client.Close()
	if !r.acquire() {
		r.log().Warn("broker: too many Nomad RPC relays; refusing one", "src", client.RemoteAddr())
		return
	}
	defer r.release()
	target, err := r.target(ctx)
	if err != nil {
		r.log().Warn("broker: no control plane to relay Nomad RPC to", "err", err)
		return
	}
	dial := r.Dial
	if dial == nil {
		dial = (&net.Dialer{Timeout: dialTimeout}).DialContext
	}
	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	upstream, err := dial(dctx, "tcp", target)
	cancel()
	if err != nil {
		r.log().Warn("broker: dialing the control plane's Nomad RPC failed", "target", target, "src", client.RemoteAddr(), "err", err)
		return
	}
	if _, err := upstream.Write([]byte{first}); err != nil {
		upstream.Close()
		return
	}
	r.log().Debug("broker: relaying Nomad RPC", "src", client.RemoteAddr(), "target", target)
	splice(client, upstream)
}

// target is Target's answer, checked: an IP address (never a name to resolve here), not
// unspecified or multicast, on NomadRPCPort.
func (r *NomadRelay) target(ctx context.Context) (string, error) {
	if r.Target == nil {
		return "", errors.New("no relay target")
	}
	t, err := r.Target(ctx)
	if err != nil {
		return "", err
	}
	ap, err := netip.ParseAddrPort(t)
	if err != nil {
		return "", fmt.Errorf("relay target %q is not ip:port: %w", t, err)
	}
	if a := ap.Addr(); a.IsUnspecified() || a.IsMulticast() {
		return "", fmt.Errorf("relay target %q is not a host address", t)
	}
	if ap.Port() != NomadRPCPort {
		return "", fmt.Errorf("relay target %q is not Nomad RPC (port %s)", t, strconv.Itoa(NomadRPCPort))
	}
	return ap.String(), nil
}

// splitListener is the listener Split returns.
type splitListener struct {
	net.Listener
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once

	mu  sync.Mutex
	err error
}

func (s *splitListener) run(ctx context.Context, r *NomadRelay) {
	for {
		c, err := s.Listener.Accept()
		if err != nil {
			s.mu.Lock()
			s.err = err
			s.mu.Unlock()
			s.closeDone()
			return
		}
		go s.sort(ctx, r, c)
	}
}

// sort reads c's first byte and sends c to the relay or the proxy.
func (s *splitListener) sort(ctx context.Context, r *NomadRelay, c net.Conn) {
	c.SetReadDeadline(time.Now().Add(relaySniffTimeout))
	var b [1]byte
	if _, err := c.Read(b[:]); err != nil {
		c.Close()
		return
	}
	c.SetReadDeadline(time.Time{})
	if b[0] == NomadRPCTLSByte && r != nil {
		r.relay(ctx, c, b[0])
		return
	}
	select {
	case s.conns <- &peekedConn{Conn: c, first: b[:]}:
	case <-s.done:
		c.Close()
	}
}

func (s *splitListener) Accept() (net.Conn, error) {
	select {
	case c := <-s.conns:
		return c, nil
	case <-s.done:
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.err != nil {
			return nil, s.err
		}
		return nil, net.ErrClosed
	}
}

func (s *splitListener) closeDone() { s.once.Do(func() { close(s.done) }) }

func (s *splitListener) Close() error {
	s.closeDone()
	return s.Listener.Close()
}

// peekedConn gives back the bytes Split read before the rest of the connection.
type peekedConn struct {
	net.Conn
	first []byte
}

func (c *peekedConn) Read(b []byte) (int, error) {
	if len(c.first) > 0 {
		n := copy(b, c.first)
		c.first = c.first[n:]
		return n, nil
	}
	return c.Conn.Read(b)
}
