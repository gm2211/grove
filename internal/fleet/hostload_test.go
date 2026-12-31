package fleet

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/orchard"
)

// What the Studio reported on 2026-12-27, when Argos had stopped answering, and two calmer Macs.
var (
	studioLoad = HostLoad{Cores: 10, Load5: 50.59, MemoryMiB: 32768, SwapMiB: 50900, Pressure: 2}
	calmHost   = HostLoad{Cores: 10, Load5: 3, MemoryMiB: 32768, SwapMiB: 50900, Pressure: 1}
	busyHost   = HostLoad{Cores: 10, Load5: 20, MemoryMiB: 32768, SwapMiB: 4096, Pressure: 2}
)

func TestHostLoad_WhatCountsAsOverloaded(t *testing.T) {
	for _, tc := range []struct {
		name string
		l    HostLoad
		over bool
		calm bool
	}{
		{"the Studio", studioLoad, true, false},
		{"load alone", HostLoad{Cores: 10, Load5: 35, MemoryMiB: 32768, Pressure: 1}, true, false},
		{"swapping alone", HostLoad{Cores: 10, Load5: 2, MemoryMiB: 32768, SwapMiB: 32768, Pressure: 2}, true, false},
		{"critical memory", HostLoad{Cores: 10, Load5: 2, MemoryMiB: 32768, Pressure: 4}, true, false},
		{"old swap, no pressure", calmHost, false, true},
		{"both VMs busy", busyHost, false, false},
		{"niced builds beside a VM", HostLoad{Cores: 10, Load5: 26.85, MemoryMiB: 32768, SwapMiB: 11674, Pressure: 2}, false, false},
		{"builds going, memory free", HostLoad{Cores: 10, Load5: 19, MemoryMiB: 32768, SwapMiB: 8859, Pressure: 1}, false, true},
	} {
		if got := tc.l.overloaded() != ""; got != tc.over {
			t.Errorf("%s: overloaded = %v (%q)", tc.name, got, tc.l.overloaded())
		}
		if got := tc.l.calm(); got != tc.calm {
			t.Errorf("%s: calm = %v", tc.name, got)
		}
	}
}

func TestParseHostLoad_OnlyWhatStringWrites(t *testing.T) {
	if got, ok := ParseHostLoad(studioLoad.String()); !ok || got != studioLoad {
		t.Fatalf("round trip = %+v, %v", got, ok)
	}
	for _, s := range []string{"", "loaded", studioLoad.String() + " x", "cores=0 load5=1.00 memory=1 swap=0 pressure=1",
		"cores=10 load5=NaN memory=1 swap=0 pressure=1", "cores=10 load5=-1.00 memory=1 swap=0 pressure=1",
		"cores=10 load5=1.00 memory=1 swap=0 pressure=3"} {
		if _, ok := ParseHostLoad(s); ok {
			t.Errorf("%q was accepted", s)
		}
	}
}

// loadClock feeds HostLoads a report every 30 seconds, as a broker does.
type loadClock struct {
	h   *HostLoads
	now time.Time
}

func newLoadClock() *loadClock {
	c := &loadClock{now: time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)}
	c.h = &HostLoads{Now: func() time.Time { return c.now }}
	return c
}

func (c *loadClock) run(worker string, l HostLoad, d time.Duration) {
	for end := c.now.Add(d); c.now.Before(end); {
		c.h.Observe(worker, l)
		c.now = c.now.Add(30 * time.Second)
	}
	c.h.Observe(worker, l)
}

func (c *loadClock) over(worker string) bool {
	_, ok := c.h.Overloaded(worker)
	return ok
}

func TestHostLoads_BacksOffAndComesBackWithoutFlapping(t *testing.T) {
	c := newLoadClock()
	c.run("studio", studioLoad, time.Minute)
	if c.over("studio") {
		t.Fatal("a one-minute spike must cost no VM")
	}
	c.run("studio", calmHost, time.Minute)
	c.run("studio", studioLoad, time.Minute)
	if c.over("studio") {
		t.Fatal("two spikes with a break between them are not one overload")
	}
	c.run("studio", studioLoad, overloadAfter)
	if !c.over("studio") {
		t.Fatal("still overloaded after overloadAfter: want grove to hold back")
	}
	c.run("studio", busyHost, time.Hour)
	if !c.over("studio") {
		t.Fatal("less loaded is not calm")
	}
	c.run("studio", calmHost, calmAfter-time.Minute)
	if !c.over("studio") {
		t.Fatal("came back before calmAfter")
	}
	c.run("studio", calmHost, 2*time.Minute)
	if c.over("studio") {
		t.Fatal("calm for calmAfter: want it back")
	}

	// Overloaded again soon after coming back: each time it must stay calm twice as long, up to a limit.
	for _, want := range []time.Duration{2 * calmAfter, maxCalmAfter, maxCalmAfter} {
		c.run("studio", studioLoad, overloadAfter)
		c.run("studio", calmHost, want-time.Minute)
		if !c.over("studio") {
			t.Fatalf("came back before %s", want)
		}
		c.run("studio", calmHost, 2*time.Minute)
		if c.over("studio") {
			t.Fatalf("not back after %s", want)
		}
	}
	c.run("studio", calmHost, relapseWindow)
	c.run("studio", studioLoad, overloadAfter)
	c.run("studio", calmHost, calmAfter+time.Minute)
	if c.over("studio") {
		t.Fatal("a long quiet spell must reset the wait to calmAfter")
	}
}

func TestHostLoads_AWorkerThatSaysNothingIsNotHeldBack(t *testing.T) {
	var none *HostLoads
	if none.Observe("studio", studioLoad) {
		t.Fatal("a nil store recorded something")
	}
	if _, ok := none.Overloaded("studio"); ok {
		t.Fatal("a nil store knows nothing")
	}
	c := newLoadClock()
	c.run("studio", studioLoad, overloadAfter)
	if !c.over("studio") || c.over("other") {
		t.Fatal("want only the studio held back")
	}
	c.now = c.now.Add(hostLoadStale)
	if c.over("studio") {
		t.Fatal("a report that old says nothing any more")
	}
}

// An overloaded Mac is treated like a snoozed one: no new VM, idle VMs go, a busy one is drained and
// kept until its job is done, and the pool runs on elsewhere. Once the Mac is calm it takes jobs again.
func TestPlan_HoldsBackFromAnOverloadedMac(t *testing.T) {
	f := newReplaceFixture(t, "mac1", "mac2")
	c := newLoadClock()
	c.run("mac1", studioLoad, overloadAfter)
	f.r.Options.HostLoads = c.h

	f.busy(mac1VM)
	p := f.tick()
	if len(p.Deletes) != 0 || len(p.Waiting) != 1 || p.Waiting[0].Name != mac1VM || len(p.Waiting[0].Drain) != 1 ||
		!strings.Contains(p.Waiting[0].Reason, "overloaded") {
		t.Fatalf("a busy VM must be drained and kept: %+v", p)
	}
	if f.nodes.nodes[0].Eligible || !f.nodes.nodes[1].Eligible {
		t.Fatalf("want only mac1's node closed to new jobs: %+v", f.nodes.nodes)
	}

	// Calm again while the job still runs: the same VM takes jobs again.
	c.run("mac1", calmHost, calmAfter)
	if p = f.tick(); len(p.Resume) != 1 || len(p.Waiting) != 0 || len(p.Deletes) != 0 || !f.nodes.nodes[0].Eligible {
		t.Fatalf("a calm Mac's VM must take jobs again: %+v", p)
	}

	c.run("mac1", studioLoad, overloadAfter)
	f.busy()
	p = f.tick()
	if strings.Join(f.client.deleted, ",") != mac1VM || len(p.Creates) != 0 || !strings.Contains(p.Deletes[0].Reason, "load 51 on 10 cores") {
		t.Fatalf("an idle VM must go and not come back: %+v", p)
	}
	if len(p.Unmatched) != 0 || len(p.Overloaded) != 1 || p.Overloaded[0].Only {
		t.Fatalf("want mac1 held back and mac2 open: %+v", p)
	}
}

// With every Mac overloaded the pool is held back, not reported as having no worker, which would
// fail its jobs instead of queueing them.
func TestPlan_EveryMacOverloadedIsNotUnmatched(t *testing.T) {
	f := newReplaceFixture(t, "mac1")
	c := newLoadClock()
	c.run("mac1", studioLoad, overloadAfter)
	f.r.Options.HostLoads = c.h
	f.busy()
	if p := f.tick(); len(p.Unmatched) != 0 || len(p.Overloaded) != 1 || !p.Overloaded[0].Only {
		t.Fatalf("plan = %+v", p)
	}
}

// An elastic pool scales up on another Mac, not on the overloaded one, however roomy that is.
func TestPlan_ScalesUpBesideAnOverloadedMac(t *testing.T) {
	lo, hi := 0, 1
	pool := basePool()
	pool.MinPerWorker, pool.MaxPerWorker = &lo, &hi
	c := newLoadClock()
	c.run("mac1", studioLoad, overloadAfter)
	r := &Reconciler{
		Client:  &fakeOrchardClient{workers: []orchard.Worker{onlineWorker("mac1"), onlineWorker("mac2")}},
		Spec:    &Spec{Pools: []Pool{pool}},
		Options: Options{HostLoads: c.h, Load: &JobLoad{Waiting: map[string]int{pool.Name: 1}}},
	}
	p, err := r.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Creates) != 1 || p.Creates[0].Worker != "mac2" {
		t.Fatalf("creates = %+v, want one on mac2", p.Creates)
	}
	if len(p.Overloaded) != 1 || p.Overloaded[0].Only {
		t.Fatalf("overloaded = %+v, want mac1, with mac2 still open", p.Overloaded)
	}
}

func TestPoolHealth_WaitReasonNamesAnOverloadedMac(t *testing.T) {
	h := &PoolHealth{}
	now := time.Now()
	h.ObserveFleet(nil, Plan{Overloaded: []PlannedOverload{
		{Pool: "macos", Workers: []string{"studio: load 51 on 10 cores"}, Only: true},
		{Pool: "linux", Workers: []string{"studio: load 51 on 10 cores"}},
	}})
	reason, until, only := h.WaitReason("macos", now)
	if !only || !until.IsZero() || !strings.HasPrefix(reason, "queued: every worker for pool macos is held back (overloaded: studio: load 51") {
		t.Errorf("macos: %q %v %v", reason, until, only)
	}
	reason, until, only = h.WaitReason("linux", now)
	if only || !until.IsZero() || !strings.HasPrefix(reason, "waiting for a free linux worker (overloaded: studio") {
		t.Errorf("linux: %q %v %v", reason, until, only)
	}
	h.ObserveFleet(nil, Plan{})
	if reason, _, _ = h.WaitReason("macos", now); reason != "" {
		t.Errorf("after the overload: %q", reason)
	}
}
