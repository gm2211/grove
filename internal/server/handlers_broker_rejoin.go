package server

import (
	"regexp"
	"sync"
	"time"

	"github.com/gm2211/grove/internal/fleet"
)

// WorkerRequestHeader is the header a worker's broker sends on GET /broker/entries to ask the
// control plane for something about its own worker: `rejoin=<32 lowercase hex id>`, rebuild my
// VMs that never joined Nomad, and `probe=<id>`, run a test job on each of my VMs, or both
// separated by a comma (no spaces). Anything else is ignored whole. The request names no VM, no
// node and no version; the control plane picks them itself, from what it saw (spec S5: no new
// route).
const WorkerRequestHeader = "Grove-Worker-Request"

var workerRequestRe = regexp.MustCompile(`^(rejoin|probe)=([0-9a-f]{32})(?:,(rejoin|probe)=([0-9a-f]{32}))?$`)

// parseWorkerRequest reads WorkerRequestHeader's value: the rejoin and probe ids ("" for a kind it
// doesn't ask for). A malformed value, or one naming a kind twice, asks for nothing.
func parseWorkerRequest(v string) (rejoin, probe string) {
	m := workerRequestRe.FindStringSubmatch(v)
	if m == nil {
		return "", ""
	}
	set := func(kind, id string) bool {
		switch {
		case kind == "":
			return true
		case kind == "rejoin" && rejoin == "":
			rejoin = id
		case kind == "probe" && probe == "":
			probe = id
		default:
			return false
		}
		return true
	}
	if !set(m[1], m[2]) || !set(m[3], m[4]) {
		return "", ""
	}
	return rejoin, probe
}

// rejoinAnswerKeep is how many answered ids are kept per worker.
const rejoinAnswerKeep = 8

type rejoinAnswers struct {
	mu  sync.Mutex
	own map[string][]fleet.RejoinAnswer
}

func (a *rejoinAnswers) find(worker, id string) (fleet.RejoinAnswer, bool) {
	for _, ans := range a.own[worker] {
		if ans.ID == id {
			return ans, true
		}
	}
	return fleet.RejoinAnswer{}, false
}

// observeRejoinRequest handles WorkerRequestHeader for worker, whose bound broker credential made
// the poll. An id already answered gets its stored answer back and is never run again.
func (s *Server) observeRejoinRequest(id, worker string) *fleet.RejoinAnswer {
	if id == "" {
		return nil
	}
	a := s.rejoinAnswers
	a.mu.Lock()
	defer a.mu.Unlock()
	if prev, ok := a.find(worker, id); ok {
		return &prev
	}
	ans := fleet.RejoinAnswer{ID: id}
	var names []string
	for _, p := range s.notJoinedFor(worker) {
		names = append(names, p.VM)
	}
	switch {
	case s.opts.Rejoins == nil:
		ans.Note = "this control plane does not rebuild VMs on request"
	case len(names) == 0:
		ans.Note = "no VM of this worker is stuck outside Nomad"
	case !s.opts.Rejoins.Observe(worker, names, time.Now()):
		ans.Note = "a rebuild was already requested for this worker within the last " + fleet.RejoinMinInterval.String()
	default:
		ans.Accepted, ans.VMs = true, names
		s.log.Info("worker asked for its not-joined VMs to be rebuilt once idle", "worker", worker, "vms", names)
	}
	if a.own == nil {
		a.own = map[string][]fleet.RejoinAnswer{}
	}
	l := append(a.own[worker], ans)
	if len(l) > rejoinAnswerKeep {
		l = l[len(l)-rejoinAnswerKeep:]
	}
	a.own[worker] = l
	return &ans
}
