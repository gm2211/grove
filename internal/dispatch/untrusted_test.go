package dispatch

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/grant"
)

// cloudPools is a shared Linux pool and a cloud node pool, as grove serve configures them.
func cloudPools() []PoolConfig {
	return []PoolConfig{
		{Name: "linux"},
		{Name: "cloud", NodePool: "cloud", NoBroker: true, Untrusted: true},
	}
}

func newCloudService(t *testing.T, opts Options) *service {
	t.Helper()
	opts.StorePath = filepath.Join(t.TempDir(), "jobs.json")
	opts.StatusTTL = time.Millisecond
	opts.Pools = cloudPools()
	svc, err := New(fakeWithReadyPools(), opts)
	if err != nil {
		t.Fatal(err)
	}
	return svc.(*service)
}

// A cloud node pool runs a job only when the job names it, and grove hands that job nothing: no
// credentials, no named secrets, no private-repo token.
func TestUntrustedPool_GetsNothing(t *testing.T) {
	ctx := context.Background()
	auth := &fakeRepoAuth{repo: "https://github.com/gm2211/grove", token: "ghp_secret"}
	svc := newCloudService(t, Options{RepoAuth: auth, Secrets: fakeSecrets{"API_KEY": "s3cret"}})
	nc := svc.nomad.(*fakeNomad)

	req := credRequest()
	req.Pool = "cloud"
	if _, _, err := svc.Submit(ctx, req); err == nil || !strings.Contains(err.Error(), "cloud") {
		t.Fatalf("credentials on a cloud pool: err = %v, want a refusal naming the cloud pool", err)
	}
	if _, _, err := svc.Submit(ctx, JobRequest{Kind: KindShell, Pool: "cloud", Script: "true\n", Secrets: []string{"API_KEY"}}); err == nil {
		t.Fatal("a named secret reached a cloud pool's job")
	}
	if len(nc.dispatchCalls) != 0 {
		t.Fatalf("a refused job was dispatched: %d", len(nc.dispatchCalls))
	}

	job, _, err := svc.Submit(ctx, JobRequest{
		Kind: KindBuild, Pool: "cloud", Repo: "https://github.com/gm2211/grove", Ref: "main", Script: "make test",
		Caller: grant.Caller{ID: "operator", Operator: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !job.Untrusted {
		t.Fatal("the job record doesn't say it ran on a cloud node")
	}
	if tok := dispatchedToken(t, nc); tok != "" {
		t.Fatalf("a cloud pool's job got a clone token line %q", tok)
	}
	if p := string(nc.dispatchCalls[0].payload); strings.Contains(p, "ghp_secret") {
		t.Fatalf("the armed token reached a cloud node: %q", p)
	}
	for _, c := range auth.calls {
		t.Errorf("asked for a token for %s on a cloud pool", c)
	}
}

// A job that names no pool never lands on a cloud node.
func TestUntrustedPool_NeverPlaced(t *testing.T) {
	svc := newCloudService(t, Options{})
	got, err := svc.placePool(context.Background(), JobRequest{Kind: KindShell, Script: "true\n"})
	if err != nil || got != "linux" {
		t.Fatalf("placePool = %q, %v; want linux", got, err)
	}
}
