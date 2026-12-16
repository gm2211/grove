package dispatch

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/netip"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/broker"
	"github.com/gm2211/grove/internal/compute"
	"github.com/gm2211/grove/internal/conformance"
)

// TestSpec_OfflineBrokerUpgrade exercises the S28 boundary with the real
// dispatcher, Syncer and Store. The only upstream is an in-memory fixture.
func TestSpec_OfflineBrokerUpgrade(t *testing.T) {
	ctx := t.Context()
	nc := fakeWithReadyPools()
	s := newCredService(t, nc, "")
	job, _, err := s.Submit(ctx, credRequest())
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := s.store.get(job.ID)
	place(nc, rec.NomadJobID, "fixture", "running")
	entries, err := s.BrokerEntries(ctx, "fixture")
	if err != nil || len(entries) == 0 {
		t.Fatal("missing positive control for legacy publication")
	}
	store := broker.NewStore(0)
	source := netip.MustParseAddr("192.0.2.8")
	for i := range entries {
		entries[i].Source = source
	}
	if err := store.Replace(entries); err != nil {
		t.Fatal(err)
	}
	// Keep the same placed job, registry and cache through the policy change.
	s.opts.allowLegacyShared = false
	if s.UpdateCredentials(ctx, job.ID, credRequest().Credentials) == nil {
		t.Fatal("offline dispatcher refreshed a legacy job credential")
	}
	cleared := false
	for _, succeeded := range []bool{false, true, false, true} {
		// A fresh syncer over the same store avoids the sync throttle.
		syncer := broker.Syncer{Store: store, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
			Fetch: func(ctx context.Context) ([]broker.Entry, error) {
				if !succeeded {
					return nil, errors.New("fixture transport unavailable")
				}
				current, err := s.BrokerEntries(ctx, "fixture")
				if err != nil || len(current) != 0 {
					t.Fatal("offline publication must succeed with an empty set")
				}
				return current, nil
			},
		}
		syncer.Sync(ctx)
		if syncer.Synced() != succeeded {
			t.Fatal("unexpected refresh status")
		}
		if succeeded {
			cleared = true
		}
		for _, e := range entries {
			_, err := store.Lookup(e.Placeholder, e.Kind.Hosts()[0], source)
			if (!cleared && err != nil) || (cleared && !errors.Is(err, broker.ErrUnknownPlaceholder)) {
				t.Fatalf("lookup disagrees with S28 after successful refresh=%t", cleared)
			}
		}
	}
}

// TestSpec_OfflineAdmission compares the production admission function, with no
// legacy fixture opt-out, against the Lean offline admission model. The complete
// seven-Boolean decision space is exercised for each supported kind. Repository
// fixtures also distinguish absent and malformed URLs within the false class.
func TestSpec_OfflineAdmission(t *testing.T) {
	bin := conformance.LeanBinary(t)
	var queries, results []string
	accepted := map[Kind]int{}
	refused := map[Kind]int{}
	for _, kind := range []Kind{KindBuild, KindAgent, KindShell} {
		for mask := 0; mask < 128; mask++ {
			flag := func(bit uint) bool { return mask&(1<<bit) != 0 }
			repos := []string{"", "https://example.invalid/owner/repository", "git@github.com:owner/repository.git"}
			if flag(6) {
				repos = []string{"https://github.com/example/project"}
			}
			for _, repo := range repos {
				s := &service{pools: map[string]PoolConfig{}}
				pc := PoolConfig{Name: "fixture", Isolated: flag(1)}
				if flag(2) {
					pc.GPU = compute.BackendCUDA
				}
				if flag(0) {
					s.pools[pc.Name] = pc
				}
				req := JobRequest{Kind: kind, Pool: pc.Name, Repo: repo, Script: "true"}
				if flag(3) {
					req.GPU = &compute.Request{Backend: compute.BackendCUDA}
				}
				if flag(4) {
					req.Credentials = []Credential{{Kind: broker.KindGitHub, Env: "GH_TOKEN", Token: "fixture-token"}}
				}
				if flag(5) {
					req.Secrets = []string{"FIXTURE_SECRET"}
				}
				fields := []string{"admit", string(kind)}
				for bit := uint(0); bit < 7; bit++ {
					fields = append(fields, conformance.Bit(flag(bit)))
				}
				queries = append(queries, strings.Join(fields, "\t"))
				result := "refused"
				if s.validateBuildPolicy(req) == nil {
					result = "ok"
					accepted[kind]++
				} else {
					refused[kind]++
				}
				results = append(results, result)
			}
		}
		if accepted[kind] == 0 || refused[kind] == 0 {
			t.Fatalf("%s: missing positive or negative production cases", kind)
		}
	}
	bin.Compare(t, queries, results)
}
