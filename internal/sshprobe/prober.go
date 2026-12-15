// Package sshprobe proves that the control plane can `tailscale ssh` to a worker Mac. A worker asks
// for it (the Grove-Worker-Request header on its broker poll, spec S5: no new route) from `grove
// worker verify`, `grove setup` and `grove doctor --fix`; the control plane then runs
//
//	tailscale ssh <account>@<tailnet address> -o BatchMode=yes -o ForwardAgent=no -o ClearAllForwardings=yes true
//
// and tells the worker what happened. Nothing about the command comes from the request: the
// address is the one the worker's broker credential was bound to when its join was approved, the
// account is the worker's reported account after a strict check, and the command is always `true`.
//
// The output of ssh is classified, never relayed: a Tailscale "check" link (a person approves the
// connection) is dropped before anything is kept, logged or returned.
package sshprobe

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Statuses of a Result.
const (
	StatusOK        = "ok"         // exit 0
	StatusCheck     = "check"      // works once a person approves (the tailnet's "check" mode)
	StatusPolicy    = "policy"     // the tailnet policy doesn't let the control plane SSH as this account
	StatusNoAccount = "no-account" // the account is no local user on that Mac
	StatusOff       = "off"        // nothing serves SSH there (the SSH server is off, or an app build)
	StatusFailed    = "failed"     // anything else, or no answer in time
	StatusSelf      = "self"       // the worker is the control plane's own machine: nothing to prove
	// StatusUnavailable: the control plane can't run the test (no tailscale CLI here, no verified
	// tailnet address for that worker, an account it won't use). Not the worker's failure.
	StatusUnavailable = "unavailable"
	// StatusBusy: a test for this worker is running or ran moments ago and there is no answer to
	// hand back.
	StatusBusy = "busy"
)

// Defaults.
const (
	DefaultTimeout     = 15 * time.Second
	DefaultMinInterval = time.Minute
	// FailedRetryAfter lets a run that found something wrong be repeated sooner, since the repair
	// it leads to is what the second run is for.
	FailedRetryAfter = 15 * time.Second
	DefaultKeep      = time.Hour
	detailMax        = 200
	keepPerWorker    = 8
)

// Result is the answer to one request id. Done is false while the run is going. Fix is the one
// action that clears a failure; Detail is the first line of what ssh said (printable ASCII, at
// most 200 bytes, links removed), or a sentence of ours.
type Result struct {
	ID      string `json:"id"`
	Done    bool   `json:"done"`
	Status  string `json:"status,omitempty"`
	Account string `json:"account,omitempty"`
	Detail  string `json:"detail,omitempty"`
	Fix     string `json:"fix,omitempty"`
}

// Failed reports whether the result is a verdict that this worker can't be reached.
func (r Result) Failed() bool {
	switch r.Status {
	case StatusPolicy, StatusNoAccount, StatusOff, StatusFailed:
		return true
	}
	return false
}

// Runner executes the tailscale CLI. install.Runner has the same method, so install.ExecRunner
// fits; ExecRunner here is the one `grove serve` uses.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) (stdout, stderr string, err error)
}

// Prober runs the tests. The zero value is not usable; set Bin and Runner.
type Prober struct {
	// Bin finds the tailscale CLI (install.FindTailscale).
	Bin    func() (string, error)
	Runner Runner
	// Self reports whether the address is this machine's own (a worker on the control plane's Mac).
	// Nil treats only a loopback address as its own.
	Self func(netip.Addr) bool

	Timeout     time.Duration // per run (default 15s)
	MinInterval time.Duration // between runs of one worker (default 1m)
	Keep        time.Duration // how long a result is kept (default 1h)
	Now         func() time.Time

	mu      sync.Mutex
	workers map[string]*workerState
}

type workerState struct {
	runs     []*run
	inflight bool
	last     time.Time
	lastBad  bool
	lastDone *run // the last run with a verdict
}

type run struct {
	res  Result
	at   time.Time
	done chan struct{}
}

func (p *Prober) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Prober) timeout() time.Duration {
	if p.Timeout > 0 {
		return p.Timeout
	}
	return DefaultTimeout
}

func (p *Prober) minInterval() time.Duration {
	if p.MinInterval > 0 {
		return p.MinInterval
	}
	return DefaultMinInterval
}

func (p *Prober) keep() time.Duration {
	if p.Keep > 0 {
		return p.Keep
	}
	return DefaultKeep
}

var accountRe = regexp.MustCompile(`^[a-z_][a-z0-9_.-]{0,31}$`)

// ValidAccount reports whether name is an account grove will `tailscale ssh` as: a plain macOS
// short name, never root, never anything that could read as an ssh option.
func ValidAccount(name string) bool {
	return accountRe.MatchString(name) && name != "root"
}

var (
	tailnet4 = netip.MustParsePrefix("100.64.0.0/10")
	tailnet6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

// tailnetAddr parses s as a Tailscale address (the CGNAT range or the tailnet's ULA range).
func tailnetAddr(s string) (netip.Addr, bool) {
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Addr{}, false
	}
	a = a.Unmap()
	if a.Zone() != "" || !(tailnet4.Contains(a) || tailnet6.Contains(a)) {
		return netip.Addr{}, false
	}
	return a, true
}

// Request is what the broker poll calls. addr is the tailnet address of the worker's broker
// credential binding (never anything from the request) and account the worker's reported account.
// The first request with id starts a run in the background and answers Done=false; the same id
// later gets the progress or the final answer, and an answered id is never run again.
func (p *Prober) Request(worker, account, addr, id string) Result {
	r, start := p.begin(worker, account, addr, id)
	if start {
		go p.execute(r, worker, account, addr)
	}
	return p.snapshot(r)
}

// Run is Request that waits for the answer (or ctx).
func (p *Prober) Run(ctx context.Context, worker, account, addr, id string) Result {
	r, start := p.begin(worker, account, addr, id)
	if start {
		go p.execute(r, worker, account, addr)
	}
	select {
	case <-r.done:
	case <-ctx.Done():
	}
	return p.snapshot(r)
}

// Latest is the last answer that carries a verdict for worker, and when it was reached. It is
// memory only and gone after Keep.
func (p *Prober) Latest(worker string) (Result, time.Time, bool) {
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	ws := p.workers[worker]
	if ws == nil || ws.lastDone == nil || now.Sub(ws.lastDone.at) >= p.keep() {
		return Result{}, time.Time{}, false
	}
	return ws.lastDone.res, ws.lastDone.at, true
}

func (p *Prober) snapshot(r *run) Result {
	p.mu.Lock()
	defer p.mu.Unlock()
	return r.res
}

func (p *Prober) begin(worker, account, addr, id string) (*run, bool) {
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.workers == nil {
		p.workers = map[string]*workerState{}
	}
	for w, ws := range p.workers {
		kept := ws.runs[:0]
		for _, r := range ws.runs {
			if now.Sub(r.at) < p.keep() || !r.res.Done {
				kept = append(kept, r)
			}
		}
		ws.runs = kept
		if len(ws.runs) == 0 && !ws.inflight && now.Sub(ws.last) >= p.keep() {
			delete(p.workers, w)
		}
	}
	ws := p.workers[worker]
	if ws == nil {
		ws = &workerState{}
		p.workers[worker] = ws
	}
	for _, r := range ws.runs {
		if r.res.ID == id {
			return r, false
		}
	}
	r := &run{res: Result{ID: id}, at: now, done: make(chan struct{})}
	finish := func(status, detail string) {
		r.res.Done, r.res.Status, r.res.Detail = true, status, detail
		close(r.done)
	}
	if ValidAccount(account) {
		r.res.Account = account
	}
	a, tailnetOK := tailnetAddr(addr)
	self := false
	if tailnetOK {
		self = p.Self != nil && p.Self(a)
	} else if loop, err := netip.ParseAddr(addr); err == nil && loop.Unmap().IsLoopback() {
		self = true
	}
	switch {
	case self:
		finish(StatusSelf, "this Mac is the control plane's own machine; there is no tailnet connection to prove")
	case !ValidAccount(account):
		finish(StatusUnavailable, "this worker reports no account the control plane will ssh as")
	case !tailnetOK:
		finish(StatusUnavailable, "this worker's credential is not bound to a tailnet address, so the control plane has no verified address to ssh to; run `grove setup` on the Mac again")
	case p.Runner == nil || p.Bin == nil:
		finish(StatusUnavailable, "this control plane cannot run `tailscale ssh`")
	case ws.inflight:
		finish(StatusBusy, "a test for this worker is already running")
	case !ws.last.IsZero() && now.Sub(ws.last) < p.minInterval() && !(ws.lastBad && now.Sub(ws.last) >= FailedRetryAfter):
		if ws.lastDone != nil && now.Sub(ws.lastDone.at) < p.minInterval() {
			// A run just finished: that is the answer (setup right after verify must not read "no
			// test ran" as a failure). Nothing new runs.
			r.res = ws.lastDone.res
			r.res.ID = id
			close(r.done)
		} else {
			finish(StatusBusy, "a test for this worker ran less than "+p.minInterval().String()+" ago")
		}
	default:
		ws.inflight, ws.last = true, now
	}
	ws.runs = append(ws.runs, r)
	if len(ws.runs) > keepPerWorker {
		ws.runs = ws.runs[len(ws.runs)-keepPerWorker:]
	}
	if r.res.Done && r.res.Status != StatusBusy && ws.lastDone == nil {
		// A verdict that needs no run (self, unavailable) is still the latest known answer.
		ws.lastDone = r
	}
	return r, !r.res.Done
}

func (p *Prober) execute(r *run, worker, account, addr string) {
	bin, err := p.Bin()
	var status, detail string
	if err != nil {
		status, detail = StatusUnavailable, "the control plane has no tailscale CLI to ssh with"
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), p.timeout())
		out, timedOut, runErr := p.run(ctx, bin, account, addr)
		cancel()
		status, detail = Classify(out, runErr, timedOut, p.timeout())
	}
	res := Result{ID: r.res.ID, Done: true, Status: status, Account: account, Detail: detail}
	res.Fix = FixFor(res)
	slog.Info("ssh probe: the control plane tried `tailscale ssh` to a worker", "worker", worker, "status", status)
	p.mu.Lock()
	defer p.mu.Unlock()
	r.res = res
	r.at = p.now()
	if ws := p.workers[worker]; ws != nil {
		ws.inflight = false
		ws.lastBad = res.Failed()
		ws.lastDone = r
	}
	close(r.done)
}

// Args is the command line: fixed but for the target.
func Args(account, addr string) []string {
	return []string{"ssh", account + "@" + addr, "-o", "BatchMode=yes", "-o", "ForwardAgent=no", "-o", "ClearAllForwardings=yes", "true"}
}

func (p *Prober) run(ctx context.Context, bin, account, addr string) (out string, timedOut bool, err error) {
	stdout, stderr, err := p.Runner.Run(ctx, bin, Args(account, addr)...)
	return stdout + "\n" + stderr, errors.Is(ctx.Err(), context.DeadlineExceeded), err
}

const checkMarker = "requires an additional check"

var linkRe = regexp.MustCompile(`\S*(?:://|login\.tailscale\.com)\S*`)

// Classify says what `tailscale ssh`'s combined output, its error and whether it ran out of time
// mean. A link in the output (Tailscale's "check" approval URL) is never part of the answer.
func Classify(out string, err error, timedOut bool, limit time.Duration) (status, detail string) {
	lower := strings.ToLower(out)
	switch {
	case strings.Contains(lower, checkMarker):
		return StatusCheck, "the tailnet's SSH policy asks a person to approve each connection; ssh works once someone does"
	case err == nil:
		return StatusOK, "connected and ran a command"
	case strings.Contains(lower, "tailnet policy does not permit you to ssh as user"):
		return StatusPolicy, "the tailnet policy does not let the control plane SSH as this account"
	case strings.Contains(lower, "failed to look up local user"):
		return StatusNoAccount, "that account is not a local user on the Mac"
	case strings.Contains(lower, "connection refused"):
		return StatusOff, "nothing on the Mac accepts SSH on the tailnet (connection refused)"
	case timedOut:
		return StatusFailed, "no answer in " + limit.String()
	}
	line := firstLine(out)
	if line == "" {
		line = "ssh failed"
	}
	return StatusFailed, line
}

// FixFor is the one action that clears a failed result.
func FixFor(r Result) string {
	switch r.Status {
	case StatusPolicy:
		return `in https://login.tailscale.com/admin/acls add "` + r.Account + "\" to `users` in the `ssh` rule that lets the control plane reach this Mac"
	case StatusOff:
		return "sudo grove doctor --fix"
	case StatusNoAccount:
		return "run `grove setup` on this Mac again, as the account the worker runs as (\"" + r.Account + "\" is not a local account on it)"
	case StatusFailed:
		return "sudo grove doctor --fix"
	}
	return ""
}

// StripLinks removes every link (anything with "://", and Tailscale's login host) from s.
func StripLinks(s string) string { return linkRe.ReplaceAllString(s, "") }

// firstLine is the first line of s that has anything left after links and non-printable bytes go.
func firstLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		l = capDetail(StripLinks(l))
		if l != "" {
			return l
		}
	}
	return ""
}

// capDetail keeps the printable ASCII of s, at most 200 bytes: ssh's text is shown on another
// machine's terminal.
func capDetail(s string) string {
	var b strings.Builder
	for _, r := range s {
		if b.Len() >= detailMax {
			break
		}
		if r < 0x20 || r > 0x7e {
			r = ' '
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// ExecRunner is the real Runner. It runs name with its own SHLVL so the macOS app's CLI doesn't
// try to start its GUI, gives up on children that keep a pipe open after the kill, and stops the
// command the moment it prints Tailscale's check notice: the run then waits for a person, which
// is the answer, and nothing else.
type ExecRunner struct{}

func (ExecRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "SHLVL=1")
	cmd.WaitDelay = 2 * time.Second
	// One writer for both streams: the notice may come on either, and its order is kept.
	buf := &watchBuffer{marker: checkMarker, cancel: cancel}
	cmd.Stdout, cmd.Stderr = buf, buf
	err := cmd.Run()
	if err != nil && buf.seen() {
		// The notice means "waiting for approval", not a failure to report; Classify reads it.
		err = errors.New("waiting for approval")
	}
	if err != nil {
		err = errors.New("tailscale ssh: " + firstLine(err.Error()))
	}
	return "", buf.String(), err
}

// watchBuffer collects what is written and calls cancel when marker shows up in it.
type watchBuffer struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	marker string
	cancel context.CancelFunc
	hit    bool
}

func (w *watchBuffer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	if !w.hit && strings.Contains(strings.ToLower(w.buf.String()), w.marker) {
		w.hit = true
		w.cancel()
	}
	return len(p), nil
}

func (w *watchBuffer) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func (w *watchBuffer) seen() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.hit
}
