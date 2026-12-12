package broker

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// relayHarness serves a Proxy on a split listener whose relay sends Nomad RPC to a fake Nomad
// server: a TCP echo that records the first byte it got.
type relayHarness struct {
	addr  string
	first chan byte
	dials chan string
}

func newRelayHarness(t *testing.T, target string) *relayHarness {
	t.Helper()
	h := &relayHarness{first: make(chan byte, 4), dials: make(chan string, 4)}

	nomad, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nomad.Close() })
	go func() {
		for {
			c, err := nomad.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				var b [1]byte
				if _, err := io.ReadFull(c, b[:]); err != nil {
					return
				}
				h.first <- b[0]
				io.Copy(c, c)
			}()
		}
	}()

	ca, err := LoadOrCreateCA("")
	if err != nil {
		t.Fatal(err)
	}
	relay := &NomadRelay{
		Target: func(context.Context) (string, error) { return target, nil },
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			h.dials <- address
			return (&net.Dialer{}).DialContext(ctx, network, nomad.Addr().String())
		},
	}
	proxy := &Proxy{Store: NewStore(0), CA: ca, NomadRelay: true}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go proxy.Serve(ctx, relay.Split(ctx, l))
	h.addr = l.Addr().String()
	return h
}

func TestNomadRelayCarriesRPCToTheControlPlane(t *testing.T) {
	h := newRelayHarness(t, "100.101.229.60:4647")
	c, err := net.Dial("tcp", h.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte{NomadRPCTLSByte, 'h', 'i'}); err != nil {
		t.Fatal(err)
	}
	if got := <-h.dials; got != "100.101.229.60:4647" {
		t.Fatalf("relay dialed %q, want the control plane's Nomad RPC", got)
	}
	if got := <-h.first; got != NomadRPCTLSByte {
		t.Fatalf("Nomad got first byte %#x, want the client's RpcTLS byte", got)
	}
	buf := make([]byte, 2)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "hi" {
		t.Fatalf("relay did not carry bytes both ways: %q, %v", buf, err)
	}
}

func TestNomadRelayLeavesHTTPToTheProxy(t *testing.T) {
	h := newRelayHarness(t, "100.101.229.60:4647")
	for path, want := range map[string]string{"/nomad-relay": NomadRelayMarker + "\n", "/healthz": `"ok":true`} {
		resp, err := http.Get("http://" + h.addr + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), want) {
			t.Fatalf("GET %s = %d %q, want %q", path, resp.StatusCode, body, want)
		}
	}
	select {
	case d := <-h.dials:
		t.Fatalf("an HTTP request was relayed to %s", d)
	default:
	}
}

func TestNomadRelayRefusesAnyTargetButNomadRPC(t *testing.T) {
	for _, target := range []string{"100.101.229.60:22", "0.0.0.0:4647", "control-plane:4647", "224.0.0.1:4647"} {
		h := newRelayHarness(t, target)
		c, err := net.Dial("tcp", h.addr)
		if err != nil {
			t.Fatal(err)
		}
		c.SetDeadline(time.Now().Add(5 * time.Second))
		c.Write([]byte{NomadRPCTLSByte})
		if _, err := bufio.NewReader(c).ReadByte(); err == nil {
			t.Errorf("target %q: relay answered", target)
		}
		c.Close()
		select {
		case d := <-h.dials:
			t.Errorf("target %q: relay dialed %s", target, d)
		default:
		}
	}
}

func TestProxyWithoutRelayHasNoMarker(t *testing.T) {
	ca, err := LoadOrCreateCA("")
	if err != nil {
		t.Fatal(err)
	}
	p := &Proxy{Store: NewStore(0), CA: ca}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Serve(ctx, l)
	resp, err := http.Get("http://" + l.Addr().String() + "/nomad-relay")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /nomad-relay without a relay = %d, want 404", resp.StatusCode)
	}
}
