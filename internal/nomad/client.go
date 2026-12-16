package nomad

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"time"

	nomadapi "github.com/hashicorp/nomad/api"
)

// client is the concrete nomad.Client, wrapping github.com/hashicorp/nomad/api.
type client struct {
	raw *nomadapi.Client
}

// New constructs a Client talking to the Nomad server at url, authenticating with token (an ACL
// SecretID) when non-empty.
func New(url, token string) (Client, error) {
	return NewTLS(url, token, TLS{})
}

// TLS names the PEM files for Nomad's mutual TLS (config.yaml nomad.caCert, clientCert,
// clientKey). The zero value uses the system roots and presents no client certificate.
type TLS struct {
	CACert     string
	ClientCert string
	ClientKey  string
}

// NewTLS is New over mutual TLS: the server must chain to tls.CACert, and grove presents
// tls.ClientCert, which a server with verify_https_client requires.
func NewTLS(url, token string, tls TLS) (Client, error) {
	cfg := nomadapi.DefaultConfig()
	cfg.Address = url

	if token != "" {
		cfg.SecretID = token
	}
	if (tls.ClientCert == "") != (tls.ClientKey == "") {
		return nil, errors.New("nomad: a client certificate needs both its cert and key file")
	}
	if tls != (TLS{}) {
		cfg.TLSConfig = &nomadapi.TLSConfig{CACert: tls.CACert, ClientCert: tls.ClientCert, ClientKey: tls.ClientKey}
	}

	raw, err := nomadapi.NewClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("nomad: %w", err)
	}

	return &client{raw: raw}, nil
}

func (c *client) Ping(ctx context.Context) error {
	// Status().Leader() has no context-aware variant. Raw.Query keeps the same
	// authenticated endpoint while passing the caller's context through Nomad's
	// configured HTTP client (doctor relies on its short deadline when a peer stalls).
	var leader string
	if _, err := c.raw.Raw().Query("/v1/status/leader", &leader, qOpts(ctx)); err != nil {
		return fmt.Errorf("nomad: ping: %w", err)
	}
	return nil
}

// wrapNotFound wraps err with ErrNotFound when it represents a Nomad 404 response (the job,
// allocation or node the caller asked about no longer exists), so callers can test for it with
// errors.Is(err, ErrNotFound) regardless of the underlying nomad/api error type. Any other error
// (including nil) is returned unchanged.
func wrapNotFound(err error) error {
	if err == nil {
		return nil
	}
	var uerr nomadapi.UnexpectedResponseError
	if errors.As(err, &uerr) && uerr.StatusCode() == http.StatusNotFound {
		return fmt.Errorf("%w: %s", ErrNotFound, err)
	}
	return err
}

// wrapDenied wraps err with ErrPermissionDenied when it represents a Nomad 403 response (the
// configured token lacks the capability the call needs). Any other error is returned unchanged.
func wrapDenied(err error) error {
	if err == nil {
		return nil
	}
	var uerr nomadapi.UnexpectedResponseError
	if errors.As(err, &uerr) && uerr.StatusCode() == http.StatusForbidden {
		return fmt.Errorf("%w: %s", ErrPermissionDenied, err)
	}
	return err
}

func qOpts(ctx context.Context) *nomadapi.QueryOptions {
	return (&nomadapi.QueryOptions{}).WithContext(ctx)
}

func wOpts(ctx context.Context) *nomadapi.WriteOptions {
	return (&nomadapi.WriteOptions{}).WithContext(ctx)
}

func (c *client) ListNodes(ctx context.Context) ([]Node, error) {
	stubs, _, err := c.raw.Nodes().List(qOpts(ctx))
	if err != nil {
		return nil, err
	}

	out := make([]Node, 0, len(stubs))

	for _, stub := range stubs {
		node, _, err := c.raw.Nodes().Info(stub.ID, qOpts(ctx))
		if err != nil {
			return nil, fmt.Errorf("get node %s: %w", stub.ID, err)
		}

		allocs, _, err := c.raw.Nodes().Allocations(stub.ID, qOpts(ctx))
		if err != nil {
			return nil, fmt.Errorf("list allocations for node %s: %w", stub.ID, err)
		}

		out = append(out, nodeFromAPI(node, runningAllocCount(allocs)))
	}

	return out, nil
}

func (c *client) GetNode(ctx context.Context, id string) (*Node, error) {
	n, _, err := c.raw.Nodes().Info(id, qOpts(ctx))
	if err != nil {
		return nil, fmt.Errorf("get node %s: %w", id, wrapNotFound(err))
	}
	// runningAllocs isn't needed for placement lookups (the only current caller) — 0 avoids an
	// extra API call; ListNodes still computes it properly for the /fleet view.
	node := nodeFromAPI(n, 0)
	return &node, nil
}

func runningAllocCount(allocs []*nomadapi.Allocation) int {
	running := 0

	for _, a := range allocs {
		if a.ClientStatus == nomadapi.AllocClientStatusRunning {
			running++
		}
	}

	return running
}

func nodeFromAPI(n *nomadapi.Node, runningAllocs int) Node {
	var cpuMHz, memoryMiB int
	if n.NodeResources != nil {
		cpuMHz = int(n.NodeResources.Cpu.CpuShares)
		memoryMiB = int(n.NodeResources.Memory.MemoryMB)
	}

	return Node{
		ID:            n.ID,
		Name:          n.Name,
		Status:        n.Status,
		Eligibility:   n.SchedulingEligibility,
		Drain:         n.Drain,
		NodeClass:     n.NodeClass,
		Datacenter:    n.Datacenter,
		Attributes:    n.Attributes,
		Meta:          n.Meta,
		CPUMHz:        cpuMHz,
		MemoryMiB:     memoryMiB,
		RunningAllocs: runningAllocs,
	}
}

func (c *client) DrainNode(ctx context.Context, nodeID string, enable bool, deadline time.Duration) error {
	if !enable {
		_, err := c.raw.Nodes().UpdateDrain(nodeID, nil, true, wOpts(ctx))
		return err
	}

	spec := &nomadapi.DrainSpec{Deadline: deadline}

	_, err := c.raw.Nodes().UpdateDrain(nodeID, spec, false, wOpts(ctx))

	return err
}

func (c *client) Dispatch(
	ctx context.Context,
	parentJobID string,
	meta map[string]string,
	payload []byte,
) (*DispatchResult, error) {
	resp, _, err := c.raw.Jobs().Dispatch(parentJobID, meta, payload, "", wOpts(ctx))
	if err != nil {
		return nil, fmt.Errorf("dispatch %s: %w", parentJobID, err)
	}

	return &DispatchResult{
		DispatchedJobID: resp.DispatchedJobID,
		EvalID:          resp.EvalID,
	}, nil
}

func (c *client) ListAllocations(ctx context.Context, jobID string) ([]Allocation, error) {
	stubs, _, err := c.raw.Jobs().Allocations(jobID, false, qOpts(ctx))
	if err != nil {
		return nil, wrapNotFound(err)
	}

	out := make([]Allocation, 0, len(stubs))
	for _, stub := range stubs {
		out = append(out, allocFromStub(stub))
	}

	return out, nil
}

func (c *client) GetAllocation(ctx context.Context, allocID string) (*Allocation, error) {
	a, _, err := c.raw.Allocations().Info(allocID, qOpts(ctx))
	if err != nil {
		return nil, wrapNotFound(err)
	}

	out := allocFromFull(a)

	return &out, nil
}

// JobEvaluations returns jobID's recorded evaluations, translated to grove's Evaluation type so
// callers (internal/dispatch) don't need to depend on nomad/api directly.
func (c *client) JobEvaluations(ctx context.Context, jobID string) ([]Evaluation, error) {
	evals, _, err := c.raw.Jobs().Evaluations(jobID, qOpts(ctx))
	if err != nil {
		return nil, wrapNotFound(err)
	}

	out := make([]Evaluation, 0, len(evals))
	for _, e := range evals {
		out = append(out, evaluationFromAPI(e))
	}

	return out, nil
}

func evaluationFromAPI(e *nomadapi.Evaluation) Evaluation {
	out := Evaluation{Status: e.Status, StatusDescription: e.StatusDescription}
	if len(e.FailedTGAllocs) == 0 {
		return out
	}
	out.FailedTGAllocs = make(map[string]AllocationMetric, len(e.FailedTGAllocs))
	for tg, m := range e.FailedTGAllocs {
		if m == nil {
			continue
		}
		out.FailedTGAllocs[tg] = AllocationMetric{
			ConstraintFiltered: m.ConstraintFiltered,
			DimensionExhausted: m.DimensionExhausted,
			ClassFiltered:      m.ClassFiltered,
			NodesEvaluated:     m.NodesEvaluated,
			NodesAvailable:     m.NodesAvailable,
		}
	}
	return out
}

// pickTask returns the task whose state stands for the whole allocation: "main" when present
// (build and agent jobs also run a "source" prestart task, whose result "main" replays — see
// nomad/jobs/*.hcl), otherwise the lowest-sorting name, so the choice is stable rather than an
// arbitrary map-iteration order.
func pickTask(states map[string]*nomadapi.TaskState) (string, *nomadapi.TaskState) {
	if len(states) == 0 {
		return "", nil
	}
	if ts, ok := states["main"]; ok {
		return "main", ts
	}

	names := make([]string, 0, len(states))
	for name := range states {
		names = append(names, name)
	}

	sort.Strings(names)

	return names[0], states[names[0]]
}

// mainStarted reports whether the allocation's "main" task has started.
func mainStarted(states map[string]*nomadapi.TaskState) bool {
	ts, ok := states["main"]
	return ok && ts != nil && !ts.StartedAt.IsZero()
}

// terminalTaskDetails extracts an allocation's exit code, terminating signal (if any) and
// infra-fault failure reason (if any) from its task events. It replaces the separate
// per-call-site "walk Events backwards for the Terminated one" scan that allocFromStub and
// allocFromFull used to duplicate.
func terminalTaskDetails(ts *nomadapi.TaskState) (exitCode, signal *int, failureReason string) {
	if ts == nil {
		return nil, nil, ""
	}
	for i := len(ts.Events) - 1; i >= 0; i-- {
		ev := ts.Events[i]
		if ev.Type != "Terminated" {
			continue
		}
		code := ev.ExitCode
		exitCode = &code
		if ev.Signal != 0 {
			sig := ev.Signal
			signal = &sig
		}
		break
	}
	// Infra faults can show up on any event, not just the terminal one (e.g. a DriverError fires
	// before the task ever starts, so there's no "Terminated" event at all).
	for _, ev := range ts.Events {
		if ev.DriverError != "" {
			return exitCode, signal, ev.DriverError
		}
		if ev.SetupError != "" {
			return exitCode, signal, ev.SetupError
		}
		if ev.DownloadError != "" {
			return exitCode, signal, ev.DownloadError
		}
	}
	return exitCode, signal, ""
}

// siblingTaskFailure names the task that failed when the picked one never ran. A build's
// "source" prestart task (the clone and checkout) failing leaves "main" with no Terminated
// event, so the job failed with no exit code, no reason and an empty log: Argos's lints on
// linux-studio-0 failed this way in under a second (2026-11-09) with nothing to say why.
func siblingTaskFailure(states map[string]*nomadapi.TaskState, picked string) string {
	names := make([]string, 0, len(states))
	for name, ts := range states {
		if name != picked && ts != nil && ts.Failed {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		ts := states[name]
		exitCode, _, reason := terminalTaskDetails(ts)
		if reason == "" {
			for i := len(ts.Events) - 1; i >= 0; i-- {
				if msg := ts.Events[i].DisplayMessage; msg != "" {
					reason = msg
					break
				}
			}
		}
		out := fmt.Sprintf("task %q failed", name)
		if exitCode != nil {
			out += fmt.Sprintf(" with exit code %d", *exitCode)
		}
		if reason != "" {
			out += ": " + reason
		}
		return out
	}
	return ""
}

func finishedAt(ts *nomadapi.TaskState) *time.Time {
	if ts == nil || ts.FinishedAt.IsZero() {
		return nil
	}

	t := ts.FinishedAt

	return &t
}

func allocFromStub(a *nomadapi.AllocationListStub) Allocation {
	taskName, ts := pickTask(a.TaskStates)
	exitCode, signal, failureReason := terminalTaskDetails(ts)
	if exitCode == nil && failureReason == "" {
		failureReason = siblingTaskFailure(a.TaskStates, taskName)
	}

	return Allocation{
		ID:            a.ID,
		JobID:         a.JobID,
		NodeID:        a.NodeID,
		NodeName:      a.NodeName,
		ClientStatus:  a.ClientStatus,
		TaskName:      taskName,
		ExitCode:      exitCode,
		CreatedAt:     time.Unix(0, a.CreateTime),
		FinishedAt:    finishedAt(ts),
		Signal:        signal,
		FailureReason: failureReason,
		Started:       mainStarted(a.TaskStates),
	}
}

func allocFromFull(a *nomadapi.Allocation) Allocation {
	taskName, ts := pickTask(a.TaskStates)
	exitCode, signal, failureReason := terminalTaskDetails(ts)
	if exitCode == nil && failureReason == "" {
		failureReason = siblingTaskFailure(a.TaskStates, taskName)
	}

	return Allocation{
		ID:            a.ID,
		JobID:         a.JobID,
		NodeID:        a.NodeID,
		NodeName:      a.NodeName,
		ClientStatus:  a.ClientStatus,
		TaskName:      taskName,
		ExitCode:      exitCode,
		CreatedAt:     time.Unix(0, a.CreateTime),
		FinishedAt:    finishedAt(ts),
		Signal:        signal,
		FailureReason: failureReason,
		Started:       mainStarted(a.TaskStates),
	}
}

// Logs and ReadAllocFile ask the Nomad SERVER for an allocation's files, never the node that runs
// it. The api package's AllocFS().Logs/ReadAt/Cat/Stream first dial the node's self-reported
// HTTPAddr with this client's ACL token (grove's management token) and TLS name
// client.<region>.nomad, which every node certificate grove issues carries: a node whose root is
// hostile (a GPU node, a VM after a container escape, a cloud node) could advertise an address it
// listens on and collect the token. The server reaches the node over the node's own RPC
// connection instead (Nomad's forwardClientRPC), so nothing grove holds is sent to a node. Never
// call those AllocFS methods or GetNodeClient*: client_nodedial_test.go asserts it.
func (c *client) Logs(ctx context.Context, allocID, task, stream string, follow bool) (io.ReadCloser, error) {
	alloc, _, err := c.raw.Allocations().Info(allocID, qOpts(ctx))
	if err != nil {
		return nil, fmt.Errorf("get allocation %s: %w", allocID, err)
	}

	cancelCh := make(chan struct{})
	frames, errCh := c.serverLogs(ctx, alloc.ID, follow, task, stream, cancelCh)

	pr, pw := io.Pipe()

	go func() {
		defer close(cancelCh)
		streamLogs(ctx, frames, errCh, pw)
	}()

	return pr, nil
}

// serverLogs streams /v1/client/fs/logs from the server only (see Logs), decoding Nomad's
// StreamFrames the way the api package's AllocFS().Logs does and dropping heartbeats.
func (c *client) serverLogs(ctx context.Context, allocID string, follow bool, task, stream string, cancel <-chan struct{}) (<-chan *nomadapi.StreamFrame, <-chan error) {
	errCh := make(chan error, 1)
	q := qOpts(ctx)
	q.Params = map[string]string{
		"follow": strconv.FormatBool(follow),
		"task":   task,
		"type":   stream,
		"origin": "start",
		"offset": "0",
	}
	r, err := c.raw.Raw().Response("/v1/client/fs/logs/"+url.PathEscape(allocID), q)
	if err != nil {
		errCh <- err
		return nil, errCh
	}
	frames := make(chan *nomadapi.StreamFrame, 10)
	go func() {
		defer r.Close()
		dec := json.NewDecoder(r)
		for {
			select {
			case <-cancel:
				close(frames)
				return
			default:
			}
			var frame nomadapi.StreamFrame
			if err := dec.Decode(&frame); err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) {
					close(frames)
				} else {
					errCh <- fmt.Errorf("decode log stream: %w", err)
				}
				return
			}
			if frame.IsHeartbeat() {
				continue
			}
			select {
			case frames <- &frame:
			case <-cancel:
				close(frames)
				return
			}
		}
	}()
	return frames, errCh
}

var _ AllocFiles = (*client)(nil)

func (c *client) ListAllocDir(ctx context.Context, allocID, path string) ([]AllocFile, error) {
	alloc, _, err := c.raw.Allocations().Info(allocID, qOpts(ctx))
	if err != nil {
		return nil, fmt.Errorf("get allocation %s: %w", allocID, wrapNotFound(err))
	}
	infos, _, err := c.raw.AllocFS().List(alloc, path, qOpts(ctx))
	if err != nil {
		return nil, fmt.Errorf("list %s of allocation %s: %w", path, allocID, err)
	}
	out := make([]AllocFile, 0, len(infos))
	for _, fi := range infos {
		if fi == nil {
			continue
		}
		out = append(out, AllocFile{Name: fi.Name, IsDir: fi.IsDir, Size: fi.Size, Mode: fi.FileMode})
	}
	return out, nil
}

func (c *client) ReadAllocFile(ctx context.Context, allocID, path string, limit int64) (io.ReadCloser, error) {
	alloc, _, err := c.raw.Allocations().Info(allocID, qOpts(ctx))
	if err != nil {
		return nil, fmt.Errorf("get allocation %s: %w", allocID, wrapNotFound(err))
	}
	q := qOpts(ctx)
	q.Params = map[string]string{"path": path, "offset": "0", "limit": strconv.FormatInt(limit, 10)}
	rc, err := c.raw.Raw().Response("/v1/client/fs/readat/"+url.PathEscape(alloc.ID), q)
	if err != nil {
		return nil, fmt.Errorf("read %s of allocation %s: %w", path, allocID, err)
	}
	return rc, nil
}

// streamLogs copies frames from frames into pw until frames closes or ctx is done. frames always
// takes priority over errCh: on every iteration it first drains whatever is *already* queued on
// frames (non-blocking) before ever considering errCh, so a completion/error signal that becomes
// ready at the same instant as still-unread frames can never win the select race and silently
// truncate the stream.
//
// This exists because AllocFS().Logs() can signal "done" (closing frames, or sending a — possibly
// benign — value on errCh) at effectively the same moment it finishes delivering the last frame(s)
// for an already-terminal allocation's logs. A plain `select { case frames: ...; case errCh: ... }`
// picks uniformly at random among ready cases, so without this priority drain, repeated identical
// requests for one finished job's logs nondeterministically returned all, some, or none of its
// buffered lines — reproduced live against a real Nomad server: the exact same request for a job
// with 2 stdout + 2 stderr lines returned 4, 2, or 0 lines across otherwise-identical repeats,
// while querying Nomad's own /v1/client/fs/logs endpoint directly was 100% consistent every time.
// So the data was never actually lost in Nomad — it was dropped by this select race on grove's side
// on the way out.
func streamLogs(ctx context.Context, frames <-chan *nomadapi.StreamFrame, errCh <-chan error, pw *io.PipeWriter) {
	for {
		if !drainReadyFrames(frames, pw) {
			return
		}

		select {
		case <-ctx.Done():
			_ = pw.CloseWithError(ctx.Err())

			return
		case frame, ok := <-frames:
			if !ok {
				_ = pw.Close()

				return
			}

			if _, werr := pw.Write(frame.Data); werr != nil {
				return
			}
		case err, ok := <-errCh:
			if ok && err != nil {
				_ = pw.CloseWithError(err)

				return
			}
		}
	}
}

// drainReadyFrames writes every frame already queued on frames (non-blocking — it stops as soon as
// frames has nothing immediately available) to pw. It returns false once frames closes (having
// already closed pw itself, mirroring streamLogs's own close-on-EOF case) or a write fails, telling
// the caller to stop; true means frames is (for now) empty and the caller should go back to
// blocking on its full select.
func drainReadyFrames(frames <-chan *nomadapi.StreamFrame, pw *io.PipeWriter) bool {
	for {
		select {
		case frame, ok := <-frames:
			if !ok {
				_ = pw.Close()

				return false
			}

			if _, werr := pw.Write(frame.Data); werr != nil {
				return false
			}
		default:
			return true
		}
	}
}

func (c *client) StopJob(ctx context.Context, jobID string, purge bool) error {
	_, _, err := c.raw.Jobs().Deregister(jobID, purge, wOpts(ctx))
	return wrapNotFound(err)
}

func (c *client) RegisterJobFile(ctx context.Context, hcl string) error {
	job, err := c.raw.Jobs().ParseHCL(hcl, true)
	if err != nil {
		return fmt.Errorf("parse job HCL: %w", err)
	}

	if _, _, err := c.raw.Jobs().Register(job, wOpts(ctx)); err != nil {
		return fmt.Errorf("register job %s: %w", jobNameOf(job), err)
	}

	return nil
}

func jobNameOf(job *nomadapi.Job) string {
	if job == nil || job.ID == nil {
		return "<unknown>"
	}

	return *job.ID
}
