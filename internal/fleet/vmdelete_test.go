package fleet

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/orchard"
)

type deleteRecorder struct{ deleted []string }

func (d *deleteRecorder) DeleteVM(_ context.Context, name string) error {
	d.deleted = append(d.deleted, name)
	return nil
}

type fakeLiveAllocs map[string]int

func (f fakeLiveAllocs) LiveAllocs(_ context.Context, vm string) (int, error) { return f[vm], nil }

func resetTripwire(t *testing.T, now time.Time) {
	t.Helper()
	tripwire.mu.Lock()
	tripwire.count, tripwire.trips, tripwire.now = 0, nil, func() time.Time { return now }
	tripwire.mu.Unlock()
	t.Cleanup(func() {
		tripwire.mu.Lock()
		tripwire.count, tripwire.trips, tripwire.now = 0, nil, nil
		tripwire.mu.Unlock()
	})
}

// The choke point deletes a VM with no exception only when the busy view shows it idle.
func TestRemoveVM_OnlyAnIdleVMGoesWithoutAnException(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		busy BusyView
		want bool
	}{
		{"idle", BusyView{Known: true, Busy: map[string]bool{"vm": false}}, true},
		{"not in the view (no node)", BusyView{Known: true}, true},
		{"busy", BusyView{Known: true, Busy: map[string]bool{"vm": true}}, false},
		{"nothing knows", BusyView{}, false},
	} {
		d := &deleteRecorder{}
		err := RemoveVM(ctx, Remover{Orchard: d}, VMRemoval{Name: "vm", Reason: "spec changed", Busy: tc.busy})
		if got := len(d.deleted) == 1; got != tc.want {
			t.Fatalf("%s: deleted %v, want %v (err %v)", tc.name, d.deleted, tc.want, err)
		}
		if !tc.want && !errors.Is(err, ErrVMBusy) {
			t.Fatalf("%s: err %v, want ErrVMBusy", tc.name, err)
		}
	}
}

// Each named exception deletes a busy VM, and the tripwire stays quiet for it.
func TestRemoveVM_NamedExceptionsDeleteABusyVM(t *testing.T) {
	resetTripwire(t, time.Now())
	busy := BusyView{Known: true, Busy: map[string]bool{"vm": true}}
	for _, exc := range []DeleteException{ExceptSafety, ExceptCutoff, ExceptDrainDeadline, ExceptDead, ExceptSealed, ExceptOperator, ExceptUnchecked} {
		d := &deleteRecorder{}
		if err := RemoveVM(context.Background(), Remover{Orchard: d, Allocs: fakeLiveAllocs{"vm": 1}}, VMRemoval{Name: "vm", Exception: exc, Busy: busy}); err != nil || len(d.deleted) != 1 {
			t.Fatalf("%s: deleted %v, err %v", exc, d.deleted, err)
		}
	}
	if n := TripwireCount(); n != 0 {
		t.Fatalf("tripwire fired %d times under named exceptions", n)
	}
}

// When the busy view says idle but Nomad still reports a live allocation (the shape of #325 and
// #331), the delete is logged at error and listed as a fleet problem.
func TestRemoveVM_TripwireFiresWhenNomadStillHasAJob(t *testing.T) {
	now := time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)
	resetTripwire(t, now)
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	d := &deleteRecorder{}
	err := RemoveVM(context.Background(), Remover{Orchard: d, Allocs: fakeLiveAllocs{"linux-mac1-0": 2}, Log: log},
		VMRemoval{Name: "linux-mac1-0", Reason: "spec changed", Busy: BusyView{Known: true}})
	if err != nil || len(d.deleted) != 1 {
		t.Fatalf("deleted %v, err %v", d.deleted, err)
	}
	if !strings.Contains(logs.String(), "level=ERROR") || !strings.Contains(logs.String(), "TRIPWIRE") {
		t.Fatalf("no error log: %s", logs.String())
	}
	if TripwireCount() != 1 {
		t.Fatalf("count %d", TripwireCount())
	}
	ps := TripwireProblems(now.Add(time.Hour))
	if len(ps) != 1 || ps[0].Kind != ProblemDeletedUnderJob || ps[0].VM != "linux-mac1-0" || ps[0].Pool != "linux" || ps[0].Worker != "mac1" {
		t.Fatalf("problems %+v", ps)
	}
	if ps := TripwireProblems(now.Add(tripwireKeep)); len(ps) != 0 {
		t.Fatalf("kept past a day: %+v", ps)
	}

	// An idle VM Nomad agrees is idle trips nothing.
	logs.Reset()
	if err := RemoveVM(context.Background(), Remover{Orchard: d, Allocs: fakeLiveAllocs{}, Log: log},
		VMRemoval{Name: "linux-mac2-0", Busy: BusyView{Known: true}}); err != nil || TripwireCount() != 1 || logs.Len() != 0 {
		t.Fatalf("err %v, count %d, logs %q", err, TripwireCount(), logs.String())
	}
}

// Apply keeps a VM the choke point refuses, and its replacement waits with it.
func TestApply_ARefusedDeleteKeepsTheVMAndSkipsItsReplacement(t *testing.T) {
	client := &fakeOrchardClient{}
	r := &Reconciler{Client: client}
	plan := Plan{
		Deletes: []PlannedDelete{{Name: "busy-vm"}, {Name: "idle-vm"}},
		Creates: []PlannedCreate{{Spec: orchard.VMSpec{Name: "busy-vm"}}, {Spec: orchard.VMSpec{Name: "idle-vm"}}},
		Busy:    BusyView{Known: true, Busy: map[string]bool{"busy-vm": true}},
	}
	if err := r.Apply(context.Background(), plan); err != nil {
		t.Fatal(err)
	}
	if strings.Join(client.deleted, ",") != "idle-vm" || len(client.created) != 1 || client.created[0].Name != "idle-vm" {
		t.Fatalf("deleted %v, created %+v", client.deleted, client.created)
	}
}

// F7 against the real Plan and Apply, one case per delete trigger the model has: with the VM's
// job running, no trigger deletes it; once idle, each does.
func TestF7_NoTriggerDeletesABusyVM(t *testing.T) {
	triggers := map[string]func(f *replaceFixture){
		"spec":     func(f *replaceFixture) { f.image(newImage) },
		"pause":    func(f *replaceFixture) { f.client.workers[0].SchedulingPaused = true },
		"shrink":   func(f *replaceFixture) { f.r.Spec.Pools[0].PerWorker = 0 },
		"selector": func(f *replaceFixture) { f.r.Spec.Pools[0].WorkerSelector = map[string]string{"role": "other"} },
		"removal":  func(f *replaceFixture) { f.r.Spec.Pools = nil },
		"ttl":      func(f *replaceFixture) { f.ttl(12*time.Hour, 11*time.Hour) },
		"overload": func(f *replaceFixture) {
			c := newLoadClock()
			c.run("mac1", studioLoad, overloadAfter)
			f.r.Options.HostLoads = c.h
		},
	}
	for name, trigger := range triggers {
		f := newReplaceFixture(t, "mac1")
		trigger(f)
		f.busy(mac1VM)
		f.tick()
		if len(f.client.deleted) != 0 {
			t.Fatalf("%s: a busy VM was deleted: %v", name, f.client.deleted)
		}
		f.busy()
		f.tick()
		if strings.Join(f.client.deleted, ",") != mac1VM {
			t.Fatalf("%s: idle, the VM goes: deleted %v", name, f.client.deleted)
		}
	}
}
