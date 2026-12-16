package dispatch

import (
	"context"
	"testing"
)

const placementImage = "ghcr.io/acme/builder@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func placementService(pools ...PoolConfig) *service {
	m := make(map[string]PoolConfig, len(pools))
	for _, pc := range pools {
		m[pc.Name] = pc
	}
	return &service{pools: m}
}

// A job describes what it needs and names no pool; the control plane decides where it runs.
func TestPlacePoolChoosesFromTheJobsDescription(t *testing.T) {
	shared := PoolConfig{Name: "shared", OS: "darwin"}
	sealed := PoolConfig{Name: "sealed", Isolated: true, CPU: 1000}
	for _, kind := range []Kind{KindBuild, KindAgent, KindShell} {
		req := JobRequest{Kind: kind}
		if got, err := placementService(shared, sealed).placePool(context.Background(), req); err != nil || got != "sealed" {
			t.Fatalf("%s: %s %v", kind, got, err)
		}
		if _, err := placementService(shared).placePool(context.Background(), req); err == nil {
			t.Fatal("shared automatic placement")
		}
		req.Resources = &ResourceHint{CPU: 2000}
		if _, err := placementService(shared, sealed).placePool(context.Background(), req); err == nil {
			t.Fatal("incompatible pool accepted")
		}
	}
}

// Whatever placePool picks, Submit's own checks for that pool must accept: the two never disagree.
func TestPlacedPoolPassesSubmitsOwnChecks(t *testing.T) {
	s := placementService(PoolConfig{Name: "sealed", Isolated: true})
	req := JobRequest{Kind: KindBuild, Repo: "https://github.com/example/project"}
	pool, err := s.placePool(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	req.Pool = pool
	if err := s.validateBuildPolicy(req); err != nil {
		t.Fatal(err)
	}
	if _, err := s.taskImage(req); err != nil {
		t.Fatal(err)
	}
	for _, req := range []JobRequest{{Environment: &Environment{Image: placementImage}}, {Xcode: true}} {
		if _, err := s.placePool(context.Background(), req); err == nil {
			t.Fatal("unsupported capability selected")
		}
	}
}

// A request with no pool is placed, and its record carries the pool chosen.
func TestSubmitPlacesAJobThatNamesNoPool(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestServiceWithOpts(t, nc, Options{allowLegacyShared: true, Pools: []PoolConfig{
		{Name: "linux", OS: "linux"},
		{Name: "macos", OS: "darwin", Isolated: true},
	}})
	job, _, err := svc.Submit(context.Background(), JobRequest{Kind: KindShell, Script: "true", Requester: "t"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if job.Request.Pool != "macos" {
		t.Errorf("the job's record names pool %q, want macos", job.Request.Pool)
	}
	if len(nc.dispatchCalls) != 1 || nc.dispatchCalls[0].jobName != "grove-sealed-v1-shell-macos" {
		t.Errorf("dispatched %+v, want one dispatch of %s", nc.dispatchCalls, "grove-sealed-v1-shell-macos")
	}
	// A caller that names a pool still gets it.
	job, _, err = svc.Submit(context.Background(), JobRequest{Kind: KindShell, Pool: "linux", Script: "true", Requester: "t"})
	if err != nil || job.Request.Pool != "linux" {
		t.Errorf("a named pool: %v, pool %q", err, job.Request.Pool)
	}
}
