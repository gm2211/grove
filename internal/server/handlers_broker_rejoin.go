package server

import (
	"net/http"
	"regexp"
	"sync"
	"time"

	"github.com/gm2211/grove/internal/fleet"
)

// WorkerRequestHeader is the header a worker's broker sends on GET /broker/entries to ask the
// control plane for something about its own worker: today `rejoin=<32 lowercase hex id>`, rebuild
// my VMs that never joined Nomad. Anything else is ignored. The request names no VM and no
// version; the control plane picks the VMs itself, from what it saw (spec S5: no new route).
const WorkerRequestHeader = "Grove-Worker-Request"

var workerRequestRe = regexp.MustCompile(`^rejoin=([0-9a-f]{32})$`)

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
func (s *Server) observeRejoinRequest(r *http.Request, worker string) *fleet.RejoinAnswer {
	m := workerRequestRe.FindStringSubmatch(r.Header.Get(WorkerRequestHeader))
	if m == nil {
		return nil
	}
	id := m[1]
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
