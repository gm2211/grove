package cli

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/nomad"
	"github.com/gm2211/grove/internal/orchard"
	"github.com/gm2211/grove/internal/server"
)

type deniedNomad struct {
	nomad.Client
	err error
}

func (d deniedNomad) ListNodeTokens(context.Context) ([]nomad.NodeToken, error) { return nil, d.err }

type vmsOrchard struct {
	orchard.Client
	vms []orchard.VM
}

func (v vmsOrchard) ListVMs(context.Context) ([]orchard.VM, error) { return v.vms, nil }

func TestPrintNomadPermissions(t *testing.T) {
	var out bytes.Buffer
	printNomadPermissions(context.Background(), &out, deniedNomad{err: fmt.Errorf("nomad: list ACL tokens: %w", nomad.ErrPermissionDenied)})
	if got := out.String(); !strings.Contains(got, "DENIED") || !strings.Contains(got, "set a management token with `grove config set nomad.token -`") {
		t.Errorf("denied output = %q", got)
	}
	out.Reset()
	printNomadPermissions(context.Background(), &out, deniedNomad{})
	if out.Len() != 0 {
		t.Errorf("a management token prints nothing, got %q", out.String())
	}
}

func TestPrintBootLoops(t *testing.T) {
	var out bytes.Buffer
	printBootLoops(context.Background(), &out, vmsOrchard{vms: []orchard.VM{
		{Name: "linux-a-0", Worker: "a", RestartCount: 9},
		{Name: "linux-b-0", Worker: "b"},
	}})
	got := out.String()
	if !strings.Contains(got, "boot loop: worker a: 1 VM(s) boot-looping (up to 9 restarts") || strings.Contains(got, "worker b") {
		t.Errorf("output = %q", got)
	}
}

type workersOrchard struct {
	vmsOrchard
	workers []orchard.Worker
}

func (w workersOrchard) ListWorkers(context.Context) ([]orchard.Worker, error) { return w.workers, nil }

type nodesNomad struct {
	nomad.Client
	nodes []nomad.Node
}

func (n nodesNomad) ListNodes(context.Context) ([]nomad.Node, error) { return n.nodes, nil }

func TestPrintNotJoinedDirect_FallbackSaysVersionUnknown(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	started := now.Add(-39 * time.Hour)
	oc := workersOrchard{
		vmsOrchard{vms: []orchard.VM{
			{Name: "linux-a-0", Worker: "a", Status: "running", StartedAt: started},
			{Name: "linux-b-0", Worker: "b", Status: "running", StartedAt: started},
			{Name: "linux-c-0", Worker: "c", Status: "running", StartedAt: started},
		}},
		[]orchard.Worker{{Name: "a"}, {Name: "b", Offline: true}, {Name: "c"}},
	}
	nc := nodesNomad{nodes: []nomad.Node{{Name: "linux-c-0", Status: "ready"}}}
	var out bytes.Buffer
	printNotJoinedDirect(context.Background(), &out, &config.Config{}, oc, nc, now)
	got := out.String()
	if !strings.HasPrefix(got, "not joined: a: 1 running VM (linux-a-0) with no ready Nomad node for 39h; grove version unknown here") ||
		!strings.Contains(got, "brew upgrade gm2211/grove/grove && grove install --role worker") ||
		strings.Contains(got, "too old") || strings.Contains(got, "linux-b-0") || strings.Contains(got, "linux-c-0") {
		t.Errorf("output = %q", got)
	}
}

func TestPrintFleetStatus_NotJoinedUsesVersionAndReason(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	fl := &server.FleetResponse{
		Workers: []server.FleetEntry{{Name: "a", Online: true}},
		Problems: []fleet.Problem{{
			Kind: fleet.ProblemNotJoined, VM: "linux-a-0", Worker: "a", Since: now.Add(-39 * time.Hour),
			Reason: "dial tcp 100.101.229.60:4647: i/o timeout", Fix: fleet.NotJoinedFix(""),
		}},
	}
	var out bytes.Buffer
	printFleetStatus(&out, fl, now)
	got := out.String()
	for _, want := range []string{"not joined: a: 1 running VM", "grove too old to report its version", "last Nomad error: dial tcp 100.101.229.60:4647: i/o timeout", "grove install --role worker"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
}
