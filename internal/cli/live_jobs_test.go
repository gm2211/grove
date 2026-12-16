package cli

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/compute"
	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/nomad"
)

// acceptingNomad registers and dispatches whatever it is given. Any other call panics.
type acceptingNomad struct {
	nomad.Client
	registered []string
	dispatched []map[string]string
}

func (n *acceptingNomad) ListNodes(context.Context) ([]nomad.Node, error)      { return nil, nil }
func (n *acceptingNomad) EnsureNodePool(context.Context, string, string) error { return nil }
func (n *acceptingNomad) RegisterJobFile(_ context.Context, hcl string) error {
	n.registered = append(n.registered, hcl)
	return nil
}
func (n *acceptingNomad) Dispatch(_ context.Context, _ string, meta map[string]string, _ []byte) (*nomad.DispatchResult, error) {
	n.dispatched = append(n.dispatched, meta)
	return &nomad.DispatchResult{DispatchedJobID: "d1"}, nil
}

// The jobs Argos sends, as it sends them, on the pools of the fleet it sends them to. A change that
// refuses one of them stops all of Argos's work, so it needs Argos
// changed first. v0.1.107 refused the fleet, and these agent, lint and GPU jobs.
func TestLiveFleet_AcceptsArgosJobs(t *testing.T) {
	const repo = `"repo":"https://github.com/o/r","ref":"0123456789012345678901234567890123456789","env":{"ARGOS_FLEET_JOB":"1"},"requester":"argos"`
	pools, err := poolConfigs(&config.Config{Fleet: filepath.Join("testdata", "live-fleet.yaml")})
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ job, pool string }{
		"agent session": {`{"kind":"build",` + repo + `,"script":"claude -p hi","timeout":"1h","xcode":true,
			"credentials":[{"kind":"anthropic","env":"CLAUDE_CODE_OAUTH_TOKEN","token":"not-a-real-token"}]}`, "macos"},
		"lint with a toolchain": {`{"kind":"build",` + repo + `,"script":"bash scripts/lint-all.sh","timeout":"1h",
			"environment":{"toolchain":{"rust":{"version":"1.99.1","components":["clippy","rustfmt"]},"python":{"version":"3.13.1"}}}}`, "macos"},
		"pull request check": {`{"kind":"build",` + repo + `,"script":"make ci","timeout":"30m"}`, "macos"},
		"GPU job":            {`{"kind":"shell","script":"nvidia-smi","gpu":{"backend":"cuda","minMemoryGiB":8}}`, "cuda"},
	} {
		t.Run(name, func(t *testing.T) {
			n := &acceptingNomad{}
			if err := dispatch.EnsureJobs(context.Background(), n, pools); err != nil {
				t.Fatal(err)
			}
			svc, err := dispatch.New(n, dispatch.Options{
				Pools: pools, StorePath: filepath.Join(t.TempDir(), "jobs.json"),
				Compute: func(context.Context) ([]compute.Offer, error) {
					return []compute.Offer{{Worker: "w", Pool: "cuda", GPU: compute.GPU{Backend: compute.BackendCUDA, MemoryMiB: 16303}, UsableMemoryMiB: 16303, Online: true}}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			var req dispatch.JobRequest
			if err := json.Unmarshal([]byte(tc.job), &req); err != nil {
				t.Fatal(err)
			}
			job, _, err := svc.Submit(context.Background(), req)
			if err != nil {
				t.Fatalf("refused: %v", err)
			}
			if job.Request.Pool != tc.pool || len(n.dispatched) != 1 {
				t.Fatalf("pool %q, %d dispatched; want one in %s", job.Request.Pool, len(n.dispatched), tc.pool)
			}
			for k, v := range n.dispatched[0] {
				if strings.Contains(v, "not-a-real-token") {
					t.Fatalf("the credential itself reached the job, in %s", k)
				}
			}
		})
	}
}
