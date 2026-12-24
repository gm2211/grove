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

// Keys holds private jobs' keys, and their sealed input, in memory only, each until it is taken
// once or expires. It is the only place in grove a private job's key is kept, and it never writes
// anything: no file, no log, no API answer. A key is zeroed as it leaves. The input is ciphertext,
// held here rather than in the dispatch payload so that Nomad's state on disk holds not even that,
// and so that an input is not bound by Nomad's 16 KiB payload limit.
type Keys struct {
	mu   sync.Mutex
	now  func() time.Time
	ttl  time.Duration
	keys map[string]heldKey
}

type heldKey struct {
	key     []byte
	input   string
	expires time.Time
}

// MaxHeldInput bounds the sealed input held at once, across every waiting job.
const MaxHeldInput = 64 << 20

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
func (k *Keys) Put(ticket string, key []byte) error { return k.PutWithInput(ticket, key, "") }

// ErrInputFull: the waiting jobs' inputs would take more than MaxHeldInput.
var ErrInputFull = errors.New("privatejob: too much private input waiting for its VM")

// PutWithInput holds key and the job's sealed input (one frame line) under ticket, as Put does.
func (k *Keys) PutWithInput(ticket string, key []byte, input string) error {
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
	held := len(input)
	for _, h := range k.keys {
		held += len(h.input)
	}
	if held > MaxHeldInput {
		return ErrInputFull
	}
	k.keys[ticket] = heldKey{key: append([]byte(nil), key...), input: input, expires: k.now().Add(k.ttl)}
	return nil
}

// TakeWithInput is Take, and also hands over the job's sealed input.
func (k *Keys) TakeWithInput(ticket string) ([]byte, string, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.expireLocked()
	h, ok := k.keys[ticket]
	if !ok || h.key == nil {
		return nil, "", false
	}
	out := append([]byte(nil), h.key...)
	clear(h.key)
	k.keys[ticket] = heldKey{expires: h.expires}
	return out, h.input, true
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
