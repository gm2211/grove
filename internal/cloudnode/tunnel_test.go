package cloudnode

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/gm2211/grove/internal/fleet"
)

// fakeNode is a cloud node's sshd as `grove cloud-node setup` configures it: the grove user's one
// key, an exec that records its command and stdin, and remote forwarding on the address asked for.
type fakeNode struct {
	t       *testing.T
	addr    string
	hostKey ssh.Signer

	mu        sync.Mutex
	commands  []string
	stdins    [][]byte
	forwards  []string
	listeners []net.Listener
	conns     []*ssh.ServerConn
}

func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func startFakeNode(t *testing.T, allowed ssh.PublicKey) *fakeNode {
	t.Helper()
	f := &fakeNode{t: t, hostKey: newSigner(t)}
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if meta.User() == User && bytes.Equal(key.Marshal(), allowed.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, io.EOF
		},
	}
	cfg.AddHostKey(f.hostKey)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.addr = l.Addr().String()
	t.Cleanup(func() {
		l.Close()
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, fl := range f.listeners {
			fl.Close()
		}
		for _, c := range f.conns {
			c.Close()
		}
	})
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go f.handle(c, cfg)
		}
	}()
	return f
}

func (f *fakeNode) handle(c net.Conn, cfg *ssh.ServerConfig) {
	sc, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		c.Close()
		return
	}
	f.mu.Lock()
	f.conns = append(f.conns, sc)
	f.mu.Unlock()
	var mine []net.Listener
	var mineMu sync.Mutex
	go func() {
		// sshd drops a connection's remote forwards with it.
		_ = sc.Wait()
		mineMu.Lock()
		defer mineMu.Unlock()
		for _, fl := range mine {
			fl.Close()
		}
	}()
	go func() {
		for r := range reqs {
			switch r.Type {
			case "tcpip-forward":
				var p struct {
					Addr string
					Port uint32
				}
				if err := ssh.Unmarshal(r.Payload, &p); err != nil {
					r.Reply(false, nil)
					continue
				}
				addr := net.JoinHostPort(p.Addr, itoa(p.Port))
				fl, err := net.Listen("tcp", addr)
				if err != nil {
					r.Reply(false, nil)
					continue
				}
				f.mu.Lock()
				f.forwards = append(f.forwards, addr)
				f.listeners = append(f.listeners, fl)
				f.mu.Unlock()
				mineMu.Lock()
				mine = append(mine, fl)
				mineMu.Unlock()
				r.Reply(true, nil)
				go f.forward(sc, fl, p.Addr, p.Port)
			default:
				if r.WantReply {
					r.Reply(r.Type == "keepalive@openssh.com", nil)
				}
			}
		}
	}()
	for nc := range chans {
		if nc.ChannelType() != "session" {
			nc.Reject(ssh.Prohibited, "no")
			continue
		}
		ch, creqs, err := nc.Accept()
		if err != nil {
			continue
		}
		go func() {
			for r := range creqs {
				if r.Type != "exec" {
					r.Reply(false, nil)
					continue
				}
				var p struct{ Command string }
				_ = ssh.Unmarshal(r.Payload, &p)
				r.Reply(true, nil)
				in, _ := io.ReadAll(ch)
				f.mu.Lock()
				f.commands = append(f.commands, p.Command)
				f.stdins = append(f.stdins, in)
				f.mu.Unlock()
				ch.Write([]byte("applied\n"))
				status := make([]byte, 4)
				ch.SendRequest("exit-status", false, status)
				ch.Close()
				return
			}
		}()
	}
}

// forward hands every connection on fl to the control plane as a forwarded-tcpip channel, as
// sshd does for `ssh -R`.
func (f *fakeNode) forward(sc *ssh.ServerConn, fl net.Listener, host string, port uint32) {
	for {
		c, err := fl.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			payload := ssh.Marshal(struct {
				Addr       string
				Port       uint32
				OriginAddr string
				OriginPort uint32
			}{host, port, "127.0.0.1", 1})
			ch, reqs, err := sc.OpenChannel("forwarded-tcpip", payload)
			if err != nil {
				return
			}
			go ssh.DiscardRequests(reqs)
			defer ch.Close()
			go func() { _, _ = io.Copy(ch, c); ch.CloseWrite() }()
			_, _ = io.Copy(c, ch)
		}()
	}
}

func itoa(p uint32) string {
	b := make([]byte, 0, 6)
	return string(appendUint(b, p))
}

func appendUint(b []byte, p uint32) []byte {
	if p >= 10 {
		b = appendUint(b, p/10)
	}
	return append(b, byte('0'+p%10))
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

type harness struct {
	node    *fakeNode
	mgr     *Manager
	store   *Store
	homeIn  chan []byte
	pushes  int
	pushMu  sync.Mutex
	nomadRP string
}

func newHarness(t *testing.T, pinned func(f *fakeNode) ssh.PublicKey) *harness {
	t.Helper()
	signer := newSigner(t)
	f := startFakeNode(t, signer.PublicKey())
	h := &harness{node: f, homeIn: make(chan []byte, 8), nomadRP: freeAddr(t)}
	h.store = NewStore(filepath.Join(t.TempDir(), FileName))
	key := f.hostKey.PublicKey()
	if pinned != nil {
		key = pinned(f)
	}
	if err := h.store.Put(Node{Name: "cloud-1", Pool: "cloud", Address: f.addr, HostKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))), AddedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	home, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { home.Close() })
	go func() {
		for {
			c, err := home.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				buf := make([]byte, 5)
				n, _ := io.ReadFull(c, buf)
				h.homeIn <- buf[:n]
				c.Write([]byte("pong"))
			}()
		}
	}()
	h.mgr = &Manager{
		Store:  h.store,
		Signer: signer,
		Identity: func(ctx context.Context, name, pool string) (*fleet.NodeIdentity, error) {
			h.pushMu.Lock()
			h.pushes++
			h.pushMu.Unlock()
			return &fleet.NodeIdentity{Name: name, NodePool: pool, Key: "SECRET-KEY", IntroToken: "SECRET-INTRO", Servers: []string{h.nomadRP}}, nil
		},
		NomadRPC: h.nomadRP,
		DialHome: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != h.nomadRP {
				t.Errorf("DialHome to %q, want only the Nomad RPC address %q", addr, h.nomadRP)
			}
			return net.Dial("tcp", home.Addr().String())
		},
	}
	t.Cleanup(h.mgr.CloseAll)
	return h
}

func TestTunnel_PushesIdentityOnStdinAndCarriesNomadRPCHome(t *testing.T) {
	h := newHarness(t, nil)
	if err := h.mgr.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.node.mu.Lock()
	cmds, stdins, fwds := append([]string(nil), h.node.commands...), h.node.stdins, h.node.forwards
	h.node.mu.Unlock()
	if len(cmds) != 1 || cmds[0] != ApplyCommand {
		t.Fatalf("commands = %q, want one %q", cmds, ApplyCommand)
	}
	if strings.Contains(cmds[0], "SECRET") {
		t.Fatal("the identity went onto the command line")
	}
	var got fleet.NodeIdentity
	if err := json.Unmarshal(stdins[0], &got); err != nil || got.Key != "SECRET-KEY" || got.IntroToken != "SECRET-INTRO" {
		t.Fatalf("stdin = %q (%v), want the identity JSON", stdins[0], err)
	}
	if len(fwds) != 1 || fwds[0] != h.nomadRP {
		t.Fatalf("forwards = %q, want only %q", fwds, h.nomadRP)
	}

	// The node's Nomad client dials the control plane's RPC address (its loopback alias).
	c, err := net.Dial("tcp", h.nomadRP)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Write([]byte{NomadRPCTLSByte, 'p', 'i', 'n', 'g'})
	select {
	case in := <-h.homeIn:
		if !bytes.Equal(in, []byte{NomadRPCTLSByte, 'p', 'i', 'n', 'g'}) {
			t.Fatalf("home got %q", in)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the Nomad RPC connection never reached home")
	}
	reply := make([]byte, 4)
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(c, reply); err != nil || string(reply) != "pong" {
		t.Fatalf("reply = %q, %v", reply, err)
	}

	// A second tick within the renewal window pushes nothing new.
	if err := h.mgr.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h.pushes != 1 {
		t.Fatalf("pushes = %d, want 1", h.pushes)
	}
	st := h.mgr.Statuses()
	if len(st) != 1 || !st[0].Connected {
		t.Fatalf("statuses = %+v", st)
	}
}

func TestTunnel_RefusesWhatIsNotNomadRPC(t *testing.T) {
	h := newHarness(t, nil)
	if err := h.mgr.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, first := range [][]byte{[]byte("GET / HTTP/1.1\r\n"), {0x01}, {0x16, 0x03, 0x01}} {
		c, err := net.Dial("tcp", h.nomadRP)
		if err != nil {
			t.Fatal(err)
		}
		c.Write(first)
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if n, _ := c.Read(make([]byte, 8)); n != 0 {
			t.Fatalf("%q: got a reply", first)
		}
		c.Close()
	}
	select {
	case in := <-h.homeIn:
		t.Fatalf("home received %q from a connection that is not Nomad RPC", in)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestTunnel_RefusesAnotherHostKey(t *testing.T) {
	h := newHarness(t, func(*fakeNode) ssh.PublicKey { return newSigner(t).PublicKey() })
	err := h.mgr.Tick(context.Background())
	if err == nil {
		t.Fatal("connected to a node whose host key isn't the pinned one")
	}
	if h.pushes != 0 || len(h.node.commands) != 0 {
		t.Fatalf("pushed an identity (%d) or ran %q on an unpinned host", h.pushes, h.node.commands)
	}
}

func TestTunnel_SeverClosesAndStaysClosed(t *testing.T) {
	h := newHarness(t, nil)
	if err := h.mgr.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	names, err := h.mgr.Sever(time.Now())
	if err != nil || len(names) != 1 || names[0] != "cloud-1" {
		t.Fatalf("Sever = %v, %v", names, err)
	}
	if err := h.mgr.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h.pushes != 1 {
		t.Fatalf("pushes after sever = %d, want 1", h.pushes)
	}
	st := h.mgr.Statuses()
	if len(st) != 1 || st[0].Connected || !st[0].Severed {
		t.Fatalf("statuses = %+v, want severed and disconnected", st)
	}
	// The forward is gone with the connection: the node's client can't reach home any more.
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := net.Dial("tcp", h.nomadRP)
		if err != nil {
			break
		}
		c.Close()
		if time.Now().After(deadline) {
			t.Fatal("the node still forwards Nomad RPC home after the cutoff")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Adding the node again is the only way back.
	nodes, _ := h.store.List()
	if err := h.store.Put(nodes[0]); err != nil {
		t.Fatal(err)
	}
	if err := h.mgr.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h.pushes != 2 {
		t.Fatalf("pushes after re-adding = %d, want 2", h.pushes)
	}
}

func TestTunnel_RepushesWhileUnregistered(t *testing.T) {
	h := newHarness(t, nil)
	now := time.Now()
	h.mgr.Now = func() time.Time { return now }
	h.mgr.Registered = func(context.Context, string, string) (bool, error) { return false, nil }
	if err := h.mgr.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(pushUnregistered + time.Second)
	if err := h.mgr.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h.pushes != 2 {
		t.Fatalf("pushes = %d, want 2 for an unregistered node", h.pushes)
	}
	h.mgr.Registered = func(context.Context, string, string) (bool, error) { return true, nil }
	now = now.Add(pushUnregistered + time.Second)
	if err := h.mgr.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h.pushes != 2 {
		t.Fatalf("pushes = %d, want no new one for a registered node within 12h", h.pushes)
	}
}

func TestFetchHostKey_OnlyTheConfirmedFingerprint(t *testing.T) {
	f := startFakeNode(t, newSigner(t).PublicKey())
	want := ssh.FingerprintSHA256(f.hostKey.PublicKey())
	key, err := FetchHostKey(context.Background(), f.addr, want, nil)
	if err != nil || ssh.FingerprintSHA256(key) != want {
		t.Fatalf("FetchHostKey = %v, %v", key, err)
	}
	if _, err := FetchHostKey(context.Background(), f.addr, "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", nil); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("a mismatched fingerprint: %v", err)
	}
	if _, err := FetchHostKey(context.Background(), f.addr, "md5:aa:bb", nil); err == nil {
		t.Fatal("accepted a fingerprint that is not SHA256")
	}
	if len(f.commands) != 0 {
		t.Fatal("fetching a host key ran a command")
	}
}
