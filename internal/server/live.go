package server

import (
	"context"
	"sync"
)

// liveRequests tracks every authenticated /api/v1 request in flight, by principal, so an emergency cutoff can end the ones a node holds open (a log stream, a broker
// poll) at once instead of letting them run on credentials it just revoked.
type liveRequests struct {
	mu   sync.Mutex
	next uint64
	m    map[uint64]liveRequest
}

type liveRequest struct {
	principal string
	cancel    context.CancelFunc
}

// track derives a cancellable context for one request; the returned func untracks it.
func (l *liveRequests) track(ctx context.Context, principal string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	l.mu.Lock()
	if l.m == nil {
		l.m = map[uint64]liveRequest{}
	}
	l.next++
	id := l.next
	l.m[id] = liveRequest{principal: principal, cancel: cancel}
	l.mu.Unlock()
	return ctx, func() {
		l.mu.Lock()
		delete(l.m, id)
		l.mu.Unlock()
		cancel()
	}
}

// sever cancels every tracked request whose principal match says to end, and returns how many.
func (l *liveRequests) sever(match func(principal string) bool) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for id, r := range l.m {
		if match(r.principal) {
			r.cancel()
			delete(l.m, id)
			n++
		}
	}
	return n
}
