package install

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/gm2211/grove/internal/broker"
	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/nomadprobe"
)

// JoinWait holds the timeouts and test seams of RepairNomadJoin and the waits of `grove worker
// verify`. The zero value is the real thing.
type JoinWait struct {
	// ReportPath is not-joined.json; RequestPath the worker request file. "" means the usual.
	ReportPath  string
	RequestPath string
	// Version is this grove's version, for the error that names an old broker.
	Version string

	ReportTimeout    time.Duration // a report newer than the start (default 3m; the broker syncs every 30s)
	RelayTimeout     time.Duration // the broker's relay marker after a restart (default 30s)
	AnswerTimeout    time.Duration // the control plane's answer to the rebuild request (default 2m)
	JoinTimeout      time.Duration // every VM a ready Nomad node after the rebuild (default 10m)
	ProbeTimeout     time.Duration // the control plane's test job on every VM (default 11m: a new VM's first job pulls the runner image, nomadprobe.DefaultPullTimeout)
	SSHAnswerTimeout time.Duration // the control plane's first sign of life on a `tailscale ssh` test (default 45s)
	SSHTimeout       time.Duration // the whole test once it has started (default 3m)
	Poll             time.Duration // how often a file or URL is looked at (default 3s)
	Progress         time.Duration // how often progress is printed (default 30s)

	// SkipProbe leaves out the test job on each VM (`grove worker verify --no-test-job`).
	SkipProbe bool

	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) error

	// CheckBroker, RelayBase, Target and Dial replace the broker check, the broker's base URL
	// (http://<vmnet gateway>:3128), the control plane's Nomad address and the dial, for tests.
	CheckBroker func(ctx context.Context) CheckResult
	RelayBase   string
	Target      func(ctx context.Context) (string, error)
	Dial        func(ctx context.Context, addr string) error
}

func (w JoinWait) withDefaults(opts Options) JoinWait {
	if w.ReportPath == "" {
		w.ReportPath = NotJoinedPath(opts)
	}
	if w.RequestPath == "" {
		w.RequestPath = WorkerRequestPath(opts)
	}
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&w.ReportTimeout, 3*time.Minute)
	def(&w.RelayTimeout, 30*time.Second)
	def(&w.AnswerTimeout, 2*time.Minute)
	def(&w.JoinTimeout, 10*time.Minute)
	def(&w.ProbeTimeout, nomadprobe.DefaultPullTimeout+3*time.Minute)
	def(&w.SSHAnswerTimeout, 45*time.Second)
	def(&w.SSHTimeout, 3*time.Minute)
	def(&w.Poll, 3*time.Second)
	def(&w.Progress, 30*time.Second)
	if w.Now == nil {
		w.Now = time.Now
	}
	if w.Sleep == nil {
		w.Sleep = func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
	return w
}

// ReadReport reads not-joined.json (ok false when there is none or it is unreadable).
func (w JoinWait) ReadReport() (NotJoinedReport, bool) {
	data, err := os.ReadFile(w.ReportPath)
	if err != nil {
		return NotJoinedReport{}, false
	}
	var rep NotJoinedReport
	if err := json.Unmarshal(data, &rep); err != nil || rep.At.IsZero() {
		return NotJoinedReport{}, false
	}
	return rep, true
}

// WaitReport waits for a report written after since.
func (w JoinWait) WaitReport(ctx context.Context, since time.Time) (NotJoinedReport, error) {
	w = w.withDefaults(Options{})
	deadline := w.Now().Add(w.ReportTimeout)
	for {
		if rep, ok := w.ReadReport(); ok && rep.At.After(since) {
			return rep, nil
		}
		if !w.Now().Before(deadline) {
			return NotJoinedReport{}, fmt.Errorf("the broker on this Mac has not heard from the control plane in %s (no fresh %s): see ~/Library/Logs/grove/broker.err.log", w.ReportTimeout, w.ReportPath)
		}
		if err := w.Sleep(ctx, w.Poll); err != nil {
			return NotJoinedReport{}, err
		}
	}
}

// JoinState summarises a report: the VMs that are not ready Nomad nodes.
func JoinState(rep NotJoinedReport) (waiting []fleet.WorkerVM, stuck []string) {
	for _, v := range rep.VMs {
		if !v.NodeReady {
			waiting = append(waiting, v)
		}
	}
	for _, g := range fleet.NotJoinedByWorker(rep.Problems, nil) {
		stuck = append(stuck, g.VMs...)
	}
	sort.Strings(stuck)
	return waiting, stuck
}

// Joined reports whether the report shows every VM a ready Nomad node and none stuck. A report
// with no VMs at all (an older control plane, or none yet) is joined only when nothing is stuck
// and withVMs is false.
func Joined(rep NotJoinedReport, needVMs bool) bool {
	waiting, stuck := JoinState(rep)
	if len(waiting) > 0 || len(stuck) > 0 {
		return false
	}
	return !needVMs || len(rep.VMs) > 0
}

// DescribeWaiting is one line naming the VMs that aren't Nomad nodes yet and what Orchard says.
func DescribeWaiting(rep NotJoinedReport) string {
	waiting, stuck := JoinState(rep)
	seen := map[string]bool{}
	var parts []string
	for _, v := range waiting {
		seen[v.Name] = true
		s := v.Name + " (" + v.Status
		if v.StatusMessage != "" {
			s += ": " + v.StatusMessage
		}
		parts = append(parts, s+")")
	}
	for _, n := range stuck {
		if !seen[n] {
			parts = append(parts, n)
		}
	}
	return strings.Join(parts, ", ")
}

const macOSRelayNote = "a macOS VM is relayed through this Mac's broker only when the control plane runs a grove that does it, so update the control plane too"

// RepairNomadJoin makes this Mac's VMs join Nomad when they don't: the broker is up, answers as
// a Nomad relay, and this Mac can reach the control plane's Nomad at all; then, if VMs are still
// outside Nomad, it asks the control plane (through the broker's poll, spec S5) to rebuild them
// once and waits until every one is a ready node. One printed line per step. It returns an error
// naming what is wrong when it can't.
func RepairNomadJoin(ctx context.Context, r Runner, opts Options, out io.Writer, wait JoinWait) error {
	w := wait.withDefaults(opts)
	start := w.Now()

	fmt.Fprintln(out, "Nomad join: checking the credential broker")
	var res CheckResult
	if w.CheckBroker != nil {
		res = w.CheckBroker(ctx)
	} else {
		res = checkBroker(ctx, r, opts)
	}
	switch {
	case !res.OK && res.shapeOnly:
		// A LaunchAgent broker runs while this user is logged in, which is enough to relay the
		// VMs' Nomad now; the launch shape is `grove doctor`'s own finding, with its own fix. The
		// relay check and the fresh report below prove it is actually serving.
		fmt.Fprintf(out, "Nomad join: the broker %s (grove doctor lists that fix); going on with it\n", res.Detail)
	case !res.OK:
		return fmt.Errorf("the credential broker isn't running right: %s", res.Detail)
	}

	if err := w.checkRelay(ctx, r, out); err != nil {
		return err
	}

	fmt.Fprintln(out, "Nomad join: checking that this Mac can reach the control plane's Nomad")
	if err := w.checkReachable(ctx); err != nil {
		return err
	}

	fmt.Fprintln(out, "Nomad join: waiting for the control plane's report on this Mac's VMs")
	rep, err := w.WaitReport(ctx, start)
	if err != nil {
		return err
	}
	if Joined(rep, false) {
		fmt.Fprintln(out, "Nomad join: this Mac's VMs are Nomad nodes")
		return nil
	}
	if _, stuck := JoinState(rep); len(stuck) > 0 {
		id, err := NewWorkerRequestID()
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "Nomad join: asking the control plane to rebuild the VMs that never joined (%s)\n", strings.Join(stuck, ", "))
		if err := WriteWorkerRequest(w.RequestPath, WorkerRequest{ID: id, Rejoin: true}); err != nil {
			return fmt.Errorf("cannot write the rebuild request: %w", err)
		}
		ans, err := w.waitAnswer(ctx, id)
		if err != nil {
			return err
		}
		switch {
		case ans.Accepted:
			fmt.Fprintf(out, "Nomad join: the control plane will rebuild %s once idle\n", strings.Join(ans.VMs, ", "))
		default:
			fmt.Fprintf(out, "Nomad join: the control plane did not queue a rebuild: %s\n", ans.Note)
		}
	}
	return w.WaitJoined(ctx, out, w.Now(), w.JoinTimeout, false)
}

// WaitJoined waits until a report newer than since shows every VM a ready Nomad node (and, with
// needVMs, at least one VM). It prints progress and names the VMs on timeout.
func (w JoinWait) WaitJoined(ctx context.Context, out io.Writer, since time.Time, timeout time.Duration, needVMs bool) error {
	w = w.withDefaults(Options{})
	deadline := w.Now().Add(timeout)
	lastPrint := w.Now()
	var last NotJoinedReport
	for {
		if rep, ok := w.ReadReport(); ok && rep.At.After(since) {
			last = rep
			if Joined(rep, needVMs) {
				fmt.Fprintf(out, "Nomad join: %d VMs on this Mac are Nomad nodes\n", len(rep.VMs))
				return nil
			}
		}
		if !w.Now().Before(deadline) {
			why := DescribeWaiting(last)
			if why == "" {
				why = "no VM yet"
			}
			return fmt.Errorf("these VMs are still not Nomad nodes after %s: %s; %s. Check `grove doctor` on this Mac and the control plane's logs", timeout, why, macOSRelayNote)
		}
		if w.Now().Sub(lastPrint) >= w.Progress {
			lastPrint = w.Now()
			if why := DescribeWaiting(last); why != "" {
				fmt.Fprintf(out, "Nomad join: still waiting for %s\n", why)
			} else {
				fmt.Fprintln(out, "Nomad join: still waiting for a report from the control plane")
			}
		}
		if err := w.Sleep(ctx, w.Poll); err != nil {
			return err
		}
	}
}

func (w JoinWait) waitAnswer(ctx context.Context, id string) (*fleet.RejoinAnswer, error) {
	deadline := w.Now().Add(w.AnswerTimeout)
	for {
		if rep, ok := w.ReadReport(); ok && rep.Rejoin != nil && rep.Rejoin.ID == id {
			return rep.Rejoin, nil
		}
		if !w.Now().Before(deadline) {
			return nil, fmt.Errorf("the control plane did not answer the rebuild request in %s: its grove may be older than this one (update it), or the broker can't reach it", w.AnswerTimeout)
		}
		if err := w.Sleep(ctx, w.Poll); err != nil {
			return nil, err
		}
	}
}

// checkRelay asks the broker on the VM bridge whether it relays Nomad; an old or stuck one is
// restarted, once, and asked again.
func (w JoinWait) checkRelay(ctx context.Context, r Runner, out io.Writer) error {
	base := w.RelayBase
	if base == "" {
		gw, err := VMNetGateway(ctx, r)
		if err != nil {
			return err
		}
		if ok, _ := broker.HasLocalAddr(gw); !ok {
			fmt.Fprintln(out, "Nomad join: the VM bridge doesn't exist yet (no VM has started), so the broker's relay can't be probed")
			return nil
		}
		base = "http://" + netip.AddrPortFrom(gw, broker.Port).String()
	}
	fmt.Fprintln(out, "Nomad join: checking that the broker relays Nomad for VMs")
	if relayAnswers(ctx, base) {
		return nil
	}
	fmt.Fprintln(out, "Nomad join: the broker does not answer as a Nomad relay; restarting it")
	restartDaemon(ctx, r, brokerLabel)
	deadline := w.Now().Add(w.RelayTimeout)
	for {
		if err := w.Sleep(ctx, w.Poll); err != nil {
			return err
		}
		if relayAnswers(ctx, base) {
			return nil
		}
		if !w.Now().Before(deadline) {
			ver := w.Version
			if ver == "" {
				ver = "unknown"
			}
			return fmt.Errorf("the broker on %s still doesn't answer GET /nomad-relay after a restart: this Mac runs grove %s, which may be older than the relay (1); update it with `brew upgrade gm2211/grove/grove`", base, ver)
		}
	}
}

func relayAnswers(ctx context.Context, base string) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/nomad-relay", nil)
	if err != nil {
		return false
	}
	resp, err := (&http.Client{Transport: &http.Transport{Proxy: nil}}).Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
	return resp.StatusCode == http.StatusOK && strings.TrimSpace(string(b)) == broker.NomadRelayMarker
}

// checkReachable dials the control plane's Nomad RPC address the way the broker's relay does.
func (w JoinWait) checkReachable(ctx context.Context) error {
	target := w.Target
	if target == nil {
		nomadURL, serverURL := "", ""
		if cfg, _, err := config.Load(); err == nil {
			nomadURL, serverURL = cfg.Nomad.URL, cfg.Server.URL
		}
		target = NomadRelayTarget(nomadURL, serverURL, net.DefaultResolver.LookupIP)
	}
	addr, err := target(ctx)
	if err != nil {
		return fmt.Errorf("cannot work out the control plane's Nomad address: %w", err)
	}
	dial := w.Dial
	if dial == nil {
		dial = func(ctx context.Context, addr string) error {
			d := net.Dialer{Timeout: 5 * time.Second}
			c, err := d.DialContext(ctx, "tcp", addr)
			if err != nil {
				return err
			}
			return c.Close()
		}
	}
	if err := dial(ctx, addr); err != nil {
		return fmt.Errorf("this Mac itself can't reach the control plane's Nomad at %s (%v), so the broker's relay can't help: fix the network or Tailscale between this Mac and the control plane", addr, err)
	}
	return nil
}

// NoVMsAfter is how long VerifyWorkerNomad waits for a worker with no VMs before it warns and
// gives up waiting: a Mac no pool selects has none, and that is not a failure.
const NoVMsAfter = 5 * time.Minute

// VerifyWorkerNomad waits, up to timeout, until every VM of this Mac is a ready Nomad node: it
// waits for a fresh report, prints Orchard's status for VMs still coming up, repairs once
// (RepairNomadJoin) when VMs sit outside Nomad, and fails naming the VMs on timeout. A Mac that
// still has no VM after NoVMsAfter gets a warning and a nil error.
func VerifyWorkerNomad(ctx context.Context, r Runner, opts Options, out io.Writer, timeout time.Duration, wait JoinWait) error {
	w := wait.withDefaults(opts)
	start := w.Now()
	deadline := start.Add(timeout)
	fmt.Fprintln(out, "Verifying that this Mac's VMs are Nomad nodes")
	if _, err := w.WaitReport(ctx, start); err != nil {
		return err
	}
	repaired := false
	lastPrint := time.Time{}
	var last NotJoinedReport
	since := start
	for {
		if rep, ok := w.ReadReport(); ok && rep.At.After(since) {
			last = rep
			if Joined(rep, true) {
				fmt.Fprintf(out, "%d VMs on this Mac are Nomad nodes\n", len(rep.VMs))
				return w.verifyJobs(ctx, r, opts, out, wait)
			}
			if _, stuck := JoinState(rep); len(stuck) > 0 && !repaired {
				repaired = true
				fmt.Fprintf(out, "VMs that never joined Nomad: %s; repairing\n", strings.Join(stuck, ", "))
				if err := RepairNomadJoin(ctx, r, opts, out, wait); err != nil {
					return err
				}
				since = w.Now()
				continue
			}
		}
		now := w.Now()
		if len(last.VMs) == 0 && now.Sub(start) >= NoVMsAfter {
			fmt.Fprintln(out, "warning: this Mac has no VMs after 5 minutes (no pool selects it, or none has been created yet); nothing to verify")
			return nil
		}
		if !now.Before(deadline) {
			why := DescribeWaiting(last)
			if why == "" {
				why = "no VM reported"
			}
			return fmt.Errorf("this Mac's VMs are still not all Nomad nodes after %s: %s; %s. Run `grove doctor --fix` on this Mac", timeout, why, macOSRelayNote)
		}
		if now.Sub(lastPrint) >= w.Progress {
			lastPrint = now
			if why := DescribeWaiting(last); why != "" {
				fmt.Fprintf(out, "waiting for %s\n", why)
			} else {
				fmt.Fprintln(out, "waiting for this Mac's VMs")
			}
		}
		if err := w.Sleep(ctx, w.Poll); err != nil {
			return err
		}
	}
}

// verifyJobs runs the control plane's test job on every VM and, when one fails, repairs once
// (RepairNomadJoin) and runs it again; the error names what still fails.
func (w JoinWait) verifyJobs(ctx context.Context, r Runner, opts Options, out io.Writer, wait JoinWait) error {
	if w.SkipProbe {
		return nil
	}
	err := RunNomadProbe(ctx, opts, out, wait)
	if err == nil || ctx.Err() != nil {
		return err
	}
	fmt.Fprintf(out, "Test job: %v; repairing once\n", err)
	if rerr := RepairNomadJoin(ctx, r, opts, out, wait); rerr != nil {
		return fmt.Errorf("%w; the repair then failed: %v", err, rerr)
	}
	if err2 := RunNomadProbe(ctx, opts, out, wait); err2 != nil {
		return fmt.Errorf("after a repair: %w", err2)
	}
	return nil
}

// RunNomadProbe asks the control plane (through the broker's poll, spec S5) to run its test job on
// each of this Mac's VMs, and waits for the answer. It prints one line per VM and returns an error
// naming the VMs where it failed. The control plane picks the VMs and nodes itself.
func RunNomadProbe(ctx context.Context, opts Options, out io.Writer, wait JoinWait) error {
	w := wait.withDefaults(opts)
	id, err := NewWorkerRequestID()
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "Test job: asking the control plane to run one on each of this Mac's VMs")
	if err := WriteWorkerRequest(w.RequestPath, WorkerRequest{ID: id, Probe: true}); err != nil {
		return fmt.Errorf("cannot write the test job request: %w", err)
	}
	deadline := w.Now().Add(w.ProbeTimeout)
	for {
		if rep, ok := w.ReadReport(); ok && rep.Probe != nil && rep.Probe.ID == id && rep.Probe.Done {
			return printProbe(out, *rep.Probe)
		}
		if !w.Now().Before(deadline) {
			_ = RemoveWorkerRequest(w.RequestPath)
			return fmt.Errorf("the control plane did not finish the test jobs in %s: its grove may be older than this one (update it), or a VM is slow to run its job", w.ProbeTimeout)
		}
		if err := w.Sleep(ctx, w.Poll); err != nil {
			return err
		}
	}
}

func printProbe(out io.Writer, res nomadprobe.Result) error {
	if len(res.VMs) == 0 {
		if res.Refused {
			return fmt.Errorf("the control plane ran no test job: %s", res.Note)
		}
		fmt.Fprintf(out, "Test job: nothing to test: %s\n", res.Note)
		return nil
	}
	var failed []string
	for _, v := range res.VMs {
		mark := "✓"
		if v.Status != nomadprobe.StatusOK {
			mark = "✗"
			failed = append(failed, v.VM+" ("+v.Status+": "+v.Detail+")")
		}
		pool := v.Pool
		if pool == "" {
			pool = "-"
		}
		line := fmt.Sprintf("%s %s %s", mark, v.VM, pool)
		if v.Detail != "" {
			line += ": " + v.Detail
		}
		fmt.Fprintln(out, line)
	}
	if len(failed) > 0 {
		return fmt.Errorf("the test job failed on %s", strings.Join(failed, ", "))
	}
	return nil
}
