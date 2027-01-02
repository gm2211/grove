// Package sandbox runs grove jobs inside sealed VMs: VMs of a fleet.yaml pool with
// `network: isolated`, which can reach the public internet and nothing at home (not the host Mac,
// the LAN, the tailnet, Nomad, Orchard or the artifact store).
//
// Because such a VM can't reach home, it runs no Nomad client and holds no credential that works
// against home. Instead every exchange is opened from home: a `grove sandbox run` process (one per
// job, placed by Nomad on the control plane's own client, see nomad/jobs/sandbox.nomad.hcl) fetches
// the repository on the control plane, picks a sealed VM with a free slot, pushes the repository
// and script into a fresh container there through Orchard's exec channel, starts it (the container
// checks out the job's ref itself), follows its logs, polls it for liveness, and pulls its
// artifacts and exit status back out.
//
// A macOS guest has no container runtime, so a sealed macOS pool's job runs as a plain process
// tree of the VM's unprivileged job user (fleet.MacOSJobUser) in a fresh run directory instead
// (see macos.go), and every such VM is used for one job only: the runner deletes it through
// Orchard once the job is over, and the fleet reconciler recreates it from the image.
//
// The clone token and the artifact store's keys stay on the control plane; the job sees the
// checkout, its script and the caller's environment (minus GH_TOKEN/GIT_TOKEN, which only ever
// served the clone).
package sandbox

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/gm2211/grove/internal/dispatch"
)

// Kinds, matching dispatch.Kind.
const (
	KindBuild = "build"
	KindAgent = "agent"
	KindShell = "shell"
)

// Exit codes Run returns besides the job's own.
const (
	// ExitTimedOut matches the regular job templates: internal/dispatch maps 124 to Job.TimedOut.
	ExitTimedOut = 124
	// ExitLost means the job's sealed VM stopped answering (deleted, recycled under it, or its
	// worker went away); internal/dispatch reports it as StatusLost for sealed pools. A job script
	// that itself exits 125 is reported as 1, so the code stays unambiguous.
	ExitLost = 125
	// ExitSetup means grove couldn't start the job: a bad request, or the container couldn't be
	// created (an image that doesn't exist, say).
	ExitSetup = 1
)

// Guest operating systems a sealed pool's VMs run (Request.OS): Runner drives a Linux VM's jobs in
// docker containers and a macOS VM's as plain processes of its unprivileged job user.
const (
	OSLinux  = "linux"
	OSDarwin = "darwin"
)

// DefaultTimeout applies when a job sets none, matching the regular templates'
// `${NOMAD_META_timeout_seconds:-3600}`.
const DefaultTimeout = time.Hour

// Request is one job for Runner.Run, assembled by `grove sandbox run` from the Nomad dispatch.
type Request struct {
	Kind    string
	Pool    string
	AllocID string
	// OS is the pool's guest OS: OSLinux (or "") or OSDarwin.
	OS string
	// Image is the container image the job runs in (the pool's runner image). A macOS job runs in
	// no container; its Image is only validated.
	Image string
	// CPU (MHz) and Memory (MiB) size the job's container, like the regular templates' resources
	// block. Zero leaves it unlimited. A macOS job has its VM to itself and ignores them.
	CPU    int
	Memory int

	Repo string
	Ref  string
	// CloneToken is the control plane's armed private-repo credential, from the dispatch payload.
	CloneToken string
	// Env is the job's environment: the caller's env (dispatch meta env_json) and the job's named
	// secrets (from the payload, see ParsePayload). It reaches the VM only inside the bundle the
	// runner streams in (env.sh), never argv, a log or a file on the control plane.
	Env     map[string]string
	Script  string
	Timeout time.Duration
	// ArtifactPrefix is where a build job's ./artifacts/** land in the artifact store.
	ArtifactPrefix string
	// JobID is the grove job this is; it names the job's attempt record. Empty records nothing.
	JobID string
	// RetryLost reruns the job in another VM when its VM is lost, up to dispatch.MaxAttempts runs
	// in all, and stops it for good once it was lost on dispatch.QuarantineMachines different
	// machines.
	RetryLost bool
	// Private, when set, makes this a private job (see private.go): it replaces Script and Env.
	Private *PrivateRun
}

var (
	allocIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,63}$`)
	poolRE    = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
	imageRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._\-/:@+]{0,511}$`)
	envKeyRE  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// validate checks everything Run interpolates into commands it runs inside the VM.
func (r Request) validate() error {
	switch r.Kind {
	case KindBuild, KindAgent, KindShell:
	default:
		return fmt.Errorf("unknown job kind %q", r.Kind)
	}
	switch r.OS {
	case "", OSLinux, OSDarwin:
	default:
		return fmt.Errorf("unknown guest OS %q", r.OS)
	}
	if !poolRE.MatchString(r.Pool) {
		return fmt.Errorf("invalid pool name %q", r.Pool)
	}
	if !allocIDRE.MatchString(r.AllocID) {
		return fmt.Errorf("invalid allocation id %q", r.AllocID)
	}
	if !imageRE.MatchString(r.Image) {
		return fmt.Errorf("invalid image %q", r.Image)
	}
	if r.CPU < 0 || r.Memory < 0 {
		return fmt.Errorf("negative resources")
	}
	if r.Private != nil {
		return r.validatePrivate()
	}
	return nil
}

func (r Request) timeout() time.Duration {
	if r.Timeout > 0 {
		return r.Timeout
	}
	return DefaultTimeout
}

// containerName is unique per Nomad allocation, so a job never collides with another one in the
// same VM.
func (r Request) containerName() string { return "grove-" + r.AllocID }

// cloneCredentialEnv lists the env variables grove treats as clone credentials (see the regular
// templates' source task). In a sealed pool they serve the control plane's clone and never enter
// the VM.
var cloneCredentialEnv = []string{"GH_TOKEN", "GIT_TOKEN"}

// ParsePayload splits a Nomad dispatch payload into the clone token, the job's named secrets and
// the caller's script (the forms are in internal/dispatch payload.go). A sealed pool has no
// "source" task: `grove sandbox run` is the payload's only reader, on the control plane, and the
// secrets go on into the job's environment in the VM with the rest of Request.Env (push), never
// through dispatch meta. A payload whose secrets can't be read is an error.
func ParsePayload(kind string, payload []byte) (token string, secrets map[string]string, script string, err error) {
	p, err := dispatch.DecodePayload(kind, payload)
	if err != nil {
		return "", nil, "", err
	}
	return p.CloneToken, p.Secrets, p.Script, nil
}

// ApplyPayload fills r from the job's dispatch payload: the clone token, the script, and the
// job's named secrets, which join r.Env in memory (a secret's name is never also a caller's env
// key or a credential's, see dispatch's validation). Call it after setting r.Kind and r.Env.
func (r *Request) ApplyPayload(payload []byte) error {
	token, secrets, script, err := ParsePayload(r.Kind, payload)
	if err != nil {
		return err
	}
	r.CloneToken, r.Script = token, script
	if len(secrets) > 0 && r.Env == nil {
		r.Env = make(map[string]string, len(secrets))
	}
	for name, value := range secrets {
		r.Env[name] = value
	}
	return nil
}

// shQuote wraps s in single quotes for a POSIX shell.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
