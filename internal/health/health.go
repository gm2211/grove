// Package health watches where jobs get lost and acts on machines that keep losing them: a VM that
// loses jobs again and again is rebuilt (sealed and shared pools alike), and a Mac whose sealed
// VMs keep losing them stops getting work until an operator resumes it (`grove worker resume`).
// A shared pool's losses never pause a Mac: in a shared pool a Mac leaving (sleep, reboot,
// unplugged) is routine, its jobs are rerun elsewhere, and it rejoins when it is back.
//
// It reads the attempt records the job drivers keep (dispatch.Job.Attempts). A job grove
// quarantined is left out: it takes machines down, so its losses say nothing about them.
package health

import (
	"context"
	"log/slog"
	"sort"
	"time"

	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/orchard"
	"github.com/gm2211/grove/internal/snooze"
)

// Defaults for Monitor's thresholds.
const (
	// DefaultWindow is how far back losses count.
	DefaultWindow = time.Hour
	// DefaultVMLosses is how many different jobs one VM may lose, with no job finishing in it in
	// between, before it is rebuilt.
	DefaultVMLosses = 2
	// DefaultMachineLosses is how many different jobs one machine's VMs may lose, in at least two of
	// its VMs and with no job finishing on it in between, before the machine stops getting work.
	DefaultMachineLosses = 3
)

// Monitor applies the rules on every Tick. Its memory of what it already did lives only in the
// process: after a restart it may rebuild a VM or pause a machine once more for the same losses.
type Monitor struct {
	Jobs    dispatch.Service
	Orchard orchard.Client
	Log     *slog.Logger
	Now     func() time.Time

	// Pauses, when set (the snooze store), is told about every machine the monitor pauses, so a
	// snooze ending later does not resume a machine health stopped. A machine already paused
	// only by a snooze still gets its health reason recorded, with no Orchard call.
	Pauses interface {
		Get(worker string) snooze.Entry
		SetHealth(worker string, at time.Time, jobs int) error
		Lock(worker string) (unlock func())
	}

	Window        time.Duration
	VMLosses      int
	MachineLosses int

	// rebuilt holds the VMs (name/UID) already deleted for rebuilding.
	rebuilt map[string]bool
	// paused holds when the monitor paused each machine; only losses after that count again.
	paused map[string]time.Time
}

// Run ticks every interval until ctx is done.
func (m *Monitor) Run(ctx context.Context, interval time.Duration) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		m.Tick(ctx)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// event is one finished attempt.
type event struct {
	at      time.Time
	start   time.Time
	job     string
	vm      string // name/UID: a rebuilt VM keeps its name but is a new VM
	vmName  string
	vmUID   string
	machine string
	lost    bool
	// shared marks a shared pool's attempt (one with a Nomad allocation). Its VM counts, its
	// machine doesn't: a worker Mac leaving the fleet loses every shared job on it at once, and
	// is welcome back when it returns (dispatch's reschedule.go reruns those jobs elsewhere).
	shared bool
}

// Tick looks at the recent attempts and acts on what they show.
func (m *Monitor) Tick(ctx context.Context) {
	m.defaults()
	jobs, err := m.Jobs.List(ctx)
	if err != nil {
		m.Log.Warn("health: could not list jobs", "err", err)
		return
	}
	events := recentEvents(jobs, m.Now().Add(-m.Window))

	for vm, losses := range lossesBy(events, func(e event) string { return e.vm }) {
		if len(losses.jobs) < m.VMLosses || m.rebuilt[vm] {
			continue
		}
		m.rebuilt[vm] = true
		// The VM may already have been replaced under the same name; the new one is innocent. A
		// shared pool's attempt names its VM but not its UID (Nomad knows only the name): there,
		// a VM created after the first of the losses began is the replacement.
		current, err := m.Orchard.GetVM(ctx, losses.vmName)
		if err != nil || current == nil {
			continue
		}
		if (losses.vmUID != "" && current.UID != losses.vmUID) || (losses.vmUID == "" && !current.CreatedAt.Before(losses.firstStart)) {
			continue
		}
		m.Log.Warn("health: rebuilding a VM that keeps losing jobs", "vm", losses.vmName, "jobs", sortedKeys(losses.jobs))
		if err := fleet.RemoveVM(ctx, fleet.Remover{Orchard: m.Orchard, Log: m.Log}, fleet.VMRemoval{
			Name: losses.vmName, Reason: "keeps losing jobs", Exception: fleet.ExceptSafety,
		}); err != nil {
			m.Log.Warn("health: could not delete the VM; it will be retried next time", "vm", losses.vmName, "err", err)
			delete(m.rebuilt, vm)
		}
	}

	machineEvents := events[:0:0]
	for _, e := range events {
		if !(e.shared && e.lost) {
			machineEvents = append(machineEvents, e)
		}
	}
	byMachine := lossesBy(machineEvents, func(e event) string { return e.machine })
	if len(byMachine) == 0 {
		return
	}
	for machine, losses := range byMachine {
		since := m.paused[machine]
		jobs, vms := losses.after(since)
		if machine == "" || jobs < m.MachineLosses || vms < 2 {
			continue
		}
		m.pauseMachine(ctx, machine, losses, jobs)
	}
}

// pauseMachine stops work on machine, holding its pause lock (snooze.Store.Lock) from reading
// Orchard's pause bit to recording the reason, so no snooze or resume lands in between.
func (m *Monitor) pauseMachine(ctx context.Context, machine string, l losses, jobs int) {
	if m.Pauses != nil {
		defer m.Pauses.Lock(machine)()
	}
	workers, err := m.Orchard.ListWorkers(ctx)
	if err != nil {
		m.Log.Warn("health: could not list machines", "err", err)
		return
	}
	alreadyPaused := false
	for _, w := range workers {
		if w.Name == machine {
			alreadyPaused = w.SchedulingPaused
		}
	}
	if alreadyPaused {
		// Paused by a snooze alone: the losses still say the machine is unhealthy, and the
		// snooze ending must not put it back to work.
		if m.Pauses != nil {
			if e := m.Pauses.Get(machine); e.Health == nil && e.Operator == nil && e.Active(m.Now()) {
				if err := m.Pauses.SetHealth(machine, m.Now(), jobs); err != nil {
					m.Log.Warn("health: could not record the pause reason", "machine", machine, "err", err)
				} else {
					m.paused[machine] = m.Now()
				}
			}
		}
		return
	}
	m.Log.Warn("health: stopping work on a machine whose VMs keep losing jobs; resume it with `grove worker resume`",
		"machine", machine, "jobs", sortedKeys(l.jobs))
	if err := m.Orchard.PauseWorker(ctx, machine); err != nil {
		m.Log.Warn("health: could not pause the machine", "machine", machine, "err", err)
		return
	}
	m.paused[machine] = m.Now()
	if m.Pauses != nil {
		if err := m.Pauses.SetHealth(machine, m.Now(), jobs); err != nil {
			m.Log.Warn("health: could not record the pause reason", "machine", machine, "err", err)
		}
	}
}

func (m *Monitor) defaults() {
	if m.Log == nil {
		m.Log = slog.Default()
	}
	if m.Now == nil {
		m.Now = time.Now
	}
	if m.Window <= 0 {
		m.Window = DefaultWindow
	}
	if m.VMLosses <= 0 {
		m.VMLosses = DefaultVMLosses
	}
	if m.MachineLosses <= 0 {
		m.MachineLosses = DefaultMachineLosses
	}
	if m.rebuilt == nil {
		m.rebuilt = map[string]bool{}
	}
	if m.paused == nil {
		m.paused = map[string]time.Time{}
	}
}

// recentEvents is every attempt that finished after since, oldest first, leaving out quarantined
// jobs.
func recentEvents(jobs []dispatch.Job, since time.Time) []event {
	var events []event
	for _, job := range jobs {
		if job.Quarantined {
			continue
		}
		for _, a := range job.Attempts {
			if a.FinishedAt == nil || a.FinishedAt.Before(since) {
				continue
			}
			switch a.Outcome {
			case dispatch.AttemptLost, dispatch.AttemptExited:
			default:
				continue // canceled or never set up: says nothing about the machine
			}
			events = append(events, event{
				at: *a.FinishedAt, start: a.StartedAt, job: job.ID, vm: a.VM + "/" + a.VMUID, vmName: a.VM, vmUID: a.VMUID,
				machine: a.Worker, lost: a.Outcome == dispatch.AttemptLost, shared: a.Alloc != "",
			})
		}
	}
	sort.Slice(events, func(i, j int) bool { return events[i].at.Before(events[j].at) })
	return events
}

// losses is what a VM or machine lost since a job last finished in it.
type losses struct {
	vmName string
	vmUID  string
	// firstStart is when the earliest of the losses began.
	firstStart time.Time
	jobs       map[string]bool
	events     []event
}

// after counts the different jobs lost after t, and in how many different VMs.
func (l losses) after(t time.Time) (jobs, vms int) {
	j, v := map[string]bool{}, map[string]bool{}
	for _, e := range l.events {
		if e.at.After(t) {
			j[e.job], v[e.vm] = true, true
		}
	}
	return len(j), len(v)
}

// lossesBy groups events by key, keeping only the losses after each group's last finished job.
func lossesBy(events []event, key func(event) string) map[string]losses {
	out := map[string]losses{}
	for _, e := range events {
		k := key(e)
		if !e.lost {
			delete(out, k) // a job finished there: the slate is clean
			continue
		}
		l, ok := out[k]
		if !ok {
			l = losses{vmName: e.vmName, vmUID: e.vmUID, firstStart: e.start, jobs: map[string]bool{}}
		}
		if e.start.Before(l.firstStart) {
			l.firstStart = e.start
		}
		l.jobs[e.job] = true
		l.events = append(l.events, e)
		out[k] = l
	}
	return out
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
