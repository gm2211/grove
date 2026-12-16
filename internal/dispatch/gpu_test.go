package dispatch

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/compute"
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
