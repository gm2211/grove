package fleet

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// notJoinedUpgradeFix is the fix for a worker whose grove is too old to report a version (before
// 0.1.76): it can't be asked to update, so its operator upgrades it once by hand.
const notJoinedUpgradeFix = "brew upgrade gm2211/grove/grove && grove install --role worker"

// NotJoinedFix is the one line to run on a Mac whose VMs never join Nomad, given the grove
// version it reports: "" means too old to report one, which needs the upgrade by hand; a current
// grove repairs itself with grove doctor --fix.
func NotJoinedFix(groveVersion string) string {
	if groveVersion == "" {
		return notJoinedUpgradeFix
	}
	return "grove doctor --fix"
}

// NotJoinedWorker is one online worker whose running VMs have had no ready Nomad node for longer
// than NotJoinedAfter.
type NotJoinedWorker struct {
	Worker string
	VMs    []string
	// Since is when the oldest of the VMs started.
	Since time.Time
	// Reason is the last Nomad error the enrolment saw, when it knows one.
	Reason string
	// Grove is the worker's reported grove version; "" with VersionKnown means too old to report.
	Grove string
	// VersionKnown is false when the caller couldn't ask the control plane for versions.
	VersionKnown bool
	Fix          string
}

// NotJoinedByWorker groups the not-joined problems by worker, by name. online says whether a
// worker is online (nil: all are; an offline Mac is WorkerProblems' to report).
func NotJoinedByWorker(problems []Problem, online func(worker string) bool) []NotJoinedWorker {
	by := map[string]*NotJoinedWorker{}
	var names []string
	for _, p := range problems {
		if p.Kind != ProblemNotJoined || p.Worker == "" || (online != nil && !online(p.Worker)) {
			continue
		}
		w := by[p.Worker]
		if w == nil {
			w = &NotJoinedWorker{Worker: p.Worker}
			by[p.Worker] = w
			names = append(names, p.Worker)
		}
		w.VMs = append(w.VMs, p.VM)
		if w.Since.IsZero() || (!p.Since.IsZero() && p.Since.Before(w.Since)) {
			w.Since = p.Since
		}
		if w.Reason == "" {
			w.Reason = p.Reason
		}
		if p.Fix != "" {
			w.VersionKnown, w.Grove, w.Fix = true, p.Grove, p.Fix
		}
	}
	sort.Strings(names)
	out := make([]NotJoinedWorker, 0, len(names))
	for _, n := range names {
		w := by[n]
		sort.Strings(w.VMs)
		if !w.VersionKnown {
			w.Fix = notJoinedUpgradeFix + " (or grove doctor --fix if it already runs a current grove)"
		}
		out = append(out, *w)
	}
	return out
}

// Describe says it in one line: which Mac, how many VMs, for how long, why when known, which
// grove, and what to run.
func (w NotJoinedWorker) Describe(now time.Time) string {
	vms := w.VMs
	list := strings.Join(vms, ", ")
	if len(vms) > 3 {
		list = strings.Join(vms[:3], ", ") + fmt.Sprintf(", +%d more", len(vms)-3)
	}
	noun := "VMs"
	if len(vms) == 1 {
		noun = "VM"
	}
	s := fmt.Sprintf("%s: %d running %s (%s) with no ready Nomad node", w.Worker, len(vms), noun, list)
	if !w.Since.IsZero() {
		s += " for " + notJoinedFor(now.Sub(w.Since))
	}
	switch {
	case !w.VersionKnown:
		s += "; grove version unknown here"
	case w.Grove == "":
		s += "; grove too old to report its version"
	default:
		s += "; runs grove " + w.Grove
	}
	if w.Reason != "" {
		s += "; last Nomad error: " + w.Reason
	}
	return s + ". Fix, on that Mac as its worker user: " + w.Fix
}

func notJoinedFor(d time.Duration) string {
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d/time.Minute))
	}
	return offlineFor(d)
}

// NotJoinedProblemsByWorker keeps the not-joined problems of problems, keyed by worker, each with
// the last Nomad error reasons holds for its VM. It is what the control plane hands each worker's
// broker poll: VM names, times and error text, never a credential.
func NotJoinedProblemsByWorker(problems []Problem, reasons map[string]string) map[string][]Problem {
	out := map[string][]Problem{}
	for _, p := range problems {
		if p.Kind != ProblemNotJoined || p.Worker == "" {
			continue
		}
		if why := reasons[p.VM]; why != "" {
			p.Reason = why
		}
		out[p.Worker] = append(out[p.Worker], p)
	}
	return out
}
