package server

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/fleet"
)

func TestFleetReconcileStatus_ListsWaitingVMs(t *testing.T) {
	var s FleetReconcileStatus
	s.Report(fleet.Plan{Waiting: []fleet.PlannedWait{{Name: "linux-mac1-0"}}}, nil, time.Now())
	if got := s.response().LastPlan.Waiting; !slices.Equal(got, []string{"linux-mac1-0"}) {
		t.Fatalf("waiting %v", got)
	}
}

type markingNomad struct {
	*fakeNomad
	marked []string
}

func (m *markingNomad) DrainNodeToReplace(_ context.Context, id string, _ time.Duration) error {
	m.marked = append(m.marked, id)
	return nil
}

// A snooze's drain carries the mark the fleet reconciler undoes, so a VM that outlives the snooze
// takes jobs again.
func TestSnooze_DrainIsMarkedSoItCanBeUndone(t *testing.T) {
	e := newSnoozeEnv(t)
	nc := &markingNomad{fakeNomad: e.nc}
	e.srv.nomad = nc
	if rec := e.do(http.MethodPost, "/workers/mac1/snooze", `{}`, e.owner); rec.Code != http.StatusOK {
		t.Fatalf("snooze = %d %s", rec.Code, rec.Body)
	}
	if !slices.Equal(nc.marked, []string{"n1"}) || len(e.nc.drainCalls) != 0 {
		t.Fatalf("marked %v, plain drains %+v", nc.marked, e.nc.drainCalls)
	}
}
