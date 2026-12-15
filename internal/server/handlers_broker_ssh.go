package server

import (
	"time"

	"github.com/gm2211/grove/internal/sshprobe"
)

// SSHProber is what tries `tailscale ssh` to a worker (*sshprobe.Prober). Request starts the run
// for the id on the first call and answers its progress or final result on later ones, and never
// reruns an answered id; Latest is the last verdict reached for a worker, with its time.
type SSHProber interface {
	Request(worker, account, addr, id string) sshprobe.Result
	Latest(worker string) (sshprobe.Result, time.Time, bool)
}

// observeSSHRequest handles WorkerRequestHeader's `ssh=<id>` for the worker whose bound broker
// credential p made the poll (the only kind that gets here: a GPU node or an unbound credential is
// answered before this). Everything the test uses comes from the control plane's own records, none
// from the request: the worker is named by the credential, the address is the one that credential
// was bound to when its join was approved (never a peer address of this request), and the account
// is what that worker's broker reported (sshprobe checks it again).
func (s *Server) observeSSHRequest(id string, p Principal) *sshprobe.Result {
	if id == "" {
		return nil
	}
	if s.opts.SSHProbe == nil {
		return &sshprobe.Result{ID: id, Done: true, Status: sshprobe.StatusUnavailable, Detail: "this control plane does not run `tailscale ssh` tests"}
	}
	addr := ""
	if s.opts.AccessStore != nil {
		if bind, ok := s.opts.AccessStore.Binding(p.ID); ok {
			addr = bind.IP
		}
	}
	account := ""
	if g := s.workerGroves.status(p.Name); g != nil {
		account = g.Account
	}
	res := s.opts.SSHProbe.Request(p.Name, account, addr, id)
	return &res
}

// WorkerSSH is the `tailscale ssh` line of a worker's GET /fleet entry: the latest verdict the
// control plane reached, never a link and never ssh's own text for anyone but an operator.
type WorkerSSH struct {
	Status    string    `json:"status"`
	Account   string    `json:"account,omitempty"`
	Detail    string    `json:"detail,omitempty"`
	Fix       string    `json:"fix,omitempty"`
	CheckedAt time.Time `json:"checkedAt"`
}

func (s *Server) workerSSH(worker string, operator bool) *WorkerSSH {
	if s.opts.SSHProbe == nil {
		return nil
	}
	res, at, ok := s.opts.SSHProbe.Latest(worker)
	if !ok {
		return nil
	}
	out := &WorkerSSH{Status: res.Status, Account: res.Account, Detail: res.Detail, Fix: res.Fix, CheckedAt: at.UTC()}
	if !operator {
		out.Detail = ""
	}
	return out
}
