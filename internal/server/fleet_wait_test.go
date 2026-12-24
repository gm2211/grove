package server

import (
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
