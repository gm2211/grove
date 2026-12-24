package broker

import (
	"context"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// resyncClock is a fake clock for a Syncer: now, and an after that the test fires.
type resyncClock struct {
	mu    sync.Mutex
	t     time.Time
	waits chan time.Duration
	fire  chan time.Time
}

func newResyncClock() *resyncClock {
	return &resyncClock{
		t:     time.Date(2026, 12, 24, 14, 47, 14, 0, time.UTC),
		waits: make(chan time.Duration, 16),
		fire:  make(chan time.Time),
	}
}

func (c *resyncClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }

func (c *resyncClock) after(d time.Duration) <-chan time.Time {
	c.waits <- d
	return c.fire
}

// elapse moves the clock on by d and wakes the one sleeper.
func (c *resyncClock) elapse(t *testing.T, d time.Duration) {
	t.Helper()
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
	select {
	case c.fire <- c.t:
	case <-time.After(5 * time.Second):
		t.Fatal("nothing was waiting on the clock")
	}
}

// joinedCtx reports when Resync starts waiting: it asks for Done only after joining a fetch.
type joinedCtx struct {
	context.Context
	joined func()
}

func (c joinedCtx) Done() <-chan struct{} { c.joined(); return c.Context.Done() }

func await(t *testing.T, what string, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not return", what)
	}
}

// resyncAll starts n Resync calls and returns once all of them are waiting; the channel closes
// when all have returned.
func resyncAll(t *testing.T, s *Syncer, n int) <-chan struct{} {
	t.Helper()
	var joined, returned sync.WaitGroup
	joined.Add(n)
	returned.Add(n)
	for range n {
		go func() {
			defer returned.Done()
			var once sync.Once
			s.Resync(joinedCtx{context.Background(), func() { once.Do(joined.Done) }})
		}()
	}
	all, done := make(chan struct{}), make(chan struct{})
	go func() { joined.Wait(); close(all) }()
	go func() { returned.Wait(); close(done) }()
	await(t, "joining", all)
	return done
}

func TestResync_ManyUnknownPlaceholdersShareOneFetch(t *testing.T) {
	clock := newResyncClock()
	var fetches atomic.Int32
	s := &Syncer{
		Store: NewStore(0), now: clock.now, after: clock.after,
		Fetch: func(context.Context) ([]Entry, error) { fetches.Add(1); return nil, nil },
	}
	s.Sync(context.Background())

	for window := range int32(2) {
		done := resyncAll(t, s, 50)
		if d := <-clock.waits; d != minResync {
			t.Fatalf("waits %v, want the rest of %v", d, minResync)
		}
		if got := fetches.Load(); got != window+1 {
			t.Fatalf("fetched %d times inside the window", got)
		}
		// Waiting holds no lock the periodic loop or /healthz needs.
		if !s.Synced() {
			t.Fatal("not synced")
		}
		s.Sync(context.Background())
		clock.elapse(t, minResync)
		await(t, "Resync", done)
		if got := fetches.Load(); got != window+2 {
			t.Fatalf("window %d: %d fetches, want one more than before", window, got)
		}
	}
}

// A fetch already on its way may have read the control plane before the caller's job was placed.
func TestResync_ArrivingDuringAFetchGetsALaterOne(t *testing.T) {
	clock := newResyncClock()
	started, release := make(chan struct{}), make(chan struct{})
	var fetches atomic.Int32
	s := &Syncer{
		Store: NewStore(0), now: clock.now, after: clock.after,
		Fetch: func(context.Context) ([]Entry, error) {
			if fetches.Add(1) == 1 {
				close(started)
				<-release
			}
			return nil, nil
		},
	}
	first := resyncAll(t, s, 1) // nothing synced yet: fetches at once
	await(t, "the first fetch starting", started)
	second := resyncAll(t, s, 1)
	close(release)
	await(t, "the first Resync", first)
	<-clock.waits
	select {
	case <-second:
		t.Fatal("served by a fetch that started before it arrived")
	default:
	}
	clock.elapse(t, minResync)
	await(t, "the second Resync", second)
	if got := fetches.Load(); got != 2 {
		t.Fatalf("fetches = %d, want 2", got)
	}
}

// The periodic sync serves whoever is waiting, so they don't cost a fetch of their own.
func TestResync_ThePeriodicSyncReleasesWaiters(t *testing.T) {
	clock := newResyncClock()
	var fetches atomic.Int32
	s := &Syncer{
		Store: NewStore(0), now: clock.now, after: clock.after,
		Fetch: func(context.Context) ([]Entry, error) { fetches.Add(1); return nil, nil },
	}
	s.Sync(context.Background())
	done := resyncAll(t, s, 3)
	<-clock.waits
	clock.mu.Lock()
	clock.t = clock.t.Add(minResync)
	clock.mu.Unlock()
	s.Sync(context.Background())
	await(t, "Resync", done)
	if got := fetches.Load(); got != 2 {
		t.Fatalf("fetches = %d, want 2", got)
	}
}

func TestResync_ReturnsWhenItsContextIsCancelled(t *testing.T) {
	clock := newResyncClock()
	s := &Syncer{
		Store: NewStore(0), now: clock.now, after: clock.after,
		Fetch: func(context.Context) ([]Entry, error) { return nil, nil },
	}
	s.Sync(context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Resync(ctx) }()
	<-clock.waits
	cancel()
	await(t, "a cancelled Resync", done)
	// The shared fetch still happens for whoever else is waiting.
	other := resyncAll(t, s, 1)
	clock.elapse(t, minResync)
	await(t, "the other Resync", other)
}

// A job placed just after a sync uses its placeholder before the next one: it is fetched and
// served, not refused. One the control plane doesn't know is still refused.
func TestProxyServesAnEntryThatAppearedJustAfterASync(t *testing.T) {
	entry := func(job, token string) Entry {
		e := newEntry(t, job, KindGitHub, token)
		e.VM = "vm-1"
		e.Source = netip.Addr{}
		return e
	}
	old, fresh, stranger := entry("job-old", "ghs_OLD"), entry("job-new", "ghs_FRESH"), entry("job-none", "ghs_NONE")

	var mu sync.Mutex
	now := time.Date(2026, 12, 24, 14, 47, 14, 0, time.UTC)
	listed := []Entry{old}
	var fetches int
	var syncer *Syncer
	h := newHarness(t, func(h *harness) {
		syncer = &Syncer{
			Store:   h.store,
			Sources: &fakeSources{addrs: map[string]netip.Addr{"vm-1": netip.MustParseAddr("127.0.0.1")}},
			Fetch: func(context.Context) ([]Entry, error) {
				mu.Lock()
				defer mu.Unlock()
				fetches++
				return listed, nil
			},
			now: func() time.Time { mu.Lock(); defer mu.Unlock(); return now },
			after: func(d time.Duration) <-chan time.Time {
				mu.Lock()
				defer mu.Unlock()
				now = now.Add(d)
				c := make(chan time.Time, 1)
				c <- now
				return c
			},
		}
		h.proxy.Resync = syncer.Resync
	})
	syncer.Sync(context.Background())
	mu.Lock()
	listed = []Entry{old, fresh}
	mu.Unlock()

	resp, body := h.get("https://api.github.com/", "Bearer "+fresh.Placeholder)
	if resp.StatusCode != http.StatusOK || h.upstreamSaw() != "Bearer ghs_FRESH" {
		t.Fatalf("a placeholder new since the last sync: %d %q", resp.StatusCode, body)
	}
	resp, body = h.get("https://api.github.com/", "Bearer "+stranger.Placeholder)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("an unknown placeholder: %d %q, want 403", resp.StatusCode, body)
	}
	mu.Lock()
	defer mu.Unlock()
	if fetches != 3 {
		t.Fatalf("fetches = %d, want the first sync and one per refused lookup", fetches)
	}
}
