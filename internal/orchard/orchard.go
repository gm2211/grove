// Package orchard is grove's view of the Orchard controller: the subset of the Orchard API grove
// needs, expressed in grove's own types so the rest of the code never imports Orchard directly.
//
// The concrete implementation lives in client.go and wraps github.com/cirruslabs/orchard/pkg/client
// (our fork, github.com/gm2211/orchard, which adds ShutdownScript and TTL).
package orchard

import (
	"context"
	"io"
	"time"
)

// Worker is an Orchard worker (one per Mac).
type Worker struct {
	Name             string            `json:"name"`
	MachineID        string            `json:"machineId"`
	Arch             string            `json:"arch"`
	Runtime          string            `json:"runtime"` // tart | vetu
	Labels           map[string]string `json:"labels"`
	Resources        map[string]uint64 `json:"resources"` // org.cirruslabs.tart-vms, logical-cores, memory-mib
	LastSeen         time.Time         `json:"lastSeen"`
	Offline          bool              `json:"offline"`
	SchedulingPaused bool              `json:"schedulingPaused"`
	// Capabilities are what the worker's Orchard build advertises, e.g. "vm-endpoints" or
	// "guest-password-rotation" (see fleet.WorkerCapabilityGuestPasswordRotation).
	Capabilities []string `json:"capabilities,omitempty"`
}

// VM is an Orchard VM as observed.
type VM struct {
	Name          string            `json:"name"`
	UID           string            `json:"uid"`
	Image         string            `json:"image"`
	Status        string            `json:"status"` // pending | running | failed
	StatusMessage string            `json:"statusMessage,omitempty"`
	Worker        string            `json:"worker"`
	CPU           uint64            `json:"cpu"`
	Memory        uint64            `json:"memory"`             // MiB
	DiskSize      uint64            `json:"diskSize,omitempty"` // GiB, 0 = image default
	Labels        map[string]string `json:"labels"`
	Resources     map[string]uint64 `json:"resources"`
	RestartPolicy string            `json:"restartPolicy"`
	RestartCount  uint64            `json:"restartCount"`
	CreatedAt     time.Time         `json:"createdAt"`
	StartedAt     time.Time         `json:"startedAt,omitempty"`
	TTL           time.Duration     `json:"ttl,omitempty"`
	// StartupScript, ShutdownScript and ShutdownTimeout mirror what the VM was actually created
	// with, so fleet.Reconciler can detect drift against fleet.yaml field-by-field instead of via
	// a label (see internal/fleet/reconcile.go). Populated from v1.VM's startup_script/
	// shutdown_script/shutdown_script_timeout_seconds by vmFromV1 in client.go.
	StartupScript   string        `json:"startupScript,omitempty"`
	ShutdownScript  string        `json:"shutdownScript,omitempty"`
	ShutdownTimeout time.Duration `json:"shutdownTimeout,omitempty"`
	HostDirs        []HostDir     `json:"hostDirs,omitempty"`
	Headless        bool          `json:"headless,omitempty"`
	NoClipboard     bool          `json:"noClipboard,omitempty"`
	NoAudio         bool          `json:"noAudio,omitempty"`
	Nested          bool          `json:"nested,omitempty"`
	Bridged         string        `json:"bridged,omitempty"`
	SoftnetAllow    []string      `json:"softnetAllow,omitempty"`
	// These observed networking fields preserve Orchard policy for admission and drift checks.
	Softnet      bool     `json:"softnet,omitempty"`
	SoftnetBlock []string `json:"softnetBlock,omitempty"`
}

// HostDir is a host directory mounted into the guest through Orchard/Tart. It should only be
// populated for a deliberately trusted worker and an explicit read-only mount.
type HostDir struct {
	Name     string
	Path     string
	ReadOnly bool
}

// VMSpec is what grove asks Orchard to create.
type VMSpec struct {
	Name string
	// Worker pins this VM to a specific Orchard worker via the controller's own
	// org.cirruslabs.orchard.worker-name scheduling label (see internal/orchard/client.go
	// vmToV1). It is not part of Labels below: Labels are a pool's *additional* worker
	// selectors (see fleet.Pool.Labels), whereas Worker is grove's own placement decision and
	// always gets pinned regardless of what Labels contains.
	Worker          string
	Image           string
	CPU             uint64
	Memory          uint64 // MiB
	DiskSize        uint64 // GiB, 0 = image default
	Labels          map[string]string
	Resources       map[string]uint64
	RestartPolicy   string // Never | OnFailure
	Headless        bool
	NoClipboard     bool
	NoAudio         bool
	Nested          bool
	Bridged         string
	SoftnetAllow    []string
	Username        string
	Password        string
	StartupScript   string
	ShutdownScript  string
	ShutdownTimeout time.Duration
	TTL             time.Duration
	HostDirs        []HostDir
	// Softnet runs the VM on Tart's Softnet network instead of the default shared NAT. Softnet's
	// default policy lets the guest reach only public IPv4 addresses and its host Mac;
	// SoftnetBlock adds block rules on top, e.g. "out @host" to refuse connections the guest
	// opens to its host while still letting the host's Orchard worker SSH in. Isolated pools
	// also block "out 0.0.0.0/0", allowing no guest-initiated traffic. Maps to v1.VM's
	// netSoftnet/netSoftnetBlock, which Tart passes to softnet as --net-softnet-block.
	Softnet      bool
	SoftnetBlock []string
}

// ExecOptions controls a remote command.
type ExecOptions struct {
	// ExpectedUID must identify the incarnation the caller authorized.
	ExpectedUID string
	// Session lets a caller reattach to a still-running exec after a disconnect.
	Session string
	// Stdin, when set, is copied to the command's standard input; its EOF closes that input, so
	// a command such as `tar -x` sees the end of the stream and exits.
	Stdin io.Reader
	// Stderr, when set, receives the command's standard error, and Output then carries standard
	// output alone. Nil keeps both streams combined in Output.
	Stderr io.Writer
	TTY    bool
	// Wait is how long to wait for the VM to become ready before failing.
	Wait time.Duration
}

// ExecSession is a running command inside a VM.
type ExecSession interface {
	// Output streams combined stdout/stderr (stdout alone when ExecOptions.Stderr is set) until
	// the command exits.
	Output() io.Reader
	// Wait blocks until exit and returns the exit code.
	Wait(ctx context.Context) (int, error)
	Close() error
}

// Client is the seam between grove and Orchard.
type Client interface {
	ListWorkers(ctx context.Context) ([]Worker, error)
	PauseWorker(ctx context.Context, name string) error
	ResumeWorker(ctx context.Context, name string) error

	ListVMs(ctx context.Context) ([]VM, error)
	GetVM(ctx context.Context, name string) (*VM, error)
	CreateVM(ctx context.Context, spec VMSpec) (*VM, error)
	DeleteVM(ctx context.Context, name, expectedUID string) error

	Exec(ctx context.Context, vm string, command []string, opts ExecOptions) (ExecSession, error)

	// Ping verifies the controller is reachable and the token is valid.
	Ping(ctx context.Context) error
}
