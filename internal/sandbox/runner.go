package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gm2211/grove/internal/artifacts"
	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/joboutput"
	"github.com/gm2211/grove/internal/orchard"
	"github.com/gm2211/grove/internal/snooze"
)

// ExitCanceled is what Run returns when its context ends (Nomad stopping the job): 128+SIGTERM.
const ExitCanceled = 143

// drainingMarker is the file a sealed Linux VM's shutdown script creates (internal/fleet) to stop
// new jobs landing in it (fleet.SealedDrainingMarkerMacOS in a macOS VM); drainingExit is how the
// create command reports it, and exitDraining is how job.run hands that back to Run, which then
// picks another VM. Run never returns exitDraining.
const (
	drainingMarker = fleet.SealedDrainingMarker
	drainingExit   = 75
	exitDraining   = -75
	// exitEvicted is how job.run hands back that the job's Mac was snoozed with --now and the job
	// was stopped to run elsewhere. Run never returns it.
	exitEvicted = -76
)

// Defaults for Runner's tunables.
const (
	defaultPollInterval  = 15 * time.Second
	defaultMissedPolls   = 4
	defaultSlotWait      = 5 * time.Second
	defaultNoVMTimeout   = 30 * time.Minute
	defaultStopGrace     = 10 * time.Second
	defaultArtifactLimit = 2 << 30 // 2 GiB per job

	defaultTimeoutSlack = time.Minute
	// createTimeout bounds container setup and transfer of the checkout bundle.
	createTimeout = 30 * time.Minute
	// commandTimeout bounds the short commands (docker inspect, start, rm and their macOS
	// counterparts).
	commandTimeout = time.Minute
	// vmWait is how long an exec waits for the VM's agent to come up.
	vmWait = 30 * time.Second
)

// Runner drives jobs in a pool's sealed VMs from the control plane. See the package comment.
type Runner struct {
	Orchard orchard.Client
	// Uploader receives a build job's artifacts. Nil skips collecting them.
	Uploader artifacts.Uploader
	Slots    Slots
	// Only Grove's control messages go to Stderr. Job output is disabled.
	Stdout io.Writer
	Stderr io.Writer
	// WorkDir is where checkouts are made before being pushed in; "" uses the system default.
	WorkDir string
	// Git is the git binary for checkouts; "" finds one.
	Git string

	// ReadinessTimeout bounds waiting for the asynchronous guest startup policy.
	ReadinessTimeout      time.Duration
	ReadinessPollInterval time.Duration
	// PollInterval bounds how often the runner checks for a live workload.
	PollInterval time.Duration
	MissedPolls  int
	// SlotWait is how often Runner looks again for a free slot; NoVMTimeout is how long it waits
	// when the pool has no sealed VM running at all.
	SlotWait    time.Duration
	NoVMTimeout time.Duration
	// StopGrace is how long stopping the job (`docker stop`, or TERM to a macOS job's process
	// group) lets it shut down before killing it.
	StopGrace time.Duration
	// TimeoutSlack is how long past the job's own timeout Runner waits before stopping the job
	// itself. A container's timeout(1) normally fires first; a macOS guest has none.
	TimeoutSlack time.Duration
	// ArtifactLimit caps the bytes of artifacts collected from one job.
	ArtifactLimit int64
	// Queue orders the jobs waiting for a slot; a zero Queue lets them race for one.
	Queue Queue
	// AttemptsDir is where the job's attempt record goes (see dispatch.AttemptRecord); "" keeps
	// none.
	AttemptsDir string
	// PausesPath is the snooze store (pauses.json) of the control plane. A job whose Mac is
	// snoozed with --now is stopped and rerun elsewhere, and a pool whose machines are all
	// snoozed waits for them instead of timing out. "" ignores snoozes.
	PausesPath string

	stderrMu sync.Mutex
	// lastSaid is the last message say printed, which names why an attempt was lost.
	lastSaid string
}

func (r *Runner) defaults() {
	if r.Stdout == nil {
		r.Stdout = os.Stdout
	}
	if r.Stderr == nil {
		r.Stderr = os.Stderr
	}
	if r.Git == "" {
		r.Git = gitBinary()
	}
	if r.ReadinessTimeout <= 0 {
		r.ReadinessTimeout = 2 * time.Minute
	}
	if r.ReadinessPollInterval <= 0 {
		r.ReadinessPollInterval = time.Second
	}
	if r.PollInterval <= 0 {
		r.PollInterval = defaultPollInterval
	}
	if r.MissedPolls <= 0 {
		r.MissedPolls = defaultMissedPolls
	}
	if r.SlotWait <= 0 {
		r.SlotWait = defaultSlotWait
	}
	if r.NoVMTimeout <= 0 {
		r.NoVMTimeout = defaultNoVMTimeout
	}
	if r.StopGrace <= 0 {
		r.StopGrace = defaultStopGrace
	}
	if r.TimeoutSlack <= 0 {
		r.TimeoutSlack = defaultTimeoutSlack
	}
	if r.ArtifactLimit <= 0 {
		r.ArtifactLimit = defaultArtifactLimit
	}
}

// stderr serializes writes from the log follower and from say.
func (r *Runner) stderr() io.Writer { return lockedWriter{mu: &r.stderrMu, w: r.Stderr} }

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func (r *Runner) say(format string, args ...any) {
	// Remote errors can contain guest bytes, paths and credentials. Keep only
	// the control-plane template and non-error arguments.
	for i, arg := range args {
		if _, ok := arg.(error); ok {
			args[i] = "operation failed"
		}
	}
	msg := fmt.Sprintf(format, args...)
	r.stderrMu.Lock()
	r.lastSaid = msg
	r.stderrMu.Unlock()
	fmt.Fprintf(r.stderr(), "grove: %s\n", msg)
}

func (r *Runner) lastMessage() string {
	r.stderrMu.Lock()
	defer r.stderrMu.Unlock()
	return r.lastSaid
}

// Run runs req in a sealed VM of req.Pool and returns the exit code the job's Nomad task should
// exit with: the job's own, or ExitTimedOut, ExitLost, ExitSetup or ExitCanceled.
func (r *Runner) Run(ctx context.Context, req Request) int {
	r.defaults()
	if err := req.validate(); err != nil {
		r.say("refusing the job: %v", err)
		return ExitSetup
	}

	checkout := ""
	if req.Repo != "" && req.Kind != KindShell {
		dir, err := os.MkdirTemp(r.WorkDir, "grove-sandbox-")
		if err != nil {
			r.say("could not make a directory for the checkout: %v", err)
			return ExitSetup
		}
		defer os.RemoveAll(dir)
		checkout = filepath.Join(dir, "work")
		if code := Clone(ctx, r.Git, req.Repo, req.Ref, cloneToken(req), checkout, io.Discard); code != 0 {
			if ctx.Err() != nil {
				return ExitCanceled
			}
			return code
		}
	}

	// VMs found shutting down, and VMs the job was lost in, by name and UID: the reconciler
	// recreates a VM under the same name, and that new VM is fine to use.
	skip := map[string]bool{}
	// Machines the job was lost on: a rerun goes to another one when the pool has one.
	lostOn := map[string]bool{}
	rec := attemptLog{dir: r.AttemptsDir, record: dispatch.AttemptRecord{JobID: req.JobID}}
	joined := time.Now()
	for {
		slot, vm, code := r.acquire(ctx, req, joined, skip, lostOn)
		if slot == nil {
			return code
		}
		j := r.newJob(req, slot.VM)
		j.machine = machine(vm)
		j.uid = vm.UID
		claimed, err := r.Slots.claim(vm.UID)
		if err != nil {
			r.say("could not durably claim VM %s: %v", vm.Name, err)
			deleteVM(j)
			slot.Release()
			return ExitSetup
		}
		if !claimed {
			r.say("%s was already consumed by an earlier runner; discarding it", vm.Name)
			deleteVM(j)
			slot.Release()
			skip[vm.Name+"/"+vm.UID] = true
			continue
		}
		at := rec.start(vm)
		code = j.run(ctx, checkout)
		slot.Release()
		if code == exitEvicted {
			// Not a loss: no lostOn, no quarantine, no MaxAttempts. The Mac is paused, so the
			// next acquire passes it over and the job goes to another machine.
			rec.finish(at, code, j.started, j.endMessage, false)
			r.say("%s was snoozed; moving the job to another VM", j.machine)
			skip[vm.Name+"/"+vm.UID] = true
			continue
		}
		if code == exitDraining {
			rec.drop(at)
			r.say("%s is shutting down; picking another VM", slot.VM)
			skip[vm.Name+"/"+vm.UID] = true
			continue
		}
		rec.finish(at, code, j.started, j.endMessage, ctx.Err() != nil)
		if code != ExitLost || ctx.Err() != nil {
			return code
		}

		skip[vm.Name+"/"+vm.UID] = true
		if j.started {
			lostOn[machine(vm)] = true
		}
		if len(lostOn) >= dispatch.QuarantineMachines {
			reason := fmt.Sprintf("lost on %d different machines (%s): grove stopped running it so it can't take down another",
				len(lostOn), strings.Join(slices.Sorted(maps.Keys(lostOn)), ", "))
			r.say("quarantined the job: %s", reason)
			rec.quarantine(reason)
			return ExitLost
		}
		if !req.RetryLost {
			return code
		}
		if n := rec.count(); n >= dispatch.MaxAttempts {
			r.say("lost the job %d times; giving up", n)
			return code
		}
		r.say("rerunning the job in another VM (attempt %d of %d)", rec.count()+1, dispatch.MaxAttempts)
	}
}

// machine names the Mac a VM runs on: Orchard's worker, else the one its fleet name carries.
func machine(vm orchard.VM) string {
	if vm.Worker != "" {
		return vm.Worker
	}
	if _, worker, _, ok := fleet.ParseVMName(vm.Name); ok {
		return worker
	}
	return vm.Name
}

// acquire waits for a free slot in one of the pool's sealed, running VMs, in queue order: the job
// joined the queue at joined. A VM that fails the full isolation policy never gets a
// sealed pool's job, even while fleet.yaml says the pool is isolated and the reconciler hasn't yet
// replaced it, and neither does a VM in skip, or one on a machine whose scheduling is paused. A
// machine in avoid (one the job was lost on) is passed over while the pool has VMs on another.
func (r *Runner) acquire(ctx context.Context, req Request, joined time.Time, skip, avoid map[string]bool) (slot *Slot, vm orchard.VM, code int) {
	pool := req.Pool
	ticket, err := r.join(req, joined)
	if err != nil {
		r.say("could not join the queue for a VM: %v", err)
		return nil, orchard.VM{}, ExitSetup
	}
	defer ticket.Leave()

	start := time.Now()
	said := ""
	var holdUntil time.Time // end of the latest snooze the pool is waiting out
	for {
		var candidates, preferred []string
		byName := map[string]orchard.VM{}
		vms, err := r.Orchard.ListVMs(ctx)
		paused := r.pausedMachines(ctx)
		msg := ""
		if err != nil {
			msg = fmt.Sprintf("could not list VMs (%v); retrying", err)
		} else {
			for _, vm := range vms {
				if p, _, _, ok := fleet.ParseVMName(vm.Name); ok && p == pool && vm.Status == "running" && vm.UID != "" && fleet.IsolatedVM(vm) &&
					!skip[vm.Name+"/"+vm.UID] && !paused[machine(vm)] {
					candidates = append(candidates, vm.Name)
					byName[vm.Name] = vm
					if !avoid[machine(vm)] {
						preferred = append(preferred, vm.Name)
					}
				}
			}
			// Another machine is preferred only while one of its VMs has a slot free: a rerun
			// doesn't wait on busy machines while one it was lost on could take it.
			if len(preferred) > 0 && len(preferred) < len(candidates) {
				if free, ferr := r.Slots.Free(preferred); ferr == nil && free > 0 {
					candidates = preferred
				}
			}
			slot, serr := r.take(ticket, candidates)
			if serr != nil {
				r.say("could not take a VM slot: %v", serr)
				return nil, orchard.VM{}, ExitSetup
			}
			if slot != nil {
				return slot, byName[slot.VM], 0
			}
			until := r.snoozedUntil(paused)
			switch {
			case len(candidates) == 0 && !until.IsZero():
				msg = fmt.Sprintf("pool %s: all machines snoozed until %s; waiting", pool, until.Local().Format("15:04"))
				if until.After(holdUntil) {
					holdUntil = until
				}
			case len(candidates) == 0:
				msg = fmt.Sprintf("no sealed VM of pool %s is running yet; waiting", pool)
			default:
				msg = fmt.Sprintf("all %d sealed VMs of pool %s are busy; waiting for a free slot", len(candidates), pool)
			}
		}
		if msg != said {
			r.say("%s", msg)
			said = msg
		}
		waitFrom := start
		if holdUntil.After(waitFrom) {
			waitFrom = holdUntil // a snooze is not a failure: the timeout starts when it ends
		}
		if len(candidates) == 0 && time.Since(waitFrom) > r.NoVMTimeout {
			r.say("no sealed VM of pool %s came up within %s", pool, r.NoVMTimeout)
			return nil, orchard.VM{}, ExitLost
		}
		select {
		case <-ctx.Done():
			r.say("canceled while waiting for a sealed VM")
			return nil, orchard.VM{}, ExitCanceled
		case <-time.After(r.SlotWait):
		}
	}
}

// join takes the job's ticket in its pool's queue; without a queue directory there is none.
func (r *Runner) join(req Request, joined time.Time) (*Ticket, error) {
	if r.Queue.Dir == "" {
		return nil, nil
	}
	return r.Queue.Join(req.Pool, req.AllocID, joined)
}

// take takes a free slot among vms, but only once fewer jobs are waiting ahead of this one than
// there are free slots: a job never overtakes one that joined the queue before it.
func (r *Runner) take(ticket *Ticket, vms []string) (*Slot, error) {
	if len(vms) == 0 {
		return nil, nil
	}
	if ticket != nil {
		ahead, err := ticket.Ahead()
		if err != nil {
			return nil, err
		}
		if ahead > 0 {
			free, err := r.Slots.Free(vms)
			if err != nil {
				return nil, err
			}
			if ahead >= free {
				return nil, nil
			}
		}
	}
	return r.Slots.TryAcquire(vms)
}

// pausedMachines lists the machines whose scheduling is paused (an operator's `grove worker
// pause`, or grove stopping work on a machine that keeps losing jobs). A failed lookup pauses
// nothing.
func (r *Runner) pausedMachines(ctx context.Context) map[string]bool {
	workers, err := r.Orchard.ListWorkers(ctx)
	if err != nil {
		return nil
	}
	paused := map[string]bool{}
	for _, w := range workers {
		if w.SchedulingPaused {
			paused[w.Name] = true
		}
	}
	return paused
}

// snoozedUntil is the end of the latest snooze among the paused machines, or the zero time when
// none of them is snoozed. The runner doesn't know which machines belong to the pool, so any
// snoozed machine counts; it is only consulted when the pool has no VM to use at all.
func (r *Runner) snoozedUntil(paused map[string]bool) time.Time {
	st := r.snoozes()
	now := time.Now()
	var latest time.Time
	for w, e := range st.List() {
		if paused[w] && e.Active(now) && e.Snooze.Until.After(latest) {
			latest = e.Snooze.Until
		}
	}
	return latest
}

// snoozes reads the snooze store afresh; an unreadable one counts as empty.
func (r *Runner) snoozes() *snooze.Store {
	if r.PausesPath == "" {
		return nil
	}
	st, err := snooze.Load(r.PausesPath)
	if err != nil {
		return nil
	}
	return st
}

// evictedNow reports whether the job's Mac is snoozed in "now" mode, so the job should move.
func (j *job) evictedNow() bool {
	if j.machine == "" || !j.req.RetryLost {
		return false // agent jobs are left running
	}
	e := j.r.snoozes().Get(j.machine)
	return e.Active(time.Now()) && e.Snooze.Mode == snooze.ModeNow
}

// job is one run of a Request in a chosen VM.
type job struct {
	r *Runner
	// machine is the Mac the VM runs on.
	machine string
	req     Request
	vm      string
	uid     string
	name    string
	// b runs the job's steps in the VM: docker in a Linux VM, plain processes in a macOS one.
	b backend

	logs jobLogs
	// started is set once the job's script was started in the VM.
	started bool
	// endMessage is the last thing grove said about the attempt before cleaning up after it.
	endMessage string
}

func (r *Runner) newJob(req Request, vm string) *job {
	j := &job{r: r, req: req, vm: vm, name: req.containerName()}
	if req.OS == OSDarwin {
		j.b = macBackend{}
	} else {
		j.b = dockerBackend{}
	}
	return j
}

// errLost marks a failure to talk to the VM at all, as opposed to a command that ran and failed.
var errLost = errors.New("lost contact with the VM")

// checkIdentity refuses to touch a replacement VM or a VM whose isolation changed.
// Orchard also enforces the pinned UID when it dispatches exec or commits a delete.
func (j *job) checkIdentity(ctx context.Context) error {
	vm, err := j.r.Orchard.GetVM(ctx, j.vm)
	if err != nil || vm == nil || j.uid == "" || vm.UID != j.uid || !fleet.IsolatedVM(*vm) {
		return fmt.Errorf("%w: VM identity or isolation could not be verified", errLost)
	}
	return nil
}

// exec runs one shell command line in the VM. It returns the command's exit code, or an error
// wrapping errLost when the exchange itself failed.
func (j *job) exec(ctx context.Context, timeout time.Duration, cmd string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	if err := j.checkIdentity(ctx); err != nil {
		return 0, err
	}
	session, err := j.r.Orchard.Exec(ctx, j.vm, []string{cmd}, orchard.ExecOptions{ExpectedUID: j.uid, Stdin: stdin, Stderr: stderr, Wait: vmWait})
	if err != nil {
		return 0, fmt.Errorf("%w: %v", errLost, err)
	}
	defer session.Close()
	if _, err := io.Copy(stdout, session.Output()); err != nil {
		// Closing the session unblocks its reader, which would otherwise wait on output no one
		// reads any more.
		session.Close()
		return 0, fmt.Errorf("%w: %v", errLost, err)
	}
	code, err := session.Wait(ctx)
	if err != nil {
		return code, fmt.Errorf("%w: %v", errLost, err)
	}
	return code, nil
}

func (j *job) run(ctx context.Context, checkout string) int {
	// A step that failed because Nomad is stopping the job reports that, not the failure.
	failed := func(code int) int {
		if ctx.Err() != nil {
			return ExitCanceled
		}
		return code
	}
	if code := j.readiness(ctx); code != 0 {
		deleteVM(j)
		return failed(code)
	}
	code := j.b.create(ctx, j)
	// A VM that refused the job because it is shutting down was left untouched.
	if code != exitDraining {
		defer j.b.remove(j)
	}
	// Runs before the clean-up above: what grove last said then is why the attempt ended.
	defer func() { j.endMessage = j.r.lastMessage() }()
	if code != 0 {
		return failed(code)
	}
	j.r.say("running in sealed VM %s (pool %s)", j.vm, j.req.Pool)
	if code := j.push(ctx, checkout); code != 0 {
		return failed(code)
	}
	if code := j.start(ctx); code != 0 {
		return failed(code)
	}
	j.started = true
	code = j.supervise(ctx)
	if joboutput.Allowed() && code != ExitLost && ctx.Err() == nil && j.req.Kind == KindBuild {
		j.collectArtifacts()
	}
	return code
}

// push copies the checkout and the job's files into the job's place in the VM.
func (j *job) push(ctx context.Context, checkout string) int {
	env, dropped := envScript(j.req.Env)
	if len(dropped) > 0 {
		j.r.say("%s served only the checkout and are not passed into the sealed VM", strings.Join(dropped, " and "))
	}
	files := map[string]string{
		"run.sh":    runScriptAt(j.b.paths(), j.req.timeout(), j.req.Ref, checkout != ""),
		"script.sh": j.req.Script,
		"env.sh":    env,
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	bundled := make(chan error, 1)
	go func() {
		err := writeBundle(pw, checkout, files)
		if err != nil && !errors.Is(err, io.ErrClosedPipe) {
			// The VM is waiting for the rest of the input; end the exchange instead.
			cancel()
		}
		pw.CloseWithError(err)
		bundled <- err
	}()

	step := j.b.push(j)
	code, err := j.exec(ctx, createTimeout, step.cmd, pr, nil, nil)
	pr.Close() // a writer the VM stopped reading from gets io.ErrClosedPipe
	if bundleErr := <-bundled; bundleErr != nil && !errors.Is(bundleErr, io.ErrClosedPipe) {
		j.r.say("could not pack the job's files: %v", bundleErr)
		return ExitSetup
	}
	if err != nil {
		j.r.say("could not copy the job's files into %s: %v", j.vm, err)
		return ExitLost
	}
	if code != 0 {
		j.r.say("could not copy the job's files into %s (%s exited %d): %s", j.b.place(), step.tool, code, "diagnostic output withheld")
		return ExitSetup
	}
	return 0
}

func (j *job) start(ctx context.Context) int {
	step := j.b.start(j)
	code, err := j.exec(ctx, commandTimeout, step.cmd, nil, nil, nil)
	if err != nil {
		j.r.say("could not start the job in %s: %v", j.vm, err)
		return ExitLost
	}
	if code != 0 {
		j.r.say("could not start the job (%s exited %d): %s", step.tool, code, "diagnostic output withheld")
		return ExitSetup
	}
	return 0
}

// supervise polls the job until it exits and enforces timeout and cancellation.
// Output is disabled. No log follower or stream is started under this policy.
func (j *job) supervise(ctx context.Context) int {
	var poke chan struct{}
	finish := func() {}
	stopFollow := func() {}
	if joboutput.Allowed() {
		j.logs = j.b.newLogs(j)
		poke = make(chan struct{}, 1)
		followCtx, cancel := context.WithCancel(context.Background())
		followDone := make(chan struct{})
		go j.follow(followCtx, poke, followDone)
		stopFollow = func() { cancel(); <-followDone }
		finish = func() { stopFollow(); j.catchUp() }
	}

	ticker := time.NewTicker(j.r.PollInterval)
	defer ticker.Stop()
	deadline := time.NewTimer(j.req.timeout() + j.r.TimeoutSlack)
	defer deadline.Stop()

	missed := 0
	timedOut := false
	for {
		select {
		case <-ctx.Done():
			j.r.say("stopping the job")
			code := j.stop(j.r.StopGrace)
			finish()
			if code < 0 {
				return ExitCanceled
			}
			return code
		case <-deadline.C:
			j.r.say("the job ran past its %s timeout; stopping it", j.req.timeout())
			timedOut = true
			j.stop(defaultStopGrace)
		case <-ticker.C:
		case <-poke:
		}

		if j.evictedNow() {
			j.r.say("%s was snoozed; stopping the job so it can run elsewhere", j.machine)
			j.stop(j.r.StopGrace)
			finish()
			return exitEvicted
		}

		status, code, err := j.inspect()
		if err != nil {
			missed++
			if missed >= j.r.MissedPolls {
				stopFollow()
				j.r.say("lost the job: %s stopped answering (%v)", j.vm, err)
				return ExitLost
			}
			continue
		}
		missed = 0
		if status != "exited" && status != "dead" {
			continue
		}
		finish()
		switch {
		case timedOut:
			return ExitTimedOut
		case code == ExitLost:
			j.r.say("the job exited %d, reported as 1 (%d means grove lost the VM)", ExitLost, ExitLost)
			return 1
		default:
			return code
		}
	}
}

// follow streams the job's logs, reattaching from where it left off whenever the stream drops,
// until ctx ends. Each time a stream ends it pokes supervise to check on the job right away.
func (j *job) follow(ctx context.Context, poke chan<- struct{}, done chan<- struct{}) {
	defer close(done)
	if !joboutput.Allowed() {
		return
	}
	for {
		stdout, stderr := j.logs.streams()
		_, _ = j.exec(ctx, 0, j.logs.command(true), nil, stdout, stderr)
		j.logs.reset()
		select {
		case poke <- struct{}{}:
		default:
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

// catchUp fetches whatever output follow didn't deliver, once the job has exited.
func (j *job) catchUp() {
	if !joboutput.Allowed() {
		return
	}
	stdout, stderr := j.logs.streams()
	if _, err := j.exec(context.Background(), 30*time.Second, j.logs.command(false), nil, stdout, stderr); err != nil {
		j.r.say("could not fetch the end of the job's output: %v", err)
	}
	j.logs.flush()
}

// guestReply bounds the few control responses that must cross from the VM.
// Keep the buffer private so io.Copy cannot bypass Write through ReaderFrom.
type guestReply struct {
	buf   bytes.Buffer
	limit int
}

func (b *guestReply) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.buf.Len() {
		return 0, errors.New("guest control reply too large")
	}
	return b.buf.Write(p)
}

func (b *guestReply) String() string { return b.buf.String() }

// inspect reports the job's state ("running", "exited", …) and exit code. The backend's inspect
// command prints both as "<state> <code>".
func (j *job) inspect() (string, int, error) {
	step := j.b.inspect(j)
	out := guestReply{limit: 64}
	code, err := j.exec(context.Background(), commandTimeout, step.cmd, nil, &out, nil)
	if err != nil {
		return "", 0, err
	}
	if code != 0 {
		return "", 0, fmt.Errorf("%s exited %d", step.tool, code)
	}
	status, exit, ok := strings.Cut(strings.TrimSpace(out.String()), " ")
	n, perr := strconv.Atoi(exit)
	if !ok || perr != nil || n < 0 || n > 255 {
		return "", 0, fmt.Errorf("invalid job status response")
	}
	return status, n, nil
}

// stop asks the job to stop, killing it after grace, and returns its exit code, or -1 when that
// can't be read.
func (j *job) stop(grace time.Duration) int {
	if _, err := j.exec(context.Background(), grace+commandTimeout, j.b.stop(j, grace).cmd, nil, nil, nil); err != nil {
		j.r.say("could not stop the job in %s: %v", j.vm, err)
		return -1
	}
	status, code, err := j.inspect()
	if err != nil || (status != "exited" && status != "dead") {
		return -1
	}
	return code
}

// collectArtifacts copies the build's ./artifacts/** out of the VM and stores each regular file
// under the job's artifact prefix in the control plane's artifact store. The VM sends a tar; only
// the regular files in it, validated paths and all, are written (by the store, never extracted).
func (j *job) collectArtifacts() {
	if !joboutput.Allowed() {
		return
	}
	if j.r.Uploader == nil || j.req.ArtifactPrefix == "" {
		return
	}
	pr, pw := io.Pipe()
	uploaded := make(chan error, 1)
	var count int
	go func() {
		n, err := j.uploadTar(pr)
		count = n
		pr.CloseWithError(err)
		uploaded <- err
	}()

	step := j.b.artifacts(j)
	var errBuf bytes.Buffer
	code, err := j.exec(context.Background(), createTimeout, step.cmd, nil, pw, &errBuf)
	pw.CloseWithError(err)
	upErr := <-uploaded

	switch {
	case code != 0 && j.b.noArtifacts(errBuf.String()):
		return // the job made no artifacts
	case upErr != nil:
		j.r.say("could not upload the job's artifacts: %v", upErr)
	case err != nil:
		j.r.say("could not copy the job's artifacts out of %s: %v", j.vm, err)
	case code != 0:
		j.r.say("could not copy the job's artifacts out (%s exited %d): %s", step.tool, code, "diagnostic output withheld")
	default:
		if count > 0 {
			j.r.say("uploaded %d artifact(s)", count)
		}
	}
}

// uploadTar uploads the regular files in an artifacts tar stream (`docker cp …/artifacts -`, or
// `tar -c … artifacts` in a macOS VM). Paths are taken relative to the artifacts directory;
// anything that would climb out of it is skipped.
func (j *job) uploadTar(r io.Reader) (int, error) {
	prefix := strings.TrimSuffix(j.req.ArtifactPrefix, "/") + "/"
	tr := tar.NewReader(r)
	var total int64
	count := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			_, _ = io.Copy(io.Discard, r)
			return count, nil
		}
		if err != nil {
			return count, err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		rel, ok := artifactPath(hdr.Name)
		if !ok {
			continue
		}
		total += hdr.Size
		if total > j.r.ArtifactLimit {
			return count, fmt.Errorf("artifacts exceed %d bytes", j.r.ArtifactLimit)
		}
		ct := mime.TypeByExtension(path.Ext(rel))
		if ct == "" {
			ct = "application/octet-stream"
		}
		if err := j.r.Uploader.Put(context.Background(), prefix+rel, tr, hdr.Size, ct); err != nil {
			return count, err
		}
		count++
	}
}

// artifactPath turns a tar entry name ("artifacts/dir/file") into the path below the artifacts
// directory, refusing anything absolute or climbing out.
func artifactPath(name string) (string, bool) {
	name = strings.TrimPrefix(name, "./")
	_, rel, ok := strings.Cut(name, "/")
	if !ok || rel == "" || strings.HasPrefix(rel, "/") {
		return "", false
	}
	if strings.ContainsAny(rel, "\\\x00") {
		return "", false // the store (and the download API) refuse these; skip, don't abort
	}
	for _, part := range strings.Split(rel, "/") {
		if part == ".." {
			return "", false
		}
	}
	rel = path.Clean(rel)
	if rel == "." || strings.HasPrefix(rel, "../") {
		return "", false
	}
	return rel, true
}

// shellJoin quotes args into one shell command line, which is what Orchard's exec runs.
func shellJoin(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		if a != "" && strings.Trim(a, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./:=@+,") == "" {
			quoted[i] = a
			continue
		}
		quoted[i] = shQuote(a)
	}
	return strings.Join(quoted, " ")
}
