package dispatch

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/compute"
	"github.com/gm2211/grove/internal/nomad"
)

func gpuService(offers []compute.Offer, err error, pools ...PoolConfig) *service {
	s := placementService(pools...)
	s.opts.Compute = func(context.Context) ([]compute.Offer, error) { return offers, err }
	return s
}

var (
	gpuMacos  = PoolConfig{Name: "macos", OS: "darwin", Isolated: true}
	gpuLinux  = PoolConfig{Name: "linux", OS: "linux"}
	gpuMetal  = PoolConfig{Name: "metal", OS: "darwin", GPU: compute.BackendMetal}
	gpuMetal2 = PoolConfig{Name: "metalsmall", OS: "darwin", GPU: compute.BackendMetal}
	m5Offer   = compute.Offer{Worker: "m5", Pool: "metal", GPU: compute.GPU{Backend: compute.BackendMetal, Unified: true, MemoryMiB: 131072}, UsableMemoryMiB: 73728, Online: true}
	airOffer  = compute.Offer{Worker: "air", Pool: "metalsmall", GPU: compute.GPU{Backend: compute.BackendMetal, Unified: true, MemoryMiB: 16384}, UsableMemoryMiB: 12288, Online: true}
)

// A job without gpu never lands in a GPU pool, even when it would sort first.
func TestPlacePoolSkipsGPUPoolsForPlainJobs(t *testing.T) {
	s := gpuService(nil, nil, PoolConfig{Name: "aaa", OS: "darwin", GPU: compute.BackendMetal}, gpuMacos, gpuLinux)
	if got, err := s.placePool(context.Background(), JobRequest{}); err != nil || got != "macos" {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := gpuService(nil, nil, gpuMetal).placePool(context.Background(), JobRequest{}); err == nil {
		t.Fatal("a plain job was placed in the only (GPU) pool")
	}
}

func TestPlaceGPU(t *testing.T) {
	ctx := context.Background()
	offers := []compute.Offer{m5Offer, airOffer}
	pools := []PoolConfig{gpuMacos, gpuLinux, gpuMetal, gpuMetal2}
	for _, tc := range []struct {
		name string
		req  compute.Request
		want string
		err  string
	}{
		{"fast small job: the bigger unified Mac first", compute.Request{MinMemoryGiB: 8}, "metal", ""},
		{"needs 64 GiB", compute.Request{Backend: "metal", MinMemoryGiB: 64}, "metal", ""},
		{"too big says the largest", compute.Request{MinMemoryGiB: 100}, "", "largest GPU is 72 GiB (m5 in pool metal)"},
		{"no cuda anywhere", compute.Request{Backend: "cuda"}, "", "no GPU pool can run this job"},
	} {
		got, err := gpuService(offers, nil, pools...).placeGPU(ctx, JobRequest{GPU: &tc.req})
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: got %q, %v; want error %q", tc.name, got, err, tc.err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
	// An offline m5 loses to an available air for a job both fit.
	off := m5Offer
	off.Online = false
	if got, _ := gpuService([]compute.Offer{off, airOffer}, nil, pools...).placeGPU(ctx, JobRequest{GPU: &compute.Request{}}); got != "metalsmall" {
		t.Errorf("offline first: got %q", got)
	}
	// The catalog failing is an error, never a guess.
	if _, err := gpuService(nil, errors.New("orchard down"), pools...).placeGPU(ctx, JobRequest{GPU: &compute.Request{}}); err == nil || !strings.Contains(err.Error(), "orchard down") {
		t.Errorf("catalog error: %v", err)
	}
	// No catalog: first GPU pool of the backend by name.
	s := placementService(pools...)
	if got, err := s.placeGPU(ctx, JobRequest{GPU: &compute.Request{Backend: "metal"}}); err != nil || got != "metal" {
		t.Errorf("no catalog: %q %v", got, err)
	}
}

func TestValidateGPU(t *testing.T) {
	s := placementService(gpuMacos, gpuMetal)
	if err := s.validateGPU(JobRequest{Pool: "macos", GPU: &compute.Request{}}); err == nil || !strings.Contains(err.Error(), "has no GPU") {
		t.Errorf("gpu job in plain pool: %v", err)
	}
	if err := s.validateGPU(JobRequest{Pool: "metal", GPU: &compute.Request{Backend: "cuda"}}); err == nil || !strings.Contains(err.Error(), "has metal GPUs") {
		t.Errorf("wrong backend: %v", err)
	}
	if err := s.validateGPU(JobRequest{Pool: "metal", GPU: &compute.Request{Backend: "metal"}}); err != nil {
		t.Errorf("ok: %v", err)
	}
	if err := s.validateGPU(JobRequest{Pool: "metal"}); err != nil {
		t.Errorf("a named GPU pool for a plain job is the caller's choice: %v", err)
	}
	if err := validate(JobRequest{Kind: KindShell, Script: "x", GPU: &compute.Request{Prefer: "cheap"}}); err == nil {
		t.Error("bad gpu request accepted")
	}
	if !effectivePin(JobRequest{GPU: &compute.Request{}}) {
		t.Error("a GPU job must stay in its pool")
	}
}

func TestGPUMinMiB(t *testing.T) {
	card := func(mib int) compute.Offer {
		return compute.Offer{Worker: "g-windows", Pool: "cuda", GPU: compute.GPU{Backend: compute.BackendCUDA, MemoryMiB: mib}, UsableMemoryMiB: mib, Online: true}
	}
	s := gpuService([]compute.Offer{card(16303), card(8192), m5Offer}, nil, PoolConfig{Name: "cuda", OS: "linux", GPU: compute.BackendCUDA}, PoolConfig{Name: "metal", OS: "darwin", GPU: compute.BackendMetal})
	for _, c := range []struct {
		pool string
		gib  float64
		want int
	}{
		{"cuda", 0, 0},         // any card
		{"cuda", 4, 8192 - 64}, // the smallest that fits
		{"cuda", 8, 8192},      // never less than asked
		{"cuda", 12, 16303 - 64},
		{"metal", 12, 0}, // a Mac has one GPU; the pool is enough
	} {
		got, err := s.gpuMinMiB(context.Background(), JobRequest{Pool: c.pool, GPU: &compute.Request{MinMemoryGiB: c.gib}})
		if err != nil || got != c.want {
			t.Errorf("%s %v GiB: %d %v, want %d", c.pool, c.gib, got, err, c.want)
		}
	}
	if _, err := s.gpuMinMiB(context.Background(), JobRequest{Pool: "cuda", GPU: &compute.Request{Backend: "cuda", MinMemoryGiB: 20}}); err == nil || !strings.Contains(err.Error(), "15.9 GiB") {
		t.Errorf("too big for every card: %v", err)
	}
}

// A job that needs 12 GiB goes to a variant registered just before it, and its record keeps which.
func TestSubmit_GPUMemoryVariant(t *testing.T) {
	fn := &fakeNomad{dispatchResult: &nomad.DispatchResult{DispatchedJobID: "d1"}}
	opts := Options{
		Pools:     []PoolConfig{{Name: "cuda", OS: "linux", GPU: compute.BackendCUDA, NoBroker: true, NodePool: "cuda"}},
		StorePath: filepath.Join(t.TempDir(), "jobs.json"),
		Compute: func(context.Context) ([]compute.Offer, error) {
			return []compute.Offer{{Worker: "w", Pool: "cuda", GPU: compute.GPU{Backend: compute.BackendCUDA, MemoryMiB: 16303}, UsableMemoryMiB: 16303, Online: true}}, nil
		},
	}
	req := JobRequest{Kind: KindShell, Script: "true", GPU: &compute.Request{Backend: "cuda", MinMemoryGiB: 12}}
	svc, err := New(fn, opts)
	if err != nil {
		t.Fatal(err)
	}
	for _, pool := range []string{"", "cuda"} {
		req.Pool = pool
		if _, _, err := svc.Submit(context.Background(), req); err == nil || len(fn.registerCalls) != 0 || len(fn.dispatchCalls) != 0 {
			t.Fatal("production dispatch must reject GPU variants before registration")
		}
	}

	// Retain upstream coverage of the legacy template in a test-only service.
	req.Pool = "cuda"
	opts.allowLegacyShared = true
	svc, err = New(fn, opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.Submit(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	const name = "grove-shell-cuda-gpu16239"
	if len(fn.registerCalls) != 1 || !strings.Contains(fn.registerCalls[0], `job "`+name+`"`) {
		t.Fatalf("registered %d jobs, want %s", len(fn.registerCalls), name)
	}
	if len(fn.dispatchCalls) != 1 || fn.dispatchCalls[0].jobName != name {
		t.Fatalf("dispatched %+v, want %s", fn.dispatchCalls, name)
	}
}
