package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/server"
)

// The fleet after `grove worker update --all` on 2026-12-11: one Mac current, one behind, one on a
// grove too old to listen and offline, and the control plane current. One line each, in words.
func TestUpdateRowsReadAsSentences(t *testing.T) {
	fl := &server.FleetResponse{
		Workers: []server.FleetEntry{
			{Name: "studio", Online: true, Grove: &server.WorkerGrove{GroveReport: server.GroveReport{Version: "0.1.76", UpdateMode: server.UpdateModeAuto}}},
			{Name: "g-macbook-m5.local", Online: true, Grove: &server.WorkerGrove{GroveReport: server.GroveReport{Version: "0.1.77", UpdateMode: server.UpdateModeAuto}}},
			{Name: "servers-MacBook-Pro.local", Online: false},
		},
		ControlPlane: server.GroveReport{Version: "0.1.77"},
	}
	rows := updateRows([]string{"studio", "g-macbook-m5.local", "servers-MacBook-Pro.local"}, fl, "0.1.77", nil, true)
	var out bytes.Buffer
	writeUpdateRows(&out, rows, "0.1.77")
	got := out.String()
	for _, want := range []string{
		"Latest grove: 0.1.77",
		"g-macbook-m5.local         0.1.77  up to date",
		"studio                     0.1.76  updates to 0.1.77 once no job runs there",
		"servers-MacBook-Pro.local  ?       offline",
		"control plane              0.1.77  up to date",
		"Needs you:\n  servers-MacBook-Pro.local: ",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "has not reported") {
		t.Errorf("still the old wording:\n%s", got)
	}
}

func TestUpdateRowsRightAfterRestartIsNotTooOld(t *testing.T) {
	fl := &server.FleetResponse{
		Workers:      []server.FleetEntry{{Name: "studio", Online: true}},
		ServingSince: time.Now().Add(-10 * time.Second),
	}
	rows := updateRows([]string{"studio"}, fl, "0.1.94", nil, false)
	if len(rows) != 1 || strings.Contains(rows[0].Next, "older than") || rows[0].Todo != "" {
		t.Fatalf("a worker unreported right after a restart reads as too old: %+v", rows)
	}
	fl.ServingSince = time.Now().Add(-5 * time.Minute)
	rows = updateRows([]string{"studio"}, fl, "0.1.94", nil, false)
	if !strings.Contains(rows[0].Next, "older than 0.1.76") {
		t.Fatalf("a worker unreported long after a restart should read as too old: %+v", rows)
	}
}
