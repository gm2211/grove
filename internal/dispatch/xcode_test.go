package dispatch

import (
	"context"
	"strings"
	"testing"
)

func xcodePools() []PoolConfig {
	return []PoolConfig{
		{Name: "linux", OS: "linux"},
		{Name: "macos", OS: "darwin", Xcode: true},
		{Name: "bare-mac", OS: "darwin"},
		{Name: "sealed-mac", OS: "darwin", Isolated: true, Xcode: true},
	}
}

// A job that asks for Xcode is dispatched to the pool's Xcode variant; one that doesn't is not.
func TestSubmitXcodeJobGoesToTheXcodeVariant(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestServiceWithOpts(t, nc, Options{allowLegacyShared: true, Pools: xcodePools()})
	for _, tc := range []struct {
		xcode bool
		want  string
	}{{false, "grove-shell-macos"}, {true, "grove-shell-macos-xcode"}} {
		job, _, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "macos", Script: "true", Requester: "t", Xcode: tc.xcode})
		if err != nil {
			t.Fatalf("Submit(xcode=%v): %v", tc.xcode, err)
		}
		if got := nc.dispatchCalls[len(nc.dispatchCalls)-1].jobName; got != tc.want {
			t.Errorf("xcode=%v dispatched %q, want %q", tc.xcode, got, tc.want)
		}
		if job.Request.Xcode != tc.xcode {
			t.Errorf("the record lost the xcode request: %+v", job.Request)
		}
	}
}

// With no pool named, an Xcode job is placed on a macOS pool that shares Xcode, skipping the rest.
func TestPlacePoolRequiresExplicitSharedXcode(t *testing.T) {
	s := placementService(xcodePools()...)
	if _, err := s.placePool(context.Background(), JobRequest{Xcode: true}); err == nil {
		t.Fatal("Xcode implicitly selected a shared pool")
	}
}

// Xcode means the macOS pool: Linux, sealed and macOS pools without hostXcode refuse it.
func TestSubmitRefusesXcodeWhereThereIsNone(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestServiceWithOpts(t, nc, Options{allowLegacyShared: true, Pools: xcodePools()})
	for pool, want := range map[string]string{
		"linux":      "not a macOS pool",
		"sealed-mac": "sealed",
		"bare-mac":   "no hostXcode",
	} {
		_, _, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: pool, Script: "true", Requester: "t", Xcode: true})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("pool %s: Submit error = %v, want one containing %q", pool, err, want)
		}
	}
	if len(nc.dispatchCalls) != 0 {
		t.Errorf("a refused job was dispatched: %+v", nc.dispatchCalls)
	}
}

// An Xcode job stays in its pool: it never falls back to a pool with no Xcode.
func TestXcodeJobIsPinnedToItsPool(t *testing.T) {
	if !effectivePin(JobRequest{Xcode: true}) {
		t.Error("an Xcode job must not fall back to another pool")
	}
	if effectivePin(JobRequest{}) {
		t.Error("an ordinary job may fall back")
	}
}

func TestJobNameForXcodeVariant(t *testing.T) {
	if got := jobNameFor(JobRequest{Kind: KindAgent, Xcode: true}, "macos"); got != "grove-agent-macos-xcode" {
		t.Errorf("got %q", got)
	}
	if got := jobNameFor(JobRequest{Kind: KindAgent}, "macos"); got != "grove-agent-macos" {
		t.Errorf("got %q", got)
	}
}
