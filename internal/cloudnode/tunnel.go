package cloudnode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/secfile"
)

// NomadRPCTLSByte is the first byte of every Nomad RPC connection grove's Nomad accepts (mutual
// TLS on RPC: Nomad's RpcTLS). The tunnel carries a connection only once it has seen it.
const NomadRPCTLSByte = 0x04

const (
	// pushEvery is how often a registered node gets a fresh identity: its certificate lives a day
	// (pki.NodeCertValidity), so at half-life, as Enrol renews a VM's.
	pushEvery = 12 * time.Hour
	// pushUnregistered is how often a node that hasn't registered gets one (each mints an
	// introduction token).
	pushUnregistered = 10 * time.Minute
	// maxConns caps the Nomad RPC connections one node may hold through its tunnel at once.
	maxConns = 16
	// sniffTimeout is how long a connection may take to send its first byte.
	sniffTimeout = 10 * time.Second
	// maxApplyOutput bounds what the node's apply may print back.
	maxApplyOutput = 4096
	keepAliveEvery = 30 * time.Second
)

// Manager keeps one tunnel to every live cloud node. grove serve ticks it.
type Manager struct {
	Store *Store
	// Signer is the control plane's cloud-node SSH key (LoadOrCreateKey).
	Signer ssh.Signer
	// Identity issues name's Nomad identity in pool (fleet.GPUNodeEnroller.IdentityIn).
	Identity func(ctx context.Context, name, pool string) (*fleet.NodeIdentity, error)
	// Registered reports whether name has a live Nomad node in pool.
	Registered func(ctx context.Context, name, pool string) (bool, error)
	// NomadRPC is the control plane's Nomad RPC address, ip:4647: what the node's client dials
	// (an alias on its loopback) and where the tunnel delivers it at home.
	NomadRPC string
	// Dial dials a node's SSH address, and DialHome the Nomad RPC address; nil is a net.Dialer.
	Dial     func(ctx context.Context, network, addr string) (net.Conn, error)
	DialHome func(ctx context.Context, network, addr string) (net.Conn, error)
	Now      func() time.Time
	Log      *slog.Logger
	// StatusPath, when set, is where Tick writes Statuses (0600) for `grove cloud list`, which
	// runs in another process. It holds names, addresses and times, never a credential.
	StatusPath string

	mu       sync.Mutex
	tunnels  map[string]*tunnel
	problems map[string]string
}

type tunnel struct {
	node       Node
	client     *ssh.Client
	listener   net.Listener
	lastPush   time.Time
	registered bool
	closed     chan struct{}
	once       sync.Once
	conns      sync.WaitGroup
	slots      chan struct{}
}

func (t *tunnel) close() {
	t.once.Do(func() {
		close(t.closed)
		if t.listener != nil {
			t.listener.Close()
		}
		t.client.Close()
	})
}

func (t *tunnel) dead() bool {
	select {
	case <-t.closed:
		return true
	default:
		return false
	}
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Manager) log() *slog.Logger {
	if m.Log != nil {
		return m.Log
	}
	return slog.Default()
}

// Status is one node's tunnel as Tick last left it.
type Status struct {
	Name       string     `json:"name"`
	Pool       string     `json:"pool"`
	Address    string     `json:"address"`
	Connected  bool       `json:"connected"`
	Registered bool       `json:"registered"`
	Severed    bool       `json:"severed,omitempty"`
	LastPush   *time.Time `json:"lastPush,omitempty"`
	// Problem is the last tick's error for this node, printable ASCII.
	Problem string `json:"problem,omitempty"`
}

// Statuses is every stored node with its tunnel's state.
func (m *Manager) Statuses() []Status {
	nodes, _ := m.Store.List()
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Status
	for _, n := range nodes {
		st := Status{Name: n.Name, Pool: n.Pool, Address: n.Address, Severed: n.SeveredAt != nil, Problem: m.problems[n.Name]}
		if t := m.tunnels[n.Name]; t != nil && !t.dead() {
			st.Connected = true
			st.Registered = t.registered
			if !t.lastPush.IsZero() {
				lp := t.lastPush
				st.LastPush = &lp
			}
		}
		out = append(out, st)
	}
	return out
}

// StatusFileName is where grove serve writes the tunnels' state, next to FileName.
const StatusFileName = "cloud-nodes-status.json"

func (m *Manager) writeStatus() error {
	b, err := json.MarshalIndent(m.Statuses(), "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(m.StatusPath, append(b, '\n'))
}

// ReadStatus reads what grove serve last wrote to path.
func ReadStatus(path string) ([]Status, error) {
	b, err := secfile.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []Status
	return out, json.Unmarshal(b, &out)
}

// Tick brings the tunnels in line with the store: one per live node, none for a severed or removed
// one, and each node's identity pushed when it is due.
func (m *Manager) Tick(ctx context.Context) error {
	nodes, err := m.Store.List()
	if err != nil {
		return err
	}
	live := map[string]Node{}
	for _, n := range nodes {
		if n.SeveredAt == nil {
			live[n.Name] = n
		}
	}
	m.mu.Lock()
	if m.tunnels == nil {
		m.tunnels = map[string]*tunnel{}
	}
	for name, t := range m.tunnels {
		n, ok := live[name]
		if !ok || t.dead() || n.Address != t.node.Address || n.HostKey != t.node.HostKey || n.Pool != t.node.Pool {
			t.close()
			delete(m.tunnels, name)
		}
	}
	m.mu.Unlock()

	var errs []error
	problems := map[string]string{}
	for _, n := range nodes {
		if n.SeveredAt != nil {
			continue
		}
		if err := m.tickNode(ctx, n); err != nil {
			errs = append(errs, fmt.Errorf("cloud node %s: %w", n.Name, err))
			problems[n.Name] = printable(err.Error())
		}
	}
	m.mu.Lock()
	m.problems = problems
	m.mu.Unlock()
	if m.StatusPath != "" {
		if err := m.writeStatus(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (m *Manager) tickNode(ctx context.Context, n Node) error {
	m.mu.Lock()
	t := m.tunnels[n.Name]
	m.mu.Unlock()
	if t == nil {
		var err error
		if t, err = m.connect(ctx, n); err != nil {
			return err
		}
		m.mu.Lock()
		m.tunnels[n.Name] = t
		m.mu.Unlock()
	}
	now := m.now()
	if m.Registered != nil {
		if reg, err := m.Registered(ctx, n.Name, n.Pool); err == nil {
			m.mu.Lock()
			t.registered = reg
			m.mu.Unlock()
		}
	}
	m.mu.Lock()
	last, registered := t.lastPush, t.registered
	m.mu.Unlock()
	due := last.IsZero() || now.Sub(last) >= pushEvery || (!registered && now.Sub(last) >= pushUnregistered)
	if due {
		if err := m.push(ctx, t); err != nil {
			return err
		}
		m.mu.Lock()
		t.lastPush = now
		m.mu.Unlock()
	}
	if t.listener == nil {
		// Only once the node has its identity (and so the alias on its loopback) can its sshd
		// listen on the control plane's Nomad RPC address.
		l, err := t.client.Listen("tcp", m.NomadRPC)
		if err != nil {
			return fmt.Errorf("ask the node to carry Nomad RPC home: %w", err)
		}
		t.listener = l
		go m.serve(t)
	}
	return nil
}

func (m *Manager) connect(ctx context.Context, n Node) (*tunnel, error) {
	if m.Signer == nil {
		return nil, errors.New("no cloud-node SSH key")
	}
	if _, err := netip.ParseAddrPort(m.NomadRPC); err != nil {
		return nil, fmt.Errorf("the control plane's Nomad RPC address %q is not ip:port", m.NomadRPC)
	}
	hostKey, err := n.PublicHostKey()
	if err != nil {
		return nil, err
	}
	dial := m.Dial
	if dial == nil {
		dial = (&net.Dialer{Timeout: 15 * time.Second}).DialContext
	}
	conn, err := dial(ctx, "tcp", n.Address)
	if err != nil {
		return nil, err
	}
	cfg := &ssh.ClientConfig{
		User:              User,
		Auth:              []ssh.AuthMethod{ssh.PublicKeys(m.Signer)},
		HostKeyCallback:   ssh.FixedHostKey(hostKey),
		HostKeyAlgorithms: hostKeyAlgorithms(hostKey),
		Timeout:           15 * time.Second,
	}
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	c, chans, reqs, err := ssh.NewClientConn(conn, n.Address, cfg)
	if err != nil {
		conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	t := &tunnel{node: n, client: ssh.NewClient(c, chans, reqs), closed: make(chan struct{}), slots: make(chan struct{}, maxConns)}
	go func() {
		_ = t.client.Wait()
		t.close()
	}()
	go m.keepAlive(t)
	m.log().Info("cloud node: tunnel up", "node", n.Name, "address", n.Address)
	return t, nil
}

// hostKeyAlgorithms is what the client offers for key: only its own algorithms, so a server can't
// pick a type the pin doesn't cover.
func hostKeyAlgorithms(key ssh.PublicKey) []string {
	if key.Type() == ssh.KeyAlgoRSA {
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256}
	}
	return []string{key.Type()}
}

func (m *Manager) keepAlive(t *tunnel) {
	tick := time.NewTicker(keepAliveEvery)
	defer tick.Stop()
	for {
		select {
		case <-t.closed:
			return
		case <-tick.C:
			if _, _, err := t.client.SendRequest("keepalive@openssh.com", true, nil); err != nil {
				t.close()
				return
			}
		}
	}
}

// push sends the node its Nomad identity on the session's stdin. The node's authorized_keys runs
// only `grove cloud-node apply` for this key, whatever command is asked for.
func (m *Manager) push(ctx context.Context, t *tunnel) error {
	if m.Identity == nil {
		return errors.New("no Nomad identity issuer (Nomad without mutual TLS?)")
	}
	id, err := m.Identity(ctx, t.node.Name, t.node.Pool)
	if err != nil {
		return err
	}
	body, err := json.Marshal(id)
	if err != nil {
		return err
	}
	sess, err := t.client.NewSession()
	if err != nil {
		return err
	}
	defer sess.Close()
	sess.Stdin = bytes.NewReader(body)
	var out limitedBuffer
	sess.Stdout = &out
	sess.Stderr = &out
	if err := sess.Run(ApplyCommand); err != nil {
		return fmt.Errorf("the node's `grove cloud-node apply` failed: %v: %s", err, printable(out.String()))
	}
	m.log().Info("cloud node: Nomad identity pushed", "node", t.node.Name, "identity", id.String())
	return nil
}

// ApplyCommand is what the control plane asks a node to run; the node's authorized_keys forces it
// anyway.
const ApplyCommand = "sudo -n /usr/local/bin/grove cloud-node apply"

// serve accepts the node's Nomad RPC connections and carries each, and only Nomad RPC, home.
func (m *Manager) serve(t *tunnel) {
	for {
		c, err := t.listener.Accept()
		if err != nil {
			t.close()
			return
		}
		select {
		case t.slots <- struct{}{}:
		default:
			c.Close()
			continue
		}
		t.conns.Add(1)
		go func() {
			defer t.conns.Done()
			defer func() { <-t.slots }()
			m.carry(t, c)
		}()
	}
}

func (m *Manager) carry(t *tunnel, c net.Conn) {
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(sniffTimeout))
	first := make([]byte, 1)
	if _, err := io.ReadFull(c, first); err != nil || first[0] != NomadRPCTLSByte {
		m.log().Warn("cloud node: refused a tunnelled connection that is not Nomad RPC over TLS", "node", t.node.Name)
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	dial := m.DialHome
	if dial == nil {
		dial = (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-t.closed:
			cancel()
			c.Close()
		case <-ctx.Done():
		}
	}()
	home, err := dial(ctx, "tcp", m.NomadRPC)
	if err != nil {
		m.log().Warn("cloud node: can't reach this control plane's Nomad RPC", "node", t.node.Name, "err", err)
		return
	}
	defer home.Close()
	if _, err := home.Write(first); err != nil {
		return
	}
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(home, c); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, home); done <- struct{}{} }()
	select {
	case <-done:
	case <-t.closed:
	}
}

// Sever closes every tunnel now and marks every node severed (the emergency cutoff). It returns the
// nodes' names, so the cutoff drains them.
func (m *Manager) Sever(now time.Time) ([]string, error) {
	names, err := m.Store.SeverAll(now)
	m.CloseAll()
	return names, err
}

// CloseAll closes every tunnel.
func (m *Manager) CloseAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for name, t := range m.tunnels {
		t.close()
		delete(m.tunnels, name)
	}
}

// RunLoop ticks every interval until ctx ends, then closes every tunnel.
func (m *Manager) RunLoop(ctx context.Context, interval time.Duration) {
	defer m.CloseAll()
	for {
		if err := m.Tick(ctx); err != nil && ctx.Err() == nil {
			m.log().Warn("cloud nodes: tick", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// limitedBuffer keeps the first maxApplyOutput bytes the node prints. It is no io.ReaderFrom (an
// embedded bytes.Buffer would be, and io.Copy would then skip the cap), and stdout and stderr
// write to it from two goroutines.
type limitedBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := maxApplyOutput - len(b.buf); room > 0 {
		if len(p) > room {
			b.buf = append(b.buf, p[:room]...)
		} else {
			b.buf = append(b.buf, p...)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// printable keeps printable ASCII, so a node can't put escapes into the control plane's log.
func printable(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s) && len(out) < 300; i++ {
		if c := s[i]; c >= 0x20 && c < 0x7f {
			out = append(out, c)
		} else if c == '\n' {
			out = append(out, ' ')
		}
	}
	return string(out)
}
