package orchard

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	orchardclient "github.com/cirruslabs/orchard/pkg/client"
	v1 "github.com/cirruslabs/orchard/pkg/resource/v1"
	"github.com/coder/websocket"
)

// IssueWorkerBootstrap creates a unique worker-only account. Caller must use an Orchard account
// with service-account:issue-worker; issued account can register/connect compute but cannot read
// or manage VMs. Orchard enforces issued name prefix and exact roles server-side.
func (c *client) IssueWorkerBootstrap(ctx context.Context, workerName string) (string, error) {
	sa, bootstrap, err := newWorkerCredential(workerName)
	if err != nil {
		return "", err
	}
	if err := c.raw.ServiceAccounts().Create(ctx, sa); err != nil {
		return "", fmt.Errorf("create worker service account: %w", err)
	}
	return bootstrap, nil
}

// newWorkerCredential keeps the complete bootstrap token below macOS security(1)'s 128-byte
// interactive-password limit. Grove's Keychain bridge must use that interface to keep secrets
// out of argv. A 24-byte random token retains 192 bits of entropy; capping the final account name
// at 40 bytes keeps the encoded bootstrap token at 125 bytes or fewer.
func newWorkerCredential(workerName string) (*v1.ServiceAccount, string, error) {
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return nil, "", fmt.Errorf("generate worker credential: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	name := "grove-worker-" + strings.ToLower(workerName)
	name = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' {
			return r
		}
		return '-'
	}, name)
	if len(name) > 29 {
		name = name[:29]
	}
	name += "-" + hex.EncodeToString(raw[:5])
	sa := &v1.ServiceAccount{
		Meta:       v1.Meta{Name: name},
		Token:      token,
		Roles:      []v1.ServiceAccountRole{v1.ServiceAccountRoleComputeWrite, v1.ServiceAccountRoleComputeConnect},
		WorkerName: workerName,
	}
	enc := base64.RawURLEncoding
	bootstrap := "orchard-bootstrap-token-v0." + enc.EncodeToString([]byte(name)) + "." + enc.EncodeToString([]byte(token))
	return sa, bootstrap, nil
}

// workerOfflineTimeout is how long since a Worker's last heartbeat before grove treats it as
// offline. The Orchard client library doesn't expose the controller's own configured timeout
// (see internal/controller/scheduler.workerOfflineTimeout in the fork), so this mirrors the
// scheduler's health-check semantics using a fixed, conservative window.
const workerOfflineTimeout = 30 * time.Second

// client is the concrete orchard.Client, wrapping github.com/cirruslabs/orchard/pkg/client
// (our fork, github.com/gm2211/orchard — see go.mod's replace directive and ARCHITECTURE.md's
// "Fork of Orchard" section).
type client struct {
	raw *orchardclient.Client
}

// New constructs a Client talking to the Orchard controller at url.
//
// token authenticates as an Orchard service account. It is either a bare token (used with an
// empty service-account name) or "name:token" if the controller requires both; grove's config
// contract (internal/config.Endpoint) only carries a single token string, so this is the seam
// that lets either convention work without changing that contract.
func New(url, token string) (Client, error) {
	opts := []orchardclient.Option{orchardclient.WithAddress(url)}

	if name, tok := splitToken(token); tok != "" {
		opts = append(opts, orchardclient.WithCredentials(name, tok))
	}

	raw, err := orchardclient.New(opts...)
	if err != nil {
		return nil, fmt.Errorf("orchard: %w", err)
	}

	return &client{raw: raw}, nil
}

func splitToken(token string) (name, tok string) {
	if i := strings.IndexByte(token, ':'); i >= 0 {
		return token[:i], token[i+1:]
	}

	return "", token
}

func (c *client) Ping(ctx context.Context) error {
	return c.raw.Check(ctx)
}

func (c *client) ListWorkers(ctx context.Context) ([]Worker, error) {
	workers, err := c.raw.Workers().List(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]Worker, 0, len(workers))
	for _, w := range workers {
		out = append(out, workerFromV1(w))
	}

	return out, nil
}

func (c *client) PauseWorker(ctx context.Context, name string) error {
	return c.setWorkerPaused(ctx, name, true)
}

func (c *client) ResumeWorker(ctx context.Context, name string) error {
	return c.setWorkerPaused(ctx, name, false)
}

func (c *client) setWorkerPaused(ctx context.Context, name string, paused bool) error {
	w, err := c.raw.Workers().Get(ctx, name)
	if err != nil {
		return fmt.Errorf("get worker %s: %w", name, err)
	}

	w.SchedulingPaused = paused

	if _, err := c.raw.Workers().Update(ctx, *w); err != nil {
		return fmt.Errorf("update worker %s: %w", name, err)
	}

	return nil
}

func workerFromV1(w v1.Worker) Worker {
	return Worker{
		Name:             w.Name,
		MachineID:        w.MachineID,
		Arch:             string(w.Arch),
		Runtime:          string(w.Runtime),
		Labels:           map[string]string(w.Labels.Copy()),
		Resources:        map[string]uint64(w.Resources.Copy()),
		LastSeen:         w.LastSeen,
		Offline:          w.Offline(workerOfflineTimeout),
		SchedulingPaused: w.SchedulingPaused,
		Capabilities:     capabilitiesFromV1(w.Capabilities),
	}
}

func capabilitiesFromV1(capabilities v1.WorkerCapabilities) []string {
	if len(capabilities) == 0 {
		return nil
	}
	out := make([]string, len(capabilities))
	for i, capability := range capabilities {
		out[i] = string(capability)
	}
	return out
}

func (c *client) ListVMs(ctx context.Context) ([]VM, error) {
	vms, err := c.raw.VMs().List(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]VM, 0, len(vms))
	for _, vm := range vms {
		out = append(out, vmFromV1(vm))
	}

	return out, nil
}

func (c *client) GetVM(ctx context.Context, name string) (*VM, error) {
	vm, err := c.raw.VMs().Get(ctx, name)
	if err != nil {
		return nil, err
	}

	out := vmFromV1(*vm)

	return &out, nil
}

func (c *client) CreateVM(ctx context.Context, spec VMSpec) (*VM, error) {
	vm := vmToV1(spec)

	if err := c.raw.VMs().Create(ctx, vm); err != nil {
		return nil, err
	}

	// Create() doesn't echo back the created resource's server-assigned state (UID,
	// CreatedAt, ...), so fetch it explicitly.
	return c.GetVM(ctx, spec.Name)
}

func (c *client) DeleteVM(ctx context.Context, name, expectedUID string) error {
	return c.raw.VMs().DeleteWithUID(ctx, name, expectedUID)
}

func vmFromV1(vm v1.VM) VM {
	return VM{
		Name:            vm.Name,
		UID:             vm.UID,
		Image:           vm.Image,
		Status:          string(vm.Status),
		StatusMessage:   vm.StatusMessage,
		Worker:          vm.Worker,
		CPU:             vm.AssignedCPU,
		Memory:          vm.AssignedMemory,
		DiskSize:        vm.DiskSize,
		Labels:          map[string]string(vm.Labels.Copy()),
		Resources:       map[string]uint64(vm.Resources.Copy()),
		RestartPolicy:   string(vm.RestartPolicy),
		RestartCount:    vm.RestartCount,
		CreatedAt:       vm.CreatedAt,
		StartedAt:       vm.StartedAt,
		TTL:             time.Duration(vm.TTLSeconds) * time.Second,
		StartupScript:   scriptContent(vm.StartupScript),
		ShutdownScript:  scriptContent(vm.ShutdownScript),
		ShutdownTimeout: time.Duration(vm.ShutdownScriptTimeoutSeconds) * time.Second,
		HostDirs:        hostDirsFromV1(vm.HostDirs),
		Headless:        vm.Headless,
		// Orchard made audio and clipboard sharing opt-in (openai/orchard#486).
		NoClipboard:  !vm.Clipboard,
		NoAudio:      !vm.Audio,
		Nested:       vm.Nested,
		Bridged:      vm.NetBridged,
		SoftnetAllow: slices.Clone(vm.NetSoftnetAllow),
		Softnet:      vm.SoftnetEnabled(),
		SoftnetBlock: slices.Clone(vm.NetSoftnetBlock),
	}
}

func hostDirsFromV1(hostDirs []v1.HostDir) []HostDir {
	if len(hostDirs) == 0 {
		return nil
	}

	out := make([]HostDir, len(hostDirs))
	for i, hostDir := range hostDirs {
		out[i] = HostDir{Name: hostDir.Name, Path: hostDir.Path, ReadOnly: hostDir.ReadOnly}
	}
	return out
}

// scriptContent unwraps a v1.VMScript pointer (nil when Orchard has no startup/shutdown script
// recorded for the VM) into the plain string orchard.VM carries.
func scriptContent(s *v1.VMScript) string {
	if s == nil {
		return ""
	}

	return s.ScriptContent
}

func vmToV1(spec VMSpec) *v1.VM {
	labels := make(v1.Labels, len(spec.Labels)+1)
	for k, v := range spec.Labels {
		labels[k] = v
	}

	// Pin the VM to its intended worker using Orchard's own scheduler-matched label: every
	// Worker automatically carries v1.LabelWorkerName, and the scheduler only ever places a VM
	// on a Worker whose Labels are a *superset* of the VM's (see
	// internal/controller/scheduler.schedulingLoopIteration in the fork, the
	// "!worker.Labels.Contains(unscheduledVM.Labels)" check) — so spec.Labels must only ever
	// contain entries the target worker's own labels also carry (see fleet.Pool.Labels), and
	// the pin below is what actually places the VM.
	if spec.Worker != "" {
		labels[v1.LabelWorkerName] = spec.Worker
	}

	vm := &v1.VM{
		Meta:          v1.Meta{Name: spec.Name},
		Image:         spec.Image,
		CPU:           spec.CPU,
		Memory:        spec.Memory,
		DiskSize:      spec.DiskSize,
		Headless:      spec.Headless,
		Clipboard:     !spec.NoClipboard,
		Audio:         !spec.NoAudio,
		Nested:        spec.Nested,
		NetBridged:    spec.Bridged,
		Username:      spec.Username,
		Password:      spec.Password,
		RestartPolicy: v1.RestartPolicy(spec.RestartPolicy),
		Labels:        labels,
		Resources:     v1.Resources(spec.Resources),
		HostDirs:      hostDirsToV1(spec.HostDirs),
	}
	vm.NetSoftnet = spec.Softnet
	vm.NetSoftnetAllow = slices.Clone(spec.SoftnetAllow)
	vm.NetSoftnetBlock = slices.Clone(spec.SoftnetBlock)

	if spec.StartupScript != "" {
		vm.StartupScript = &v1.VMScript{ScriptContent: spec.StartupScript}
	}

	if spec.ShutdownScript != "" {
		vm.ShutdownScript = &v1.VMScript{ScriptContent: spec.ShutdownScript}
	}
	if spec.ShutdownTimeout > 0 {
		vm.ShutdownScriptTimeoutSeconds = uint64(spec.ShutdownTimeout.Seconds())
	}

	if spec.TTL > 0 {
		vm.TTLSeconds = uint64(spec.TTL.Seconds())
	}

	return vm
}

func hostDirsToV1(hostDirs []HostDir) []v1.HostDir {
	if len(hostDirs) == 0 {
		return nil
	}

	out := make([]v1.HostDir, len(hostDirs))
	for i, hostDir := range hostDirs {
		out[i] = v1.HostDir{Name: hostDir.Name, Path: hostDir.Path, ReadOnly: hostDir.ReadOnly}
	}
	return out
}

// Exec.

func (c *client) Exec(ctx context.Context, vm string, command []string, opts ExecOptions) (ExecSession, error) {
	if opts.ExpectedUID == "" {
		return nil, errors.New("expected VM UID is required for exec")
	}
	waitSeconds := uint16(opts.Wait / time.Second)
	if opts.Wait > 0 && waitSeconds == 0 {
		waitSeconds = 1
	}

	conn, err := c.raw.VMs().ExecSession(ctx, vm, orchardclient.ExecSessionOptions{
		ExpectedUID: opts.ExpectedUID,
		Command:     strings.Join(command, " "),
		Interactive: opts.Stdin != nil,
		TTY:         opts.TTY,
		WaitSeconds: waitSeconds,
	})
	if err != nil {
		return nil, fmt.Errorf("exec %s: %w", vm, err)
	}

	return newExecSession(ctx, conn, opts.Stdin, opts.Stderr), nil
}

// execFrameType and execFrame mirror the wire format of the fork's internal
// internal/execstream.Frame type. That package is internal to the orchard module and can't be
// imported from grove, so its JSON shape (documented by the controller's exec endpoint,
// internal/controller/api_vms_exec.go) is reproduced here instead.
type execFrameType string

const (
	execFrameStdin  execFrameType = "stdin"
	execFrameResize execFrameType = "resize"
	execFrameStdout execFrameType = "stdout"
	execFrameStderr execFrameType = "stderr"
	execFrameExit   execFrameType = "exit"
	execFrameError  execFrameType = "error"
)

type execFrame struct {
	Type  execFrameType `json:"type"`
	Data  []byte        `json:"data,omitempty"`
	Exit  *execExit     `json:"exit,omitempty"`
	Error string        `json:"error,omitempty"`
}

type execExit struct {
	Code int32 `json:"code"`
}

// execSession implements orchard.ExecSession over the raw exec WebSocket connection.
type execSession struct {
	conn   *websocket.Conn
	pr     *io.PipeReader
	pw     *io.PipeWriter
	stderr io.Writer // nil: stderr frames go to pw with stdout
	done   chan struct{}

	exitCode int
	exitErr  error
}

// ErrExecNoExitStatus is what Wait reports when the exec stream ended without saying how the
// command exited: success can't be assumed from a stream that just closed.
var ErrExecNoExitStatus = errors.New("exec ended without an exit status")

func newExecSession(ctx context.Context, conn *websocket.Conn, stdin io.Reader, stderr io.Writer) *execSession {
	pr, pw := io.Pipe()

	s := &execSession{
		conn:   conn,
		pr:     pr,
		pw:     pw,
		stderr: stderr,
		done:   make(chan struct{}),
	}

	go s.readLoop(ctx)

	if stdin != nil {
		go s.writeStdin(ctx, stdin)
	}

	return s
}

func (s *execSession) Output() io.Reader {
	return s.pr
}

func (s *execSession) Wait(ctx context.Context) (int, error) {
	select {
	case <-s.done:
		return s.exitCode, s.exitErr
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func (s *execSession) Close() error {
	return s.conn.Close(websocket.StatusNormalClosure, "")
}

func (s *execSession) readLoop(ctx context.Context) {
	defer close(s.done)

	for {
		msgType, data, err := s.conn.Read(ctx)
		if err != nil {
			var closeErr websocket.CloseError
			if errors.As(err, &closeErr) && closeErr.Code == websocket.StatusNormalClosure {
				err = ErrExecNoExitStatus
			}

			s.exitErr = err
			_ = s.pw.CloseWithError(err)

			return
		}

		if msgType != websocket.MessageText {
			continue
		}

		var frame execFrame
		if err := json.Unmarshal(data, &frame); err != nil {
			continue
		}

		switch frame.Type {
		case execFrameStderr:
			if s.stderr != nil {
				_, _ = s.stderr.Write(frame.Data)
				continue
			}

			if _, werr := s.pw.Write(frame.Data); werr != nil {
				return
			}
		case execFrameStdout:
			if _, werr := s.pw.Write(frame.Data); werr != nil {
				return
			}
		case execFrameExit:
			if frame.Exit == nil {
				s.exitErr = ErrExecNoExitStatus
				_ = s.pw.CloseWithError(s.exitErr)

				return
			}
			s.exitCode = int(frame.Exit.Code)

			_ = s.pw.Close()

			return
		case execFrameError:
			s.exitErr = errors.New(frame.Error)
			_ = s.pw.CloseWithError(s.exitErr)

			return
		case execFrameResize, execFrameStdin:
			// Server-originated frames never carry these; ignore.
		}
	}
}

func (s *execSession) writeStdin(ctx context.Context, r io.Reader) {
	buf := make([]byte, 4096)

	for {
		n, err := r.Read(buf)
		if n > 0 {
			frame := execFrame{Type: execFrameStdin, Data: append([]byte(nil), buf[:n]...)}

			payload, merr := json.Marshal(frame)
			if merr == nil {
				if werr := s.conn.Write(ctx, websocket.MessageText, payload); werr != nil {
					return
				}
			}
		}

		if err != nil {
			if errors.Is(err, io.EOF) {
				// A stdin frame with no data closes the command's stdin on the controller side
				// (the fork's exec_sessions.go writeStdin), so the command sees end-of-input.
				if payload, merr := json.Marshal(execFrame{Type: execFrameStdin}); merr == nil {
					_ = s.conn.Write(ctx, websocket.MessageText, payload)
				}
			}

			return
		}
	}
}

// DeleteWorker removes a worker record from the controller. It is deliberately not on Client: only
// `grove install --role worker` retires a worker, when it renames one.
func (c *client) DeleteWorker(ctx context.Context, name string) error {
	return c.raw.Workers().Delete(ctx, name)
}
