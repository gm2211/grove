// Package server is grove's HTTP API (/api/v1/…) plus the embedded web UI (mounted at "/").
// See ARCHITECTURE.md → "grove HTTP API (v1)".
package server

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/gm2211/grove/internal/compute"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gm2211/grove/internal/artifacts"
	"github.com/gm2211/grove/internal/cutoff"
	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/gitauth"
	"github.com/gm2211/grove/internal/nomad"
	"github.com/gm2211/grove/internal/orchard"
	"github.com/gm2211/grove/internal/privatejob"
	"github.com/gm2211/grove/internal/registryauth"
	"github.com/gm2211/grove/internal/secrets"
	"github.com/gm2211/grove/internal/snooze"
)

// Options configures the grove HTTP server.
type Options struct {
	// Token is the Bearer token clients must present under /api/v1. With no Token, AccessStore or
	// Tailscale configured, /api/v1 refuses every request (see InsecureNoAuth).
	Token string
	// AccessStore authenticates revocable per-device credentials. Token remains the
	// control-plane operator credential and always has full access.
	AccessStore *AccessStore
	// Tailscale, when non-nil, authenticates requests that carry no Authorization header by the
	// caller's Tailscale identity (see internal/tsauth). Bearer tokens keep working beside it.
	Tailscale PeerAuthenticator
	// TrustWorkerHosts lets an Orchard worker's own Mac authenticate by Tailscale identity. Off,
	// such a peer is refused: its shared-pool jobs reach grove through its NAT and would carry
	// the same identity (see workerHosts).
	TrustWorkerHosts bool
	// InsecureNoAuth treats every caller as the operator when no Token, AccessStore or Tailscale
	// is configured. Only tests set it: a server with nothing configured otherwise refuses
	// /api/v1 instead of quietly running open, so a misconfigured or relocated control plane fails
	// closed. `grove serve` never sets it.
	InsecureNoAuth bool
	// Secrets holds the operator-managed named secrets jobs may request (JobRequest.Secrets). The
	// same store is the dispatch service's resolver. Nil means no job can request one.
	Secrets *secrets.Store
	// GitAuth holds the optional, operator-armed credential for cloning PRIVATE repositories.
	// Nil (or armed-never) means jobs can only source public repos. The same store is handed to
	// the dispatch service as its RepoAuth, so arming it here takes effect on the next dispatch
	// with no restart — see internal/gitauth and internal/cli/serve.go.
	GitAuth *gitauth.Store
	// RegistryAuth holds the optional, operator-armed credential for pulling job images from a
	// private registry. The fleet reconciler and the dispatch service read the same store, so
	// arming it here takes effect on their next tick/submit — see internal/registryauth.
	RegistryAuth *registryauth.Store
	// WorkerVMImages names the VM images (Pool.Image) of every pool that selects worker, for
	// GET /broker/entries?vmImagePull=1. Nil means no worker is handed a registry login.
	WorkerVMImages func(ctx context.Context, worker string) ([]string, error)
	// BrokerCAs records, from each worker's broker sync (BrokerCAMadeHeader), when that broker
	// made the CA it serves, for the fleet reconciler to rebuild VMs that trust an older one. Nil
	// ignores the header.
	BrokerCAs *fleet.BrokerCAs
	// VMFirewalls records, from each worker's broker sync (GroveVMFirewallHeader), whether that
	// Mac's VM firewall is loaded, for the fleet reconciler to keep shared VMs off one without.
	// Nil ignores the header.
	VMFirewalls *fleet.VMFirewalls
	// HostLoads records, from the same syncs (GroveHostLoadHeader), which workers' Macs are
	// overloaded, for the fleet reconciler and GET /fleet. Nil records nothing.
	HostLoads *fleet.HostLoads
	// Rejoins records a worker's request (WorkerRequestHeader) to have its not-joined VMs rebuilt,
	// for the fleet reconciler to act on. Nil answers every request as not accepted.
	Rejoins *fleet.RejoinRequests
	// NomadProbe runs the test job a worker asks for (WorkerRequestHeader `probe=`). Nil answers
	// every such request as refused.
	NomadProbe NomadProber
	// Rollout says which grove a machine may update to by itself (internal/rollout). Nil: any.
	Rollout GroveRollout
	// JobCheck is what the control plane's test jobs say about a worker's grove version
	// (nomadprobe.Watch.Verdict). Nil: nothing.
	JobCheck func(worker, version string) string
	// JobChecks lists the workers on which the control plane's scheduled test job keeps failing
	// (nomadprobe.Watch.Problems). Nil when nothing checks.
	JobChecks func() []fleet.Problem
	// SSHProbe tries `tailscale ssh` to a worker when it asks (WorkerRequestHeader `ssh=`) and
	// keeps the latest verdict for GET /fleet. Nil answers every such request as unavailable.
	SSHProbe SSHProber
	// Pauses records why each worker is paused (snooze, operator, health). Nil disables
	// snoozing (POST /workers/{name}/snooze answers 503) and leaves pause/resume as plain Orchard
	// calls. `grove serve` hands the same store to the expiry loop and the health monitor.
	Pauses *snooze.Store
	// Logger receives structured request/lifecycle logs. Defaults to slog.Default().
	Logger *slog.Logger
	// RecyclePollInterval controls how often POST /vms/{name}/recycle polls Nomad while waiting
	// for the drained node's allocations to reach zero. Defaults to 5s; tests shrink this.
	RecyclePollInterval time.Duration
	// Version is a caller-supplied build version string reported by GET /healthz. Empty is fine.
	Version string
	// SelfUpdate is `grove serve`'s own self-update: its line in GET /fleet, and what
	// POST /fleet/update nudges. Nil leaves both out.
	SelfUpdate SelfUpdater
	// TailscaleUpdate is `grove serve`'s own Tailscale reporter and updater: the control plane's
	// tailscale line in GET /fleet, and what POST /fleet/tailscale/update nudges. Nil leaves both out.
	TailscaleUpdate TailscaleUpdater
	// Cutoff is the emergency cutoff record (internal/cutoff). Nil disables POST
	// /emergency/cutoff (503) and nothing is ever treated as cut off.
	Cutoff *cutoff.Store
	// Compute lists where GPU jobs can run, for GET /compute (the same function dispatch ranks to
	// place GPU jobs). Nil answers 503.
	Compute func(ctx context.Context) ([]compute.Offer, error)
	// GPUNodes hands approved GPU nodes their Nomad identity (*fleet.GPUNodeEnroller). Nil: no
	// GPU node gets one.
	GPUNodes GPUNodeEnroller
	// CloudNodes is the control plane's tunnels to cloud nodes (internal/cloudnode): the emergency
	// cutoff closes them all and marks every node severed. Nil: there are none.
	CloudNodes CloudNodeSeverer
	// PrivateKeys holds private jobs' keys and sealed input until their runner takes them (POST
	// /private/take). `grove serve` hands the same store to the dispatch service. Nil: no private
	// jobs.
	PrivateKeys          *privatejob.Keys
	ControllerURL        string
	ServerURL            string
	IssueWorkerBootstrap func(context.Context, string) (string, error)
}

// Server implements http.Handler for grove's HTTP API + embedded UI.
type Server struct {
	orchard   orchard.Client
	nomad     nomad.Client
	dispatch  dispatch.Service
	artifacts artifacts.Client
	opts      Options
	log       *slog.Logger
	// startedAt is when this server was built; GET /fleet reports it (FleetResponse.ServingSince)
	// so a client can tell "no worker has reported since a restart" from "too old to report".
	startedAt time.Time

	workerHosts *workerHosts
	// keychainUnlocks holds passwords typed into the panel until their worker's broker collects them
	// (handlers_keychain.go). Memory only.
	keychainUnlocks *keychainUnlocks
	// workerGroves holds each worker's reported grove version and pending update request
	// (handlers_update.go). Memory only.
	workerGroves *workerGroves
	ownerOrders  ownerOrders
	// workerTailscales holds each worker's reported Tailscale and pending update request
	// (handlers_tailscale.go). Memory only.
	workerTailscales *workerTailscales
	// brokerPolls is when each worker's bound broker credential last polled (joinReplaces).
	brokerPolls *brokerPolls
	// rejoinAnswers keeps each worker's last few answered rejoin request ids.
	rejoinAnswers *rejoinAnswers
	// gpuReports is what each GPU node last said about its GPU (handlers_gpunode.go). Memory only.
	gpuReports *gpuReports
	// live is every authenticated request in flight, for an emergency cutoff to end (live.go).
	live liveRequests
	// token is the operator token in force: Options.Token at start, then whatever
	// SetOperatorToken last set (`grove token rotate`, picked up on SIGHUP).
	token atomic.Pointer[string]
	// unboundBrokerWarned remembers which unbound (pre-binding) broker credentials have had
	// their one warning (brokerPeerAllowed).
	unboundBrokerWarned sync.Map
	handler             http.Handler

	// recycleDone, if non-nil, receives the vm name every time a background recycle finishes
	// deleting a VM. Only set by tests, to synchronize on the async recycle flow.
	recycleDone chan string

	// fleetReconcile is the published state of `grove serve`'s background fleet reconciler loop
	// (see internal/cli/serve.go). Always non-nil — a server with no fleet configured just never
	// gets SetEnabled/Report called on it, so GET /fleet/reconcile reports {enabled: false}.
	fleetReconcile *FleetReconcileStatus
	// jobsRunning is the last look at which Macs run jobs, for the broker polls.
	jobsRunning jobsRunning
	joins       *joinStore
}

// FleetReconcile returns the Server's fleet-reconciler status sink. `grove serve` calls
// SetEnabled/Report on it from its background reconcile loop; GET /fleet/reconcile and the
// "reconcile" field of GET /fleet read it back.
func (s *Server) FleetReconcile() *FleetReconcileStatus {
	return s.fleetReconcile
}

// New builds a Server wired to the given Orchard/Nomad clients, dispatch service and artifact
// store client. ac may be nil — GET /jobs/{id}/artifacts/{path} then returns 404, and
// dispatch.Job.Artifacts is simply never populated (see dispatch.Options.Artifacts).
func New(oc orchard.Client, nc nomad.Client, ds dispatch.Service, ac artifacts.Client, opts Options) *Server {
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	if opts.Token == "" && opts.AccessStore == nil && opts.Tailscale == nil {
		if opts.InsecureNoAuth {
			log.Warn("grove server: InsecureNoAuth — /api/v1 is UNAUTHENTICATED")
		} else {
			log.Error("grove server: no authentication configured — /api/v1 refuses every request; use `grove config set server.token -`")
		}
	}
	if opts.RecyclePollInterval <= 0 {
		opts.RecyclePollInterval = 5 * time.Second
	}
	s := &Server{
		startedAt:        time.Now(),
		orchard:          oc,
		nomad:            nc,
		dispatch:         ds,
		artifacts:        ac,
		opts:             opts,
		log:              log,
		fleetReconcile:   &FleetReconcileStatus{},
		gpuReports:       &gpuReports{m: map[string]gpuReport{}},
		joins:            newJoinStore(),
		workerHosts:      &workerHosts{},
		keychainUnlocks:  &keychainUnlocks{},
		workerGroves:     &workerGroves{},
		workerTailscales: &workerTailscales{},
		brokerPolls:      &brokerPolls{},
		rejoinAnswers:    &rejoinAnswers{},
	}
	s.token.Store(&opts.Token)
	s.handler = s.routes()
	return s
}

// operatorToken is the operator bearer token in force; "" when none is configured.
func (s *Server) operatorToken() string {
	if t := s.token.Load(); t != nil {
		return *t
	}
	return ""
}

// SetOperatorToken replaces the operator bearer token on a running server: the previous one
// stops authenticating with the next request. It is how `grove serve` takes up a rotated
// server.token without a restart (which would drop every job's in-memory broker entries). An
// empty token is refused: a reload must never be the thing that leaves /api/v1 with one
// credential fewer than the operator meant.
func (s *Server) SetOperatorToken(token string) error {
	if token == "" {
		return errors.New("refusing to replace the operator token with an empty one")
	}
	s.token.Store(&token)
	return nil
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

func (s *Server) routes() http.Handler {
	api := http.NewServeMux()
	api.HandleFunc("GET /fleet", s.handleFleet)
	api.HandleFunc("GET /fleet/reconcile", s.handleFleetReconcile)
	api.HandleFunc("GET /fleet/rollout", s.handleFleetRollout)
	api.HandleFunc("POST /vms/{name}/recycle", s.handleRecycleVM)
	api.HandleFunc("POST /workers/{name}/pause", s.handleWorkerPause)
	api.HandleFunc("POST /workers/{name}/resume", s.handleWorkerResume)
	api.HandleFunc("POST /workers/{name}/snooze", s.handleWorkerSnooze)
	api.HandleFunc("GET /workers/{name}/snooze", s.handleGetWorkerSnooze)
	api.HandleFunc("POST /workers/{name}/wake", s.handleWorkerWake)
	api.HandleFunc("GET /jobs", s.handleListJobs)
	api.HandleFunc("POST /jobs", s.handleSubmitJob)
	api.HandleFunc("GET /jobs/{id}", s.handleGetJob)
	api.HandleFunc("DELETE /jobs/{id}", s.handleCancelJob)
	api.HandleFunc("POST /jobs/{id}/cancel", s.handleCancelJob)
	api.HandleFunc("PUT /jobs/{id}/credentials", s.handleUpdateJobCredentials)
	api.HandleFunc("GET /jobs/{id}/logs", s.handleJobLogs)
	api.HandleFunc("GET /jobs/{id}/artifacts/{path...}", s.handleGetArtifact)
	api.HandleFunc("GET /healthz", s.handleHealthz)
	api.HandleFunc("GET /compute", s.handleCompute)
	api.HandleFunc("POST /join/requests", s.handleCreateJoinRequest)
	api.HandleFunc("GET /join/requests/{id}", s.handlePollJoinRequest)
	api.HandleFunc("GET /join/pending", s.handleListPendingJoins)
	api.HandleFunc("POST /join/approve/{code}", s.handleApproveJoinRequest)
	api.HandleFunc("POST /join/deny/{code}", s.handleDenyJoinRequest)
	api.HandleFunc("GET /access/devices", s.handleListDevices)
	api.HandleFunc("POST /access/devices", s.handleIssueDevice)
	api.HandleFunc("DELETE /access/devices/{id}", s.handleRevokeDevice)
	api.HandleFunc("GET /whoami", s.handleWhoAmI)
	api.HandleFunc("GET /secrets", s.handleListSecrets)
	api.HandleFunc("PUT /secrets/{name}", s.handlePutSecret)
	api.HandleFunc("DELETE /secrets/{name}", s.handleDeleteSecret)
	api.HandleFunc("GET /github/sourcing", s.handleGitHubSourcing)
	api.HandleFunc("PUT /github/sourcing", s.handleEnableGitHubSourcing)
	api.HandleFunc("DELETE /github/sourcing", s.handleDisableGitHubSourcing)
	api.HandleFunc("GET /registry/pull", s.handleRegistryPull)
	api.HandleFunc("PUT /registry/pull", s.handleEnableRegistryPull)
	api.HandleFunc("PATCH /registry/pull", s.handleRegistryPullScope)
	api.HandleFunc("DELETE /registry/pull", s.handleDisableRegistryPull)
	api.HandleFunc("GET /broker/entries", s.handleBrokerEntries)
	api.HandleFunc("POST /workers/{name}/unlock-keychain", s.handleQueueKeychainUnlock)
	api.HandleFunc("GET /workers/{name}/unlock-keychain", s.handleKeychainUnlockStatus)
	api.HandleFunc("POST /workers/{name}/update", s.handleWorkerUpdate)
	api.HandleFunc("POST /workers/{name}/owner-order", s.handleOwnerOrder)
	api.HandleFunc("POST /fleet/update", s.handleFleetUpdate)
	api.HandleFunc("POST /workers/{name}/tailscale/update", s.handleWorkerTailscaleUpdate)
	api.HandleFunc("POST /fleet/tailscale/update", s.handleFleetTailscaleUpdate)
	api.HandleFunc("GET /emergency/cutoff", s.handleCutoffStatus)
	api.HandleFunc("POST /emergency/cutoff", s.handleEngageCutoff)
	api.HandleFunc("POST /private/take", s.handlePrivateTake)

	root := http.NewServeMux()
	root.Handle("/api/v1/", http.StripPrefix("/api/v1", s.withMiddleware(api)))
	// Before the SPA catch-all: these two are the one part of grove a machine with no
	// credential and no prior knowledge has to be able to read.
	root.HandleFunc("GET "+joinPagePath, s.handleJoinPage)
	root.HandleFunc("GET "+joinPagePath+"/qr.svg", s.handleJoinQR)
	root.Handle("/", UIHandler())
	return root
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		s.log.Error("write json response failed", "err", err)
	}
}

func (s *Server) writeError(w http.ResponseWriter, status int, err error) {
	s.log.Error("request failed", "status", status, "err", err)
	http.Error(w, err.Error(), status)
}

// Request-body limits for the handlers that decode JSON. Every such handler reads through
// http.MaxBytesReader, so no caller can make the control plane buffer an unbounded body.
const (
	// maxJobBody bounds POST /jobs. A job's script travels as a Nomad dispatch payload, which
	// Nomad itself caps at 16 KiB, so 1 MiB leaves ample room for the script plus env, meta,
	// credentials and toolchain around it without ever being the limit a real job hits.
	maxJobBody = 1 << 20
	// maxCredentialsBody bounds PUT /jobs/{id}/credentials: a handful of tokens.
	maxCredentialsBody = 64 << 10
	// maxSmallBody bounds the bodies that are a name and a few short fields.
	maxSmallBody = 16 << 10
)
