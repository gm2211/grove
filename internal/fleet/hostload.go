package fleet

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A worker Mac often does other work than grove's: the control plane itself, an agent's own builds,
// someone's desktop. Orchard's capacity numbers know nothing of that, so a Mac already swapping kept
// its VMs and kept getting jobs. Each worker's broker therefore reports how loaded its Mac is
// (HostLoad), and while a Mac is overloaded grove gives it no new job and takes its idle shared VMs
// away, as if it were snoozed: a running job finishes, and jobs queue for the pool's other workers.
// It comes back by itself once the Mac has been calm for a while.

// macOS's kern.memorystatus_vm_pressure_level values.
const (
	memoryPressureNormal   = 1
	memoryPressureWarning  = 2
	memoryPressureCritical = 4
)

const (
	// overloadLoad and calmLoad are 5-minute load averages per core. grove's own VMs can keep a
	// Mac well above 1; above overloadLoad several other things are fighting them for the CPU.
	// They count niced background work like any other, though it gives way to everything else: at
	// load 30 on 10 cores Argos on the Studio still answered in 3 ms, and a limit of 2.5 per core
	// took that Mac's only macOS slot three times in one day (2026-12-31). Past 40, grove's own job
	// listings there timed out. A Mac short of memory is caught by the memory rules, whatever its load.
	overloadLoad = 3.5
	calmLoad     = 2
	// overloadAfter is how long a Mac must be overloaded before grove backs off, so that a spike
	// costs no VM.
	overloadAfter = 2 * time.Minute
	// calmAfter is how long it must then be calm before it gets VMs again. It doubles, up to
	// maxCalmAfter, each time the Mac is overloaded again within relapseWindow of coming back:
	// then the VMs themselves may be what it can't carry.
	calmAfter     = 10 * time.Minute
	maxCalmAfter  = 20 * time.Minute
	relapseWindow = 2 * time.Hour
	// hostLoadStale is how long a report counts. A broker reports every 30 seconds.
	hostLoadStale = 10 * time.Minute
)

// HostLoad is how loaded a worker Mac is, all of it, not only its VMs.
type HostLoad struct {
	Cores int `json:"cores"`
	// Load5 is the 5-minute load average.
	Load5     float64 `json:"load5"`
	MemoryMiB uint64  `json:"memoryMiB"`
	SwapMiB   uint64  `json:"swapMiB"`
	// Pressure is macOS's memory pressure level: 1 normal, 2 warning, 4 critical.
	Pressure int `json:"pressure"`
}

// String is l as a report header carries it; ParseHostLoad reads it back.
func (l HostLoad) String() string {
	return fmt.Sprintf("cores=%d load5=%.2f memory=%d swap=%d pressure=%d", l.Cores, l.Load5, l.MemoryMiB, l.SwapMiB, l.Pressure)
}

var hostLoadRE = regexp.MustCompile(`^cores=([0-9]{1,4}) load5=([0-9]{1,6}\.[0-9]{2}) memory=([0-9]{1,9}) swap=([0-9]{1,9}) pressure=([124])$`)

// ParseHostLoad reads what String wrote and nothing else.
func ParseHostLoad(s string) (HostLoad, bool) {
	m := hostLoadRE.FindStringSubmatch(s)
	if m == nil {
		return HostLoad{}, false
	}
	// The pattern leaves nothing that fails to parse.
	var l HostLoad
	l.Cores, _ = strconv.Atoi(m[1])
	l.Load5, _ = strconv.ParseFloat(m[2], 64)
	l.MemoryMiB, _ = strconv.ParseUint(m[3], 10, 64)
	l.SwapMiB, _ = strconv.ParseUint(m[4], 10, 64)
	l.Pressure, _ = strconv.Atoi(m[5])
	return l, l.Cores > 0 && l.MemoryMiB > 0
}

// overloaded says why the Mac has too much to do, or "". Swap counts only under memory pressure:
// macOS leaves it allocated long after the memory was needed.
func (l HostLoad) overloaded() string {
	var why []string
	if l.Load5 >= overloadLoad*float64(l.Cores) {
		why = append(why, fmt.Sprintf("load %.0f on %d cores", l.Load5, l.Cores))
	}
	switch {
	case l.Pressure >= memoryPressureCritical:
		why = append(why, "memory pressure critical")
	case l.Pressure >= memoryPressureWarning && l.SwapMiB >= l.MemoryMiB:
		why = append(why, fmt.Sprintf("%d GiB swapped out with %d GiB of memory", l.SwapMiB/1024, l.MemoryMiB/1024))
	}
	return strings.Join(why, ", ")
}

func (l HostLoad) calm() bool {
	return l.Pressure == memoryPressureNormal && l.Load5 < calmLoad*float64(l.Cores)
}

// Overload is a worker Mac grove is holding back from.
type Overload struct {
	Since  time.Time `json:"since"`
	Reason string    `json:"reason"`
}

// HostLoads turns the workers' reports into which Macs are overloaded. In memory only, like
// VMFirewalls: a worker that has said nothing (an older grove, a control plane that just started) is
// not held back. The zero value is ready; a nil *HostLoads knows nothing.
type HostLoads struct {
	Now func() time.Time

	mu sync.Mutex
	m  map[string]*hostLoadState
}

type hostLoadState struct {
	at        time.Time // the last report
	badSince  time.Time // overloaded without a break since; zero when it isn't
	calmSince time.Time // calm without a break since; zero when it isn't
	over      *Overload // set while grove holds back
	cameBack  time.Time // when the last overload ended
	calmFor   time.Duration
}

func (h *HostLoads) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

// Observe records worker's report and says whether grove starts or stops holding back from it.
func (h *HostLoads) Observe(worker string, l HostLoad) (changed bool) {
	if h == nil || worker == "" {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	s := h.m[worker]
	if s == nil || now.Sub(s.at) >= hostLoadStale {
		s = &hostLoadState{}
		if h.m == nil {
			h.m = map[string]*hostLoadState{}
		}
		h.m[worker] = s
	}
	s.at = now

	why := l.overloaded()
	if why == "" {
		s.badSince = time.Time{}
	} else if s.badSince.IsZero() {
		s.badSince = now
	}
	if !l.calm() {
		s.calmSince = time.Time{}
	} else if s.calmSince.IsZero() {
		s.calmSince = now
	}

	if s.over != nil {
		if why != "" {
			s.over.Reason = why
		}
		if s.calmSince.IsZero() || now.Sub(s.calmSince) < s.calmFor {
			return false
		}
		s.over, s.cameBack = nil, now
		return true
	}
	if why == "" || now.Sub(s.badSince) < overloadAfter {
		return false
	}
	if !s.cameBack.IsZero() && now.Sub(s.cameBack) < relapseWindow {
		s.calmFor = min(2*s.calmFor, maxCalmAfter)
	} else {
		s.calmFor = calmAfter
	}
	s.over = &Overload{Since: now, Reason: why}
	return true
}

// Overloaded is why grove holds back from worker, if it does.
func (h *HostLoads) Overloaded(worker string) (Overload, bool) {
	if h == nil {
		return Overload{}, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.m[worker]
	if s == nil || s.over == nil || h.now().Sub(s.at) >= hostLoadStale {
		return Overload{}, false
	}
	return *s.over, true
}

// OverloadProblem is o as a problem of worker, for GET /fleet.
func OverloadProblem(worker string, o Overload) Problem {
	return Problem{Kind: ProblemOverloaded, Worker: worker, Since: o.Since,
		Detail: "this Mac is overloaded (" + o.Reason + "), so it gets no new jobs and its idle VMs are removed; it takes jobs again by itself once it has been calm for a while"}
}

// PlannedOverload is the overloaded workers a pool stays off for now.
type PlannedOverload struct {
	Pool    string
	Workers []string // "<name>: <why>"
	// Only is set when no other worker can run the pool now.
	Only bool
}

// overloadBlock is why pool gets no VM on worker while its Mac is overloaded, or "". A sealed pool's
// VMs are left to their runner, which drains and recycles them itself.
func (r *Reconciler) overloadBlock(pool Pool, worker string) string {
	if pool.Isolated() || pool.Machines() {
		return ""
	}
	o, ok := r.Options.HostLoads.Overloaded(worker)
	if !ok {
		return ""
	}
	return o.Reason
}
