package cutoff

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/orchard"
)

func TestStore_EngageRestorePersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cutoff.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.Status().Engaged() || s.Severed("mac-1") {
		t.Fatal("a fresh record has nothing cut off")
	}
	at := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	if err := s.Engage(at, "operator", "drill", []Worker{
		{Name: "mac-1", Bindings: []Binding{{IP: "100.64.0.5", Node: "nA"}}},
		{Name: "mac-1"}, // listed twice (Orchard and its broker credential): one entry
		{Name: "mac-2"},
	}); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("record mode: %v %v, want 0600", info, err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	st := reopened.Status()
	if !st.Engaged() || len(st.Workers) != 2 || st.Reason != "drill" || !st.EngagedAt.Equal(at) {
		t.Fatalf("reloaded record: %+v", st)
	}
	if !reopened.SeveredPeer("100.64.0.9", "nA", "") || !reopened.SeveredPeer("100.64.0.5", "", "") || !reopened.SeveredPeer("", "", "mac-2") {
		t.Fatal("a severed worker's machine (node id, address or host label) must be recognised")
	}
	if reopened.SeveredPeer("100.64.0.5", "nB", "laptop") {
		t.Fatal("the node id decides when both sides have one")
	}

	ok, err := reopened.Restore("mac-1", at.Add(time.Hour))
	if err != nil || !ok {
		t.Fatalf("restore: %v %v", ok, err)
	}
	if reopened.Severed("mac-1") || reopened.Bindings("mac-1") != nil || reopened.SeveredPeer("", "nA", "") {
		t.Fatal("a restored worker is no longer cut off")
	}
	if !reopened.Status().Engaged() {
		t.Fatal("mac-2 is still cut off, so the cutoff is still in force")
	}
	if ok, _ := reopened.Restore("mac-1", at); ok {
		t.Fatal("restoring twice reports nothing to restore")
	}
	reopened.Restore("mac-2", at.Add(2*time.Hour))
	if reopened.Status().Engaged() {
		t.Fatal("with every worker back, the cutoff is over")
	}

	// Engaging again severs a restored worker again and keeps its bindings.
	if err := reopened.Engage(at.Add(3*time.Hour), "argos", "", []Worker{{Name: "mac-1"}}); err != nil {
		t.Fatal(err)
	}
	if !reopened.Severed("mac-1") || len(reopened.Bindings("mac-1")) != 1 || reopened.Severed("mac-2") {
		t.Fatalf("re-engaged: %+v", reopened.Status())
	}
}

func TestStore_NilIsNothingCutOff(t *testing.T) {
	var s *Store
	if s.Severed("x") || s.SeveredPeer("1.2.3.4", "n", "x") || s.Status().Engaged() || s.Bindings("x") != nil {
		t.Fatal("a nil store cuts nothing off")
	}
	if err := s.Engage(time.Now(), "", "", nil); err == nil {
		t.Fatal("a nil store cannot record a cutoff, and must say so")
	}
}

func TestOpen_RefusesUnknownVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cutoff.json")
	os.WriteFile(path, []byte(`{"version":9,"workers":[]}`), 0o600)
	if _, err := Open(path); err == nil {
		t.Fatal("a record from a newer grove must not be read as empty")
	}
}

type fakeOrchard struct {
	orchard.Client
	created, resumed, execed []string
}

func (f *fakeOrchard) ListWorkers(context.Context) ([]orchard.Worker, error) {
	return []orchard.Worker{{Name: "mac-1"}, {Name: "mac-2"}}, nil
}
func (f *fakeOrchard) CreateVM(_ context.Context, spec orchard.VMSpec) (*orchard.VM, error) {
	f.created = append(f.created, spec.Name)
	return &orchard.VM{Name: spec.Name}, nil
}
func (f *fakeOrchard) ResumeWorker(_ context.Context, name string) error {
	f.resumed = append(f.resumed, name)
	return nil
}
func (f *fakeOrchard) GetVM(_ context.Context, name string) (*orchard.VM, error) {
	return &orchard.VM{Name: name, Worker: map[string]string{"a-mac-1-0": "mac-1", "a-mac-2-0": "mac-2"}[name]}, nil
}
func (f *fakeOrchard) Exec(_ context.Context, vm string, _ []string, _ orchard.ExecOptions) (orchard.ExecSession, error) {
	f.execed = append(f.execed, vm)
	return nil, nil
}

func TestGate_HidesAndRefusesSeveredWorkers(t *testing.T) {
	s, _ := Open("")
	s.Engage(time.Now(), "operator", "", []Worker{{Name: "mac-1"}})
	raw := &fakeOrchard{}
	g := Gate(raw, s)
	ctx := context.Background()

	workers, _ := g.ListWorkers(ctx)
	if len(workers) != 1 || workers[0].Name != "mac-2" {
		t.Fatalf("listed %+v, want only mac-2", workers)
	}
	var severed ErrSevered
	if _, err := g.CreateVM(ctx, orchard.VMSpec{Name: "a-mac-1-0", Worker: "mac-1"}); !errors.As(err, &severed) {
		t.Fatalf("CreateVM on a severed worker: %v", err)
	}
	if err := g.ResumeWorker(ctx, "mac-1"); !errors.As(err, &severed) {
		t.Fatalf("ResumeWorker of a severed worker: %v", err)
	}
	if _, err := g.Exec(ctx, "a-mac-1-0", []string{"true"}, orchard.ExecOptions{}); !errors.As(err, &severed) {
		t.Fatalf("Exec (Enrol's channel) into a severed worker's VM: %v", err)
	}
	if len(raw.created)+len(raw.resumed)+len(raw.execed) != 0 {
		t.Fatalf("severed calls reached Orchard: %+v", raw)
	}
	g.CreateVM(ctx, orchard.VMSpec{Name: "a-mac-2-0", Worker: "mac-2"})
	g.ResumeWorker(ctx, "mac-2")
	g.Exec(ctx, "a-mac-2-0", nil, orchard.ExecOptions{})
	if len(raw.created) != 1 || len(raw.resumed) != 1 || len(raw.execed) != 1 {
		t.Fatalf("calls for a worker not cut off must pass: %+v", raw)
	}
	s.Restore("mac-1", time.Now())
	if workers, _ := g.ListWorkers(ctx); len(workers) != 2 {
		t.Fatal("a re-enrolled worker is visible to the reconciler again")
	}
}
