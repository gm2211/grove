// Package cutoff is grove's emergency kill switch: the record of a cutoff the operator engaged
// (`grove cutoff`, POST /api/v1/emergency/cutoff, the panel's Emergency cutoff, Argos) and the
// gate that keeps every worker it severed away from the control plane until that worker is
// enrolled again on the machine itself (`grove setup` there, then join approval).
//
// The record is what makes a cutoff stick. Dropping sockets alone would not: a worker Mac's
// broker, Orchard worker and VMs would reconnect on their next poll. The control plane therefore
// revokes every credential a node holds (internal/server), and this package remembers which
// workers were severed so that nothing grove runs talks to one again on its own:
//
//   - Gate (an orchard.Client wrapper) hides a severed worker from the fleet reconciler, so it
//     places no VM there and enrols (Nomad certificates, introduction tokens) none of its VMs,
//     even if its Orchard worker manages to reconnect with the account it already had.
//   - The server refuses a severed worker's resume, its Mac's Tailscale identity and any
//     credential the cutoff revoked, naming the cutoff and the way back.
//   - Only join approval for that worker name, which needs a fresh `grove setup` on the Mac,
//     restores it (Restore). There is deliberately no "un-cut" that skips the machine.
//
// The file is cutoff.json next to devices.json, mode 0600, replaced atomically. It holds worker
// names, machine addresses and Tailscale node ids, never a credential.
package cutoff

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gm2211/grove/internal/secfile"
)

const stateVersion = 1

// Binding is a machine a severed worker's broker credential was bound to (server.Binding): the
// address it joined from and, when Tailscale named it, its stable node id.
type Binding struct {
	IP   string `json:"ip,omitempty"`
	Node string `json:"node,omitempty"`
}

// Matches reports whether a peer at ip, which Tailscale names node ("" when it can't), is b.
// The node id decides when both sides have one, as in server.Binding.
func (b Binding) Matches(ip, node string) bool {
	if b.Node != "" && node != "" {
		return b.Node == node
	}
	return b.IP != "" && ip != "" && b.IP == ip
}

// Worker is one machine a cutoff severed.
type Worker struct {
	Name string `json:"name"`
	// Bindings are the machines its revoked broker credentials were bound to. Re-enrolment from
	// one of them needs no `--replace`; a peer at one of them is refused Tailscale identity.
	Bindings []Binding `json:"bindings,omitempty"`
	// RestoredAt is when join approval let it back in; nil while it is still cut off.
	RestoredAt *time.Time `json:"restoredAt,omitempty"`
}

// Severed reports whether w is still cut off.
func (w Worker) Severed() bool { return w.RestoredAt == nil }

// State is the persisted cutoff record. A zero EngagedAt means no cutoff was ever engaged.
type State struct {
	Version int `json:"version"`
	// EngagedAt is when the latest cutoff was engaged; By who engaged it (a principal id) and
	// Reason what they typed, if anything.
	EngagedAt time.Time `json:"engagedAt"`
	By        string    `json:"by,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	Workers   []Worker  `json:"workers"`
}

// Engaged reports whether a cutoff is in force: one was engaged and some worker it severed has
// not been enrolled again.
func (s State) Engaged() bool {
	if s.EngagedAt.IsZero() {
		return false
	}
	for _, w := range s.Workers {
		if w.Severed() {
			return true
		}
	}
	return false
}

// Store persists the cutoff record. A nil *Store is valid and has nothing cut off.
type Store struct {
	mu    sync.RWMutex
	path  string
	state State
}

// Open loads path ("" keeps the record in memory only, for tests), starting empty when absent.
func Open(path string) (*Store, error) {
	s := &Store{path: path, state: State{Version: stateVersion}}
	if path == "" {
		return s, nil
	}
	data, err := secfile.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read cutoff record: %w", err)
	}
	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("parse cutoff record: %w", err)
	}
	if st.Version != stateVersion {
		return nil, fmt.Errorf("cutoff record %s has version %d; this grove reads version %d", path, st.Version, stateVersion)
	}
	s.state = st
	return s, nil
}

// Status returns a copy of the record.
func (s *Store) Status() State {
	if s == nil {
		return State{Version: stateVersion}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return copyState(s.state)
}

// Engage records a cutoff of workers at at. Engaging again while one is in force adds to it: a
// worker already listed is severed again (its RestoredAt cleared) and keeps the bindings it had.
// The record is written before Engage returns; on a write error nothing changes.
func (s *Store) Engage(at time.Time, by, reason string, workers []Worker) error {
	if s == nil {
		return errors.New("no cutoff record is configured")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := copyState(s.state)
	next.Version = stateVersion
	next.EngagedAt, next.By, next.Reason = at.UTC(), by, strings.TrimSpace(reason)
	index := map[string]int{}
	for i, w := range next.Workers {
		index[w.Name] = i
	}
	for _, w := range workers {
		name := strings.TrimSpace(w.Name)
		if name == "" {
			continue
		}
		i, ok := index[name]
		if !ok {
			next.Workers = append(next.Workers, Worker{Name: name})
			i = len(next.Workers) - 1
			index[name] = i
		}
		next.Workers[i].RestoredAt = nil
		for _, b := range w.Bindings {
			if (b.IP != "" || b.Node != "") && !slices.Contains(next.Workers[i].Bindings, b) {
				next.Workers[i].Bindings = append(next.Workers[i].Bindings, b)
			}
		}
	}
	sort.Slice(next.Workers, func(i, j int) bool { return next.Workers[i].Name < next.Workers[j].Name })
	if err := s.persist(next); err != nil {
		return err
	}
	s.state = next
	return nil
}

// Severed reports whether worker is cut off and not yet enrolled again.
func (s *Store) Severed(worker string) bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, w := range s.state.Workers {
		if w.Name == worker {
			return w.Severed()
		}
	}
	return false
}

// Bindings returns the machines worker's revoked broker credentials were bound to, while it is
// cut off; nil otherwise.
func (s *Store) Bindings(worker string) []Binding {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, w := range s.state.Workers {
		if w.Name == worker && w.Severed() {
			return slices.Clone(w.Bindings)
		}
	}
	return nil
}

// SeveredPeer reports whether a peer at ip (Tailscale node id node, MagicDNS host label label;
// either may be "") is a machine still cut off: one a severed worker's broker was bound to, or
// one whose host label is a severed worker's name.
func (s *Store) SeveredPeer(ip, node, label string) bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, w := range s.state.Workers {
		if !w.Severed() {
			continue
		}
		if label != "" && HostLabel(w.Name) == label {
			return true
		}
		for _, b := range w.Bindings {
			if b.Matches(ip, node) {
				return true
			}
		}
	}
	return false
}

// Restore marks worker enrolled again at at. It reports whether the worker was cut off.
func (s *Store) Restore(worker string, at time.Time) (bool, error) {
	if s == nil {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := copyState(s.state)
	found := false
	for i, w := range next.Workers {
		if w.Name == worker && w.Severed() {
			t := at.UTC()
			next.Workers[i].RestoredAt = &t
			found = true
		}
	}
	if !found {
		return false, nil
	}
	if err := s.persist(next); err != nil {
		return false, err
	}
	s.state = next
	return true, nil
}

func (s *Store) persist(st State) error {
	if s.path == "" {
		return nil
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if info, err := os.Lstat(s.path); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("refusing to replace %s: it is not a regular file", s.path)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(s.path)+".tmp-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.path)
}

func copyState(st State) State {
	out := st
	out.Workers = make([]Worker, len(st.Workers))
	for i, w := range st.Workers {
		out.Workers[i] = Worker{Name: w.Name, Bindings: slices.Clone(w.Bindings)}
		if w.RestoredAt != nil {
			t := *w.RestoredAt
			out.Workers[i].RestoredAt = &t
		}
	}
	return out
}

// HostLabel reduces a hostname or MagicDNS name to the label Tailscale would give it (the first
// DNS label, lowercased, anything but letters, digits and '-' as '-'), so a worker name and its
// Mac's tailnet node compare equal.
func HostLabel(name string) string {
	name = strings.TrimSuffix(strings.TrimSpace(name), ".")
	if i := strings.IndexByte(name, '.'); i >= 0 {
		name = name[:i]
	}
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}
