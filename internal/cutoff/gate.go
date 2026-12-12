package cutoff

import (
	"context"
	"fmt"

	"github.com/gm2211/grove/internal/orchard"
)

// ErrSevered is what Gate answers for anything aimed at a worker that is cut off.
type ErrSevered struct{ Worker string }

func (e ErrSevered) Error() string {
	return fmt.Sprintf("worker %s is cut off by an emergency cutoff; enrol it again with `grove setup` on that Mac", e.Worker)
}

// Gate wraps the Orchard client the fleet reconciler uses so that a severed worker does not
// exist for it: ListWorkers leaves it out (no VM is planned there, and its VMs become strays the
// reconciler deletes), and CreateVM, Exec (which is how Enrol pushes Nomad certificates and
// introduction tokens) and ResumeWorker refuse it. Everything else passes through.
func Gate(c orchard.Client, s *Store) orchard.Client {
	if s == nil {
		return c
	}
	return &gate{Client: c, store: s}
}

type gate struct {
	orchard.Client
	store *Store
}

func (g *gate) ListWorkers(ctx context.Context) ([]orchard.Worker, error) {
	workers, err := g.Client.ListWorkers(ctx)
	if err != nil {
		return nil, err
	}
	out := workers[:0:0]
	for _, w := range workers {
		if !g.store.Severed(w.Name) {
			out = append(out, w)
		}
	}
	return out, nil
}

func (g *gate) CreateVM(ctx context.Context, spec orchard.VMSpec) (*orchard.VM, error) {
	if spec.Worker != "" && g.store.Severed(spec.Worker) {
		return nil, ErrSevered{Worker: spec.Worker}
	}
	return g.Client.CreateVM(ctx, spec)
}

func (g *gate) ResumeWorker(ctx context.Context, name string) error {
	if g.store.Severed(name) {
		return ErrSevered{Worker: name}
	}
	return g.Client.ResumeWorker(ctx, name)
}

func (g *gate) Exec(ctx context.Context, vm string, command []string, opts orchard.ExecOptions) (orchard.ExecSession, error) {
	if g.store.Status().Engaged() {
		v, err := g.Client.GetVM(ctx, vm)
		if err != nil {
			return nil, err
		}
		if v != nil && g.store.Severed(v.Worker) {
			return nil, ErrSevered{Worker: v.Worker}
		}
	}
	return g.Client.Exec(ctx, vm, command, opts)
}
