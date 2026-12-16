package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/broker"
	"github.com/gm2211/grove/internal/compute"
)

// 5000 distinct combinations of kind, placement, credentials, secrets, GPU,
// Xcode, environment and CPU demand. Only fake Nomad and local fixture state are used.
func TestDefensivePolicy5000Cases(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestServiceWithOpts(t, nc, Options{Pools: []PoolConfig{
		{Name: "sealed", Isolated: true, CPU: 100, Memory: 4096},
		{Name: "shared", CPU: 100, Memory: 4096},
		{Name: "gpu", GPU: compute.BackendCUDA, CPU: 100, Memory: 4096},
		{Name: "sealed-gpu", Isolated: true, GPU: compute.BackendCUDA, CPU: 100, Memory: 4096},
	}}).(*service)
	seen := map[string]bool{}
	admitted, rejected := 0, 0
	for i := 0; i < 5000; i++ {
		n := i
		take := func(radix int) int { v := n % radix; n /= radix; return v }
		kind := []Kind{KindBuild, KindAgent, KindShell}[take(3)]
		pool := []string{"", "sealed", "shared", "gpu", "sealed-gpu"}[take(5)]
		creds, secrets, gpu, xcode, env := take(2) != 0, take(2) != 0, take(2) != 0, take(2) != 0, take(2) != 0
		cpu := []int{1, 20, 40, 60, 80, 100, 101, 120, 140, 160, 180, 200}[take(12)]
		req := JobRequest{Kind: kind, Pool: pool, Repo: "https://github.com/example/project", Script: "true", Resources: &ResourceHint{CPU: cpu}, Xcode: xcode}
		if creds {
			req.Credentials = []Credential{{Kind: broker.KindGitHub, Env: "GH_TOKEN", Token: "fixture-token"}}
		}
		if secrets {
			req.Secrets = []string{"FIXTURE_SECRET"}
		}
		if gpu {
			req.GPU = &compute.Request{Backend: compute.BackendCUDA}
		}
		if env {
			req.Environment = &Environment{Image: placementImage}
		}
		encoded, _ := json.Marshal(req)
		if seen[string(encoded)] {
			t.Fatalf("duplicate case %d", i)
		}
		seen[string(encoded)] = true
		// Production accepts only compatible isolated non-GPU execution with no secrets,
		// broker credentials, host Xcode or caller-selected execution environment.
		isolated := pool == "" || pool == "sealed"
		wantOK := isolated && !creds && !secrets && !gpu && !xcode && !env && cpu <= 100
		before := len(nc.dispatchCalls)
		job, _, err := svc.Submit(context.Background(), req)
		if (err == nil) != wantOK {
			t.Fatalf("case %d kind=%s pool=%q cpu=%d credentials=%v secrets=%v gpu=%v xcode=%v env=%v: err=%v want success=%v", i, kind, pool, cpu, creds, secrets, gpu, xcode, env, err, wantOK)
		}
		if err == nil {
			admitted++
		} else {
			rejected++
		}
		if err != nil && len(nc.dispatchCalls) != before {
			t.Fatalf("case %d: denied job dispatched", i)
		}
		if err == nil && isolated && !strings.HasPrefix(nc.dispatchCalls[before].jobName, "grove-sealed-v1-") {
			t.Fatalf("case %d: stale shared template selected", i)
		}
		if err == nil && pool == "" && job.Request.Pool != "sealed" {
			t.Fatalf("case %d: automatic placement escaped isolation", i)
		}
	}
	t.Logf("verified %d distinct offline production placement/admission cases: %d admitted, %d rejected", len(seen), admitted, rejected)
}

func TestBuildRetriesRejectUnsafePoolsAndLegacyInputs(t *testing.T) {
	nc := fakeWithReadyPools()
	svc := newTestServiceWithOpts(t, nc, Options{Pools: []PoolConfig{{Name: "sealed", Isolated: true, Fallback: "shared"}, {Name: "shared"}, {Name: "gpu", Isolated: true, GPU: compute.BackendCUDA}}}).(*service)
	job, _, err := svc.Submit(context.Background(), JobRequest{Kind: KindBuild, Pool: "sealed", Repo: "https://github.com/example/project", Script: "true"})
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := svc.store.get(job.ID)
	if target, _ := svc.fallbackTarget(rec, noLinuxNodes(), time.Now().Add(time.Hour)); target != "" {
		t.Fatal("isolation downgrade fallback")
	}
	for _, pool := range []string{"shared", "gpu", "missing"} {
		if err := svc.redispatch(context.Background(), rec, pool); err == nil {
			t.Fatalf("redispatched into %s", pool)
		}
	}
	if len(nc.dispatchCalls) != 1 {
		t.Fatal("refused retry dispatched")
	}
	if err := svc.redispatch(context.Background(), rec, "sealed"); err != nil {
		t.Fatal(err)
	}
	if got := nc.dispatchCalls[1].jobName; got != "grove-sealed-v1-build-sealed" {
		t.Fatal(got)
	}
	rec.Request.Secrets = []string{"LEGACY"}
	if err := svc.redispatch(context.Background(), rec, "sealed"); err == nil {
		t.Fatal("legacy secrets retried")
	}
}

func TestIsolatedRepositoryAdmission(t *testing.T) {
	for _, kind := range []Kind{KindBuild, KindAgent} {
		for _, repo := range []string{"https://example.test/org/repo", "https://github.com/org/repo?query=value", "https://github.com/org"} {
			t.Run(fmt.Sprintf("%s/%s", kind, repo), func(t *testing.T) {
				nc := &fakeNomad{}
				svc := newTestServiceWithOpts(t, nc, Options{Pools: []PoolConfig{{Name: "sealed", Isolated: true}}})
				if _, _, err := svc.Submit(context.Background(), JobRequest{Kind: kind, Pool: "sealed", Repo: repo, Script: "true"}); err == nil {
					t.Fatal("noncanonical clone admitted")
				}
				if len(nc.dispatchCalls) != 0 {
					t.Fatal("invalid clone dispatched")
				}
			})
		}
	}
}

func TestProductionIsolationForEveryKind(t *testing.T) {
	for _, kind := range []Kind{KindBuild, KindAgent, KindShell} {
		nc := &fakeNomad{}
		svc := newTestServiceWithOpts(t, nc, Options{Pools: []PoolConfig{{Name: "shared"}, {Name: "sealed", Isolated: true, Fallback: "shared"}}}).(*service)
		req := JobRequest{Kind: kind, Repo: "https://github.com/example/project", Script: "true"}
		for _, pool := range []string{"shared", "missing"} {
			req.Pool = pool
			if _, _, err := svc.Submit(context.Background(), req); err == nil {
				t.Fatalf("%s admitted %s", kind, pool)
			}
			rec := &record{Job: Job{Request: req}}
			if err := svc.redispatch(context.Background(), rec, pool); err == nil {
				t.Fatalf("%s replayed into %s", kind, pool)
			}
		}
		if len(nc.dispatchCalls) != 0 {
			t.Fatal("denied execution reached Nomad")
		}
		req.Pool = ""
		job, _, err := svc.Submit(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		rec, _ := svc.store.get(job.ID)
		if target, _ := svc.fallbackTarget(rec, noLinuxNodes(), time.Now().Add(time.Hour)); target != "" {
			t.Fatal("shared fallback")
		}
		if err := svc.redispatch(context.Background(), rec, "shared"); err == nil {
			t.Fatal("shared replay")
		}
		if err := svc.redispatch(context.Background(), rec, "sealed"); err != nil {
			t.Fatal(err)
		}
		if len(nc.dispatchCalls) != 2 {
			t.Fatal("incorrect dispatch count")
		}
		for _, call := range nc.dispatchCalls {
			if !strings.HasPrefix(call.jobName, "grove-sealed-v1-") {
				t.Fatal("legacy template reused")
			}
		}
	}
}

func TestStrictServerWithNoPoolsFailsClosed(t *testing.T) {
	nc := &fakeNomad{}
	svc := newTestServiceWithOpts(t, nc, Options{}).(*service)
	for _, kind := range []Kind{KindBuild, KindAgent, KindShell} {
		for _, pool := range []string{"", "shared"} {
			req := JobRequest{Kind: kind, Pool: pool, Repo: "https://github.com/example/project", Script: "true"}
			if _, _, err := svc.Submit(context.Background(), req); err == nil {
				t.Fatalf("%s/%s admitted without a configured isolated pool", kind, pool)
			}
			if err := svc.redispatch(context.Background(), &record{Job: Job{Request: req}}, pool); err == nil {
				t.Fatal("replayed without a configured isolated pool")
			}
		}
	}
	if len(nc.dispatchCalls) != 0 {
		t.Fatal("refused job dispatched")
	}
	placeholder, _ := broker.NewPlaceholder()
	if err := svc.creds.Put("legacy", []broker.Entry{{Job: "legacy", Kind: broker.KindGitHub, Placeholder: placeholder, Token: "fixture-token"}}); err != nil {
		t.Fatal(err)
	}
	if entries, err := svc.BrokerEntries(context.Background(), "worker"); err != nil || len(entries) != 0 {
		t.Fatal("strict server served legacy broker entries")
	}
}
