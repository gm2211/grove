// Package cloudnode is the control plane's side of cloud nodes (docs/CLOUD.md): rented Linux
// machines that run grove jobs while grove trusts them with nothing.
//
// The control plane dials OUT to each node over SSH and holds that connection open. The node never
// opens a connection toward the operator's machines and never joins the tailnet. Through the
// connection the control plane pushes the node's Nomad identity (on stdin, never argv) and asks the
// node's sshd to listen on the control plane's Nomad RPC address, which the node keeps as an alias
// on its loopback: every Nomad RPC connection the node's client makes there comes back home inside
// the tunnel, where the control plane passes it, and only it, to its own Nomad RPC listener. Nomad's
// mutual TLS and the node's introduction token run end to end through it, and the servers reach the
// client over the client's own connection, so nothing else is ever carried.
//
// Keep it that way: the tunnel carries Nomad RPC (first byte RpcTLS) to the configured Nomad RPC
// address and nothing else; a node is pinned to the host key its operator confirmed; a severed node
// stays severed until an operator adds it again; and the identity goes over the session's stdin.
package cloudnode

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/gm2211/grove/internal/secfile"
)

// FileName is the store's file, next to devices.json.
const FileName = "cloud-nodes.json"

// User is the account grove logs in as on a cloud node (`grove cloud-node setup` creates it).
const User = "grove"

// Node is one cloud node an operator added.
type Node struct {
	// Name is the node's Nomad name, and the name the roll call keeps in Pool's node pool.
	Name string `json:"name"`
	// Pool is the fleet.yaml cloud pool (Pool.Cloud) the node runs jobs for.
	Pool string `json:"pool"`
	// Address is the node's SSH endpoint, host:port.
	Address string `json:"address"`
	// HostKey is the node's SSH host key, in authorized_keys form, as its operator confirmed it at
	// `grove cloud add`. The control plane talks to nothing else at Address.
	HostKey string    `json:"hostKey"`
	AddedAt time.Time `json:"addedAt"`
	// SeveredAt is set by the emergency cutoff: the control plane holds no tunnel to the node until
	// an operator adds it again.
	SeveredAt *time.Time `json:"severedAt,omitempty"`
}

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// Validate checks a node before it is stored.
func (n Node) Validate() error {
	if !nameRE.MatchString(n.Name) {
		return fmt.Errorf("cloud node name %q: use lower-case letters, digits and dashes", n.Name)
	}
	if !nameRE.MatchString(n.Pool) {
		return fmt.Errorf("pool name %q is not a plain name", n.Pool)
	}
	if _, err := SplitAddress(n.Address); err != nil {
		return err
	}
	if _, err := n.PublicHostKey(); err != nil {
		return err
	}
	return nil
}

// PublicHostKey parses HostKey.
func (n Node) PublicHostKey() (ssh.PublicKey, error) {
	k, _, _, _, err := ssh.ParseAuthorizedKey([]byte(n.HostKey))
	if err != nil {
		return nil, fmt.Errorf("cloud node %s: host key: %w", n.Name, err)
	}
	return k, nil
}

// SplitAddress checks host:port (port 22 when none is given) and returns it with the port.
func SplitAddress(addr string) (string, error) {
	addr = strings.TrimSpace(addr)
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		host, port = addr, "22"
	}
	if host == "" || strings.ContainsAny(host, " /@\\") {
		return "", fmt.Errorf("cloud node address %q: want host or host:port", addr)
	}
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
		return "", fmt.Errorf("cloud node address %q: bad port", addr)
	}
	return net.JoinHostPort(host, port), nil
}

// Store is cloud-nodes.json: the nodes operators added (mode 0600, written whole and renamed into
// place). It holds names, addresses and public host keys, never a credential.
type Store struct {
	path string
	mu   sync.Mutex
}

// NewStore opens the store at path (it need not exist yet).
func NewStore(path string) *Store { return &Store{path: path} }

type storeFile struct {
	Version int    `json:"version"`
	Nodes   []Node `json:"nodes"`
}

// lock holds the store's mutex and an exclusive flock on its .lock file: `grove cloud add` runs in
// another process than `grove serve`, whose cutoff writes the store too, and neither may write
// over the other's change.
func (s *Store) lock() (func(), error) {
	s.mu.Lock()
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	f, err := os.OpenFile(s.path+".lock", os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		s.mu.Unlock()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
		s.mu.Unlock()
	}, nil
}

func (s *Store) load() ([]Node, error) {
	b, err := secfile.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f storeFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", s.path, err)
	}
	return f.Nodes, nil
}

func (s *Store) save(nodes []Node) error {
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	b, err := json.MarshalIndent(storeFile{Version: 1, Nodes: nodes}, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(s.path, append(b, '\n'))
}

// writeFileAtomic writes b to path (0600, in a 0700 directory), whole, renamed into place; a path
// that is not a regular file is refused.
func writeFileAtomic(path string, b []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if fi, err := os.Lstat(path); err == nil && !fi.Mode().IsRegular() {
		return fmt.Errorf("refusing to replace %s: it is not a regular file", path)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// List returns every node, severed ones included.
func (s *Store) List() ([]Node, error) {
	unlock, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	return s.load()
}

// Put adds n, or replaces the node of its name. A node put again is no longer severed: adding it
// is how an operator brings it back after a cutoff.
func (s *Store) Put(n Node) error {
	if err := n.Validate(); err != nil {
		return err
	}
	n.SeveredAt = nil
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	nodes, err := s.load()
	if err != nil {
		return err
	}
	out := nodes[:0]
	for _, m := range nodes {
		if m.Name != n.Name {
			out = append(out, m)
		}
	}
	return s.save(append(out, n))
}

// Remove deletes the node named name; false when there was none.
func (s *Store) Remove(name string) (bool, error) {
	unlock, err := s.lock()
	if err != nil {
		return false, err
	}
	defer unlock()
	nodes, err := s.load()
	if err != nil {
		return false, err
	}
	out := nodes[:0]
	found := false
	for _, m := range nodes {
		if m.Name == name {
			found = true
			continue
		}
		out = append(out, m)
	}
	if !found {
		return false, nil
	}
	return true, s.save(out)
}

// SeverAll marks every node severed (the emergency cutoff) and returns their names.
func (s *Store) SeverAll(now time.Time) ([]string, error) {
	unlock, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	nodes, err := s.load()
	if err != nil {
		return nil, err
	}
	var names []string
	for i := range nodes {
		names = append(names, nodes[i].Name)
		if nodes[i].SeveredAt == nil {
			t := now.UTC()
			nodes[i].SeveredAt = &t
		}
	}
	if len(nodes) == 0 {
		return nil, nil
	}
	return names, s.save(nodes)
}

// PoolOf is the cloud pool of the live (not severed) node named name.
func (s *Store) PoolOf(name string) (string, bool) {
	nodes, err := s.List()
	if err != nil {
		return "", false
	}
	for _, n := range nodes {
		if n.Name == name && n.SeveredAt == nil {
			return n.Pool, true
		}
	}
	return "", false
}

// Names is every node's name, severed ones included (the cutoff drains them all).
func (s *Store) Names() map[string]bool {
	out := map[string]bool{}
	nodes, _ := s.List()
	for _, n := range nodes {
		out[n.Name] = true
	}
	return out
}
