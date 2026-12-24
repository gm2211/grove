package privatejob

import (
	"errors"
	"sync"
	"time"
)

// DefaultKeyTTL is how long Keys holds a key nobody took: long enough for a job to wait for its
// offline VM, short enough that a job that never started leaves no key behind for long.
const DefaultKeyTTL = 30 * time.Minute

// MaxKeys bounds the tickets held at once (waiting, or taken and not yet expired), so a caller
// can't fill grove serve's memory.
const MaxKeys = 256

// Keys holds private jobs' keys in memory only, each until it is taken once or expires. It is the
// only place in grove a private job's key is kept, and it never writes anything: no file, no log,
// no API answer. A key is zeroed as it leaves.
type Keys struct {
	mu   sync.Mutex
	now  func() time.Time
	ttl  time.Duration
	keys map[string]heldKey
}

type heldKey struct {
	key     []byte
	expires time.Time
}

// NewKeys returns an empty store with DefaultKeyTTL.
func NewKeys() *Keys { return &Keys{now: time.Now, ttl: DefaultKeyTTL, keys: map[string]heldKey{}} }

// Errors Put returns.
var (
	ErrBadTicket = errors.New("privatejob: bad ticket")
	ErrBadKey    = errors.New("privatejob: key must be 32 bytes")
	ErrTicketUse = errors.New("privatejob: this ticket already named a key")
	ErrFull      = errors.New("privatejob: too many private jobs waiting for their VM")
)

// Put holds a copy of key under ticket. A ticket names one key once: putting it again, even after
// the first key was taken, is refused, so no one can swap the key of a job that is waiting.
func (k *Keys) Put(ticket string, key []byte) error {
	if !TicketRE.MatchString(ticket) {
		return ErrBadTicket
	}
	if len(key) != KeySize {
		return ErrBadKey
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.expireLocked()
	if _, ok := k.keys[ticket]; ok {
		return ErrTicketUse
	}
	if len(k.keys) >= MaxKeys {
		return ErrFull
	}
	k.keys[ticket] = heldKey{key: append([]byte(nil), key...), expires: k.now().Add(k.ttl)}
	return nil
}

// Take hands over the key held under ticket and forgets it: a second Take of the same ticket gets
// nothing. The caller must clear the returned slice once it has passed the key on.
func (k *Keys) Take(ticket string) ([]byte, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.expireLocked()
	h, ok := k.keys[ticket]
	if !ok || h.key == nil {
		return nil, false
	}
	out := append([]byte(nil), h.key...)
	clear(h.key)
	// The ticket stays, keyless, until its expiry, so Put can't reuse it.
	k.keys[ticket] = heldKey{expires: h.expires}
	return out, true
}

// Drop forgets the key under ticket without handing it over (the job was canceled or refused).
func (k *Keys) Drop(ticket string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if h, ok := k.keys[ticket]; ok {
		clear(h.key)
		k.keys[ticket] = heldKey{expires: h.expires}
	}
}

// Held reports how many keys are waiting to be taken: what a health check may say, never more.
func (k *Keys) Held() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.expireLocked()
	return k.held()
}

func (k *Keys) held() int {
	n := 0
	for _, h := range k.keys {
		if h.key != nil {
			n++
		}
	}
	return n
}

func (k *Keys) expireLocked() {
	now := k.now()
	for t, h := range k.keys {
		if !now.Before(h.expires) {
			clear(h.key)
			delete(k.keys, t)
		}
	}
}
