package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/gm2211/grove/internal/artifacts"
	"github.com/gm2211/grove/internal/broker"
	"github.com/gm2211/grove/internal/compute"
	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/cutoff"
	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/gitauth"
	"github.com/gm2211/grove/internal/health"
	"github.com/gm2211/grove/internal/install"
	"github.com/gm2211/grove/internal/localsock"
	"github.com/gm2211/grove/internal/nomad"
	"github.com/gm2211/grove/internal/nomadprobe"
	"github.com/gm2211/grove/internal/orchard"
	"github.com/gm2211/grove/internal/privatejob"
	"github.com/gm2211/grove/internal/registryauth"
	"github.com/gm2211/grove/internal/rollout"
	"github.com/gm2211/grove/internal/sandbox"
	"github.com/gm2211/grove/internal/secrets"
	"github.com/gm2211/grove/internal/server"
	"github.com/gm2211/grove/internal/snooze"
	"github.com/gm2211/grove/internal/sshprobe"
	"github.com/gm2211/grove/internal/tsauth"
	"github.com/gm2211/grove/internal/wire"
)

// defaultFleetReconcileInterval is `grove serve`'s default tick for its background fleet
// reconciler loop (see runFleetReconciler) — the same cadence `grove fleet watch` defaults to.
const defaultFleetReconcileInterval = 30 * time.Second

func init() {
	var listen string
	var fleetReconcileInterval time.Duration
	var noFleetReconcile bool
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the grove control-plane HTTP API + embedded UI.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runServe(cmd.Context(), listen, fleetReconcileInterval, noFleetReconcile)
		},
	}
	cmd.Flags().StringVar(&listen, "listen", "", "listen address, e.g. 0.0.0.0:6120 (default: server.listen from config, else 127.0.0.1:6120)")
	cmd.Flags().DurationVar(&fleetReconcileInterval, "fleet-reconcile-interval", defaultFleetReconcileInterval,
		"how often to reconcile Orchard against fleet.yaml (recreates TTL-recycled VMs; see ARCHITECTURE.md -> Recycling/hygiene)")
	cmd.Flags().BoolVar(&noFleetReconcile, "no-fleet-reconcile", false,
		"disable the fleet reconciler loop (TTL-recycled VMs will NOT be recreated automatically)")
	Root.AddCommand(cmd)
}

func runServe(ctx context.Context, listen string, fleetReconcileInterval time.Duration, noFleetReconcile bool) error {
	credentials := broker.NewRegistry(0)
	if err := takeOver(credentials); err != nil {
		slog.Error("serve: the previous grove's job credentials are lost; jobs that still need one fail", "err", err)
	}
	cfg, cfgPath, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	addr := listen
	if addr == "" {
		addr = cfg.Server.Listen
	}
	if addr == "" {
		addr = "127.0.0.1:6120"
	}
	if err := tsauth.CheckListen(ctx, addr, nil); err != nil {
		return fmt.Errorf("%w (set server.listen in config.yaml, e.g. `grove config set server.listen <tailnet-ip>:6120`)", err)
	}

	oc, err := wire.NewOrchardClient(cfg.Orchard)
	if err != nil {
		return fmt.Errorf("orchard client: %w", err)
	}
	nc, err := wire.NewNomadClient(cfg.Nomad)
	if err != nil {
		return fmt.Errorf("nomad client: %w", err)
	}

	if legacy := cfg.Artifacts.LegacyKeys(); len(legacy) > 0 {
		slog.Warn("serve: ignoring legacy S3/MinIO artifact settings; artifacts are kept on this machine's disk now (re-run `grove install --role control-plane` to remove them)", "keys", legacy)
	}
	ac, err := wire.NewArtifactsClient(cfg.Artifacts)
	if err != nil {
		if errors.Is(err, artifacts.ErrNotConfigured) {
			slog.Info("serve: no artifact store directory; job artifact download/listing is disabled", "err", err)
			ac = nil
		} else {
			return fmt.Errorf("artifact store: %w", err)
		}
	}

	// An older grove's untouched starter fleet kept one macOS VM up on every Mac; today's scales
	// both pools to zero. An edited fleet.yaml is never touched.
	if moved, err := install.MigrateStarterFleet(ctx, cfg.Fleet); err != nil {
		slog.Warn("serve: could not move the starter fleet's macos pool to scale to zero", "fleet", cfg.Fleet, "err", err)
	} else if moved {
		slog.Info("serve: starter fleet's macos pool now scales to zero (minPerWorker 0, maxPerWorker 1)", "fleet", cfg.Fleet)
	}

	pools, perr := poolConfigs(cfg)
	if perr != nil {
		slog.Warn("serve: could not determine pools for EnsureJobs; skipping job registration", "config", cfgPath, "err", perr)
	} else if len(pools) == 0 {
		slog.Warn("serve: no pools found in fleet spec; no parameterized jobs registered", "fleet", cfg.Fleet)
	}

	// The private-repo credential store is shared by value-of-pointer between dispatch (which
	// reads it on every submit) and the HTTP API (which arms and disarms it), so `grove github
	// enable` takes effect on the very next job with no restart. It starts disarmed: a fresh
	// control plane clones public repositories only.
	gitAuthStore, err := gitauth.NewStore(filepath.Join(filepath.Dir(cfgPath), "github.json"))
	if err != nil {
		return fmt.Errorf("private-repo credential store: %w", err)
	}

	// The registry pull credential: one store shared by dispatch (tag resolution), the HTTP API
	// (where the operator arms it) and the fleet reconciler (which writes it into the VMs).
	registryStore, err := registryauth.NewStore(filepath.Join(filepath.Dir(cfgPath), "registry-pull.json"))
	if err != nil {
		return fmt.Errorf("registry pull credential store: %w", err)
	}

	// Named job secrets: like the private-repo credential, one store shared by dispatch (which
	// resolves names on submit) and the HTTP API (where the operator sets them and where each
	// caller's right to name one is checked).
	secretStore, err := secrets.NewStore(filepath.Join(filepath.Dir(cfgPath), "secrets.json"))
	if err != nil {
		return fmt.Errorf("named secret store: %w", err)
	}

	poolHealth := &fleet.PoolHealth{}
	// Where GPU jobs can run, read fresh from fleet.yaml and Orchard each time: Submit ranks it to
	// place a GPU job, GET /compute shows it. It lists workers through the cutoff gate (set below,
	// before anything is served), so a severed Mac's GPU is never offered.
	var computeWorkers orchard.Client = oc
	// GPU nodes, as the HTTP server last heard from them (set once it exists).
	gpuNodes := func() []fleet.GPUNode { return nil }
	computeOffers := func(ctx context.Context) ([]compute.Offer, error) {
		spec, err := fleet.Load(cfg.Fleet)
		if err != nil {
			return nil, err
		}
		workers, err := computeWorkers.ListWorkers(ctx)
		if err != nil {
			return nil, err
		}
		return spec.ComputeOffers(workers, gpuNodes()), nil
	}
	// One key store for private jobs, held in memory only: dispatch puts each job's key and input
	// in it, and POST /private/take hands them to the job's runner once.
	privateKeys := privatejob.NewKeys()
	ds, err := dispatch.New(nc, dispatch.Options{PrivateKeys: privateKeys, CredentialEntries: credentials, PoolHealth: poolHealth, Compute: computeOffers, Artifacts: ac, ArtifactRetention: cfg.Artifacts.Retention, Pools: pools, RepoAuth: gitAuthStore, Secrets: secretStore,
		ImageResolver: &registryauth.Resolver{Store: registryStore}, AllowedImages: allowedImages(cfg.Fleet)})
	if err != nil {
		return fmt.Errorf("dispatch service: %w", err)
	}

	if len(pools) > 0 {
		if err := dispatch.EnsureJobs(ctx, nc, pools); err != nil {
			slog.Warn("serve: EnsureJobs failed; continuing to serve anyway", "err", err)
		}
	}

	// Periodically reconcile every non-terminal job's status against Nomad, so an orphaned job
	// (its dispatched Nomad job 404s — e.g. a dev Nomad agent restarted with its data dir wiped) or
	// one stuck pending past dispatch.Options.PendingTimeout gets marked lost even if nothing polls
	// it via Get/List in the meantime. Runs for the life of the process; a failed tick is logged by
	// RunReconciler itself and doesn't stop the sweep.
	go func() {
		if err := ds.RunReconciler(ctx, dispatch.DefaultReconcileInterval); err != nil && !errors.Is(err, context.Canceled) {
			slog.Warn("serve: job reconciler sweep stopped", "err", err)
		}
	}()

	// Rebuild a sealed VM that keeps losing jobs, and stop sending work to a Mac whose VMs keep
	// losing them, from the attempt records the job drivers keep (see internal/health).
	pauseStore, err := snooze.NewStore(filepath.Join(filepath.Dir(cfgPath), "pauses.json"))
	if err != nil {
		return fmt.Errorf("worker pause store: %w", err)
	}
	poolHealth.Pauses = pauseStore
	// A snooze ends by itself: clear its reason when it lapses (resuming the worker only if no
	// other reason remains) and re-apply the pause if Orchard lost it. Runs now and every tick.
	// The emergency cutoff's record (internal/cutoff): everything below that acts on workers on
	// its own (snooze expiry, the health monitor, the fleet reconciler) goes through the gate, so
	// a worker the cutoff severed is never resumed, given a VM or enrolled until it joins again.
	cutoffStore, err := cutoff.Open(filepath.Join(filepath.Dir(cfgPath), "cutoff.json"))
	if err != nil {
		return fmt.Errorf("emergency cutoff record: %w", err)
	}
	if st := cutoffStore.Status(); st.Engaged() {
		slog.Warn("serve: an emergency cutoff is in force; severed workers stay out until each runs `grove setup` and its join is approved", "engagedAt", st.EngagedAt)
	}
	gated := cutoff.Gate(oc, cutoffStore)
	computeWorkers = gated
	expirer := &snooze.Expirer{Store: pauseStore, Orchard: gated}
	go func() {
		tick := func() {
			if err := expirer.Tick(ctx); err != nil {
				slog.Warn("serve: snooze expiry pass failed", "err", err)
			}
		}
		tick()
		t := time.NewTicker(dispatch.DefaultReconcileInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				tick()
			}
		}
	}()
	monitor := &health.Monitor{Jobs: ds, Orchard: gated, Pauses: pauseStore}
	go func() {
		if err := monitor.Run(ctx, dispatch.DefaultReconcileInterval); err != nil && !errors.Is(err, context.Canceled) {
			slog.Warn("serve: machine health monitor stopped", "err", err)
		}
	}()

	selfUpdate := newSelfUpdateState()
	tailscaleSelf := newTailscaleState()
	serverOpts := server.Options{
		Token: cfg.Server.Token, Version: Version, SelfUpdate: selfUpdate, TailscaleUpdate: tailscaleSelf,
		ControllerURL: cfg.Orchard.URL, ServerURL: cfg.Server.URL,
		GitAuth: gitAuthStore, RegistryAuth: registryStore, Secrets: secretStore, Pauses: pauseStore, PrivateKeys: privateKeys,
		Cutoff: cutoffStore, Compute: computeOffers,
	}
	// One record of each worker broker's CA, written by its syncs and read by the reconciler.
	brokerCAs := &fleet.BrokerCAs{}
	serverOpts.BrokerCAs = brokerCAs
	vmFirewalls := &fleet.VMFirewalls{}
	serverOpts.VMFirewalls = vmFirewalls
	hostLoads := &fleet.HostLoads{}
	serverOpts.HostLoads = hostLoads
	rejoins := &fleet.RejoinRequests{}
	serverOpts.Rejoins = rejoins
	var jobChecks *nomadprobe.Watch
	var order *rollout.Rollout
	if prober := newNomadProber(cfg, nc, gated, cutoffStore); prober != nil {
		serverOpts.NomadProbe = prober // never a typed nil in the interface
		jobChecks = &nomadprobe.Watch{Prober: prober, Workers: func(ctx context.Context) ([]orchard.Worker, error) {
			return workersWithVMs(ctx, cfg.Fleet, gated, hostLoads)
		}}
		serverOpts.JobChecks = jobChecks.Problems
		runner := install.ExecRunner{}
		order = &rollout.Rollout{
			Latest:  func(ctx context.Context) (string, error) { return install.LatestGroveRelease(ctx, runner) },
			Workers: jobChecks.Workers,
			Own:     install.InstalledWorkerName(install.Options{}),
		}
		serverOpts.Rollout = order
		serverOpts.JobCheck = jobChecks.Verdict
	}
	serverOpts.SSHProbe = newSSHProber()
	serverOpts.WorkerVMImages = func(ctx context.Context, worker string) ([]string, error) {
		spec, err := fleet.Load(cfg.Fleet)
		if err != nil {
			return nil, err
		}
		workers, err := oc.ListWorkers(ctx)
		if err != nil {
			return nil, err
		}
		var labels map[string]string // a worker Orchard doesn't list yet matches only unselected pools
		for _, w := range workers {
			if w.Name == worker {
				labels = w.Labels
				if labels == nil {
					labels = map[string]string{}
				}
			}
		}
		return spec.VMImagesFor(labels), nil
	}
	if ts := tailscaleAuthenticator(cfg.Server.Tailscale); ts != nil {
		serverOpts.Tailscale = ts
		serverOpts.TrustWorkerHosts = cfg.Server.Tailscale.TrustWorkerHosts
	}
	accessStore, err := server.NewAccessStore(filepath.Join(filepath.Dir(cfgPath), "devices.json"))
	if err != nil {
		return fmt.Errorf("device credential store: %w", err)
	}
	serverOpts.AccessStore = accessStore
	if cfg.Enrollment.IssuerToken != "" {
		issuer, issuerErr := orchard.New(cfg.Orchard.URL, cfg.Enrollment.IssuerToken)
		if issuerErr != nil {
			return fmt.Errorf("enrollment issuer: %w", issuerErr)
		}
		if typed, ok := issuer.(interface {
			IssueWorkerBootstrap(context.Context, string) (string, error)
		}); ok {
			serverOpts.IssueWorkerBootstrap = typed.IssueWorkerBootstrap
		} else {
			return errors.New("enrollment issuer does not support worker credential creation")
		}
	}
	serverOpts.GPUNodes = gpuNodeEnroller(cfg)
	cloudNodes, err := newCloudNodeManager(cfg, cfgPath)
	if err != nil {
		return fmt.Errorf("cloud nodes: %w", err)
	}
	if cloudNodes != nil {
		serverOpts.CloudNodes = cloudNodes
	}
	srv := server.New(oc, nc, ds, ac, serverOpts)
	if jobChecks != nil {
		jobChecks.Version = srv.WorkerGroveVersion
		go jobChecks.Run(ctx, time.Minute)
		order.Report, order.Proof = srv.WorkerGroveReport, jobChecks.Proof
		go order.Run(ctx, time.Minute)
	}
	if cloudNodes != nil {
		go cloudNodes.RunLoop(ctx, cloudNodeTick)
	}
	gpuNodes = srv.GPUNodes
	go reloadOperatorTokenOnHangup(ctx, srv, cfg.Server.Token)
	go runGitHubRenewal(ctx, gitAuthStore)
	// Idle means no job is pending or running: a restart drops the in-memory credential entries
	// their brokers sync from here. Nor any join request: a restart forgets those too, and the
	// Mac waiting on one would fail with its approval minutes away.
	idle := func(ctx context.Context) bool {
		if srv.ActiveJoins() > 0 {
			return false
		}
		jobs, err := ds.List(ctx)
		if err != nil {
			return false
		}
		for _, j := range jobs {
			if j.Status == dispatch.StatusPending || j.Status == dispatch.StatusRunning {
				return false
			}
		}
		return true
	}
	var hold func() bool
	if order != nil {
		selfUpdate.strict = true
		hold = func() bool {
			if order.Hold() {
				return true
			}
			selfUpdate.Turn(order.Allowed("")) // only the version the workers have proven
			return false
		}
	}
	api := newAPIServer(addr, srv)
	var local *http.Server
	// With jobs around it hands their broker entries to the next process instead (serve_handover.go).
	// Not with a private job around: its key is handed to nobody but its runner.
	safe := func(ctx context.Context) bool {
		if srv.ActiveJoins() > 0 || privateKeys.Held() > 0 || !credentials.HandoverFits() {
			return false
		}
		jobs, err := ds.List(ctx)
		if err != nil {
			return false
		}
		return !slices.ContainsFunc(jobs, func(j dispatch.Job) bool {
			return j.Request.Private != nil && (j.Status == dispatch.StatusPending || j.Status == dispatch.StatusRunning)
		})
	}
	var handingOver atomic.Bool
	stop := func() {
		handingOver.Store(true)
		stopServers(api, local)
	}
	restart := func() {
		restartServe(ctx, idle, safe, func() error { return handOver(credentials, stop, execSelf) }, time.Sleep)
	}
	gate := &serveGate{idle: idle, safe: safe, atMost: serveBusyWait, now: time.Now}
	go keepLastGood(ctx, install.ServerGuardDir(filepath.Dir(cfgPath)), lastGoodAfter)
	// Logs launchd never rotates and the binaries self-update keeps must not fill this disk.
	go install.ServeDiskGuard(install.ExecRunner{}, install.Options{}).Run(ctx)
	// Restarting this machine's tailscaled cuts every worker off the control plane for a moment.
	go runTailscaleUpdates(ctx, idle, tailscaleSelf)
	// The controller reload pauses scheduling for seconds, so it waits for idle too, but not
	// forever: on a fleet that always has a job it settles for one no job reaches its VM through.
	go runControllerHeal(ctx, filepath.Dir(cfgPath), oc, func(ctx context.Context) controllerBusy {
		if srv.ActiveJoins() > 0 {
			return controllerInUse
		}
		jobs, err := ds.List(ctx)
		if err != nil {
			return controllerInUse
		}
		return controllerUse(jobs, pools)
	})

	// Recreate TTL-recycled VMs: ARCHITECTURE.md's "Recycling / hygiene" step 3 says grove's fleet
	// reconciler notices a deleted VM and recreates it, but until now `grove serve` never actually
	// ran one — only `grove fleet watch` did, which nobody runs alongside `grove serve` in
	// practice. Wire it in here too, so a TTL-expired VM (deleted by Orchard, see step 2) comes
	// back on its own instead of the fleet silently shrinking.
	if cfg.Fleet == "" {
		slog.Info("serve: fleet is not configured; fleet reconciler disabled (TTL-recycled VMs will not be recreated)")
	} else if noFleetReconcile {
		slog.Info("serve: fleet reconciler disabled by --no-fleet-reconcile")
	} else {
		interval := fleetReconcileInterval
		if interval <= 0 {
			interval = defaultFleetReconcileInterval
		}
		loop := newFleetReconcileLoop(cfg, gated, srv.FleetReconcile())
		loop.health = poolHealth
		loop.registry = registryStore
		loop.brokerCAs = brokerCAs
		loop.vmFirewalls = vmFirewalls
		loop.hostLoads = hostLoads
		loop.rejoins = rejoins
		loop.vmDisks = &fleet.VMDiskGrowth{Disks: fleet.VMDisksFunc(func(worker, vm string) (int, bool) {
			rep, _ := srv.WorkerGroveReport(worker)
			gb, ok := rep.VMDisks[vm]
			return gb, ok
		})}
		loop.gpuNodes = machineNodePool(srv.GPUNodePool, cloudNodes)
		loop.nomadNodes = nc
		// Image names and Orchard's messages only; without it the pool just isn't kept on its last
		// good image, so a broken file must not stop serve.
		if holds, err := fleet.OpenImageHolds(filepath.Join(filepath.Dir(cfgPath), "images.json")); err != nil {
			slog.Warn("serve: fleet reconciler: image holds unreadable; starting empty", "err", err)
			loop.images, _ = fleet.OpenImageHolds("")
		} else {
			loop.images = holds
		}
		if purger, ok := nomad.AsNodePurger(nc); ok {
			loop.nodes = &fleet.NodeSweeper{Nodes: purger}
		}
		if loads, ok := nomad.AsNodeLoads(nc); ok {
			loop.jobs, loop.vmLoads, loop.tracker = ds, loads, &fleet.LoadTracker{}
		}
		go loop.run(ctx, interval)
	}

	if cfg.Server.Socket != "" {
		uids, err := localsock.UIDs(cfg.Server.SocketUsers)
		if err != nil {
			return err
		}
		l, err := localsock.Listen(cfg.Server.Socket, uids, slog.Default())
		if err != nil {
			return fmt.Errorf("server.socket: %w", err)
		}
		local = newAPIServer("", srv)
		local.ConnContext = server.LocalConnContext
		go func() {
			if err := local.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
				slog.Error("grove serve: local socket stopped", "socket", cfg.Server.Socket, "err", err)
			}
		}()
		slog.Info("grove serve: listening on the local socket", "socket", cfg.Server.Socket, "users", cfg.Server.SocketUsers)
	}

	slog.Info("grove serve: listening", "addr", addr, "version", Version)
	// Started only here: stop reads local, which is set by now.
	go runAutoUpdate(ctx, "serve", gate.ready, restart, selfUpdate, false, hold)
	err = api.ListenAndServe()
	if handingOver.Load() && errors.Is(err, http.ErrServerClosed) {
		select {} // the newer grove takes this process's place any moment, or the updater ends it
	}
	return err
}

// stopServers stops taking connections and gives the requests being answered serveStopWait.
func stopServers(servers ...*http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), serveStopWait)
	defer cancel()
	var wg sync.WaitGroup
	for _, s := range servers {
		if s == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if s.Shutdown(ctx) != nil { // a log follower never finishes by itself
				_ = s.Close()
			}
		}()
	}
	wg.Wait()
}

// operatorTokenSetter is the part of *server.Server a token reload needs.
type operatorTokenSetter interface {
	SetOperatorToken(token string) error
}

// reloadOperatorTokenOnHangup makes a running `grove serve` take up a rotated server.token on
// SIGHUP (`grove token rotate` says how to send one), so rotating needs no restart, which would
// forget every running job's broker entries. Only the operator token is re-read: every other
// setting still needs a restart.
func reloadOperatorTokenOnHangup(ctx context.Context, srv operatorTokenSetter, current string) {
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	for {
		select {
		case <-ctx.Done():
			return
		case <-hup:
			next, changed, err := reloadOperatorToken(srv, current, func() (*config.Config, error) {
				cfg, _, err := config.Load()
				return cfg, err
			})
			switch {
			case err != nil:
				slog.Error("serve: SIGHUP: operator token not reloaded; the previous one stays in force", "err", err)
			case changed:
				current = next
				slog.Info("serve: SIGHUP: operator credential reloaded; the previous one no longer works")
			default:
				slog.Info("serve: SIGHUP: operator token unchanged")
			}
		}
	}
}

// reloadOperatorToken loads the config and, when server.token differs from current, puts it in
// force on srv. A config that can't be read, or that has no token, changes nothing.
func reloadOperatorToken(srv operatorTokenSetter, current string, load func() (*config.Config, error)) (token string, changed bool, err error) {
	cfg, err := load()
	if err != nil {
		return current, false, fmt.Errorf("load config: %w", err)
	}
	if cfg.Server.Token == current {
		return current, false, nil
	}
	if err := srv.SetOperatorToken(cfg.Server.Token); err != nil {
		return current, false, err
	}
	return cfg.Server.Token, true, nil
}

// newAPIServer is the http.Server `grove serve` listens on the tailnet with. It bounds how long
// a peer may take to send its request headers and how long an idle keep-alive connection is
// held, so connections that never say anything can't pile up. It sets no ReadTimeout or
// WriteTimeout on purpose: both are deadlines for the whole exchange, and following a job's logs
// (GET /jobs/{id}/logs?follow=true, chunked, SSE or NDJSON) is one response that stays open for
// as long as the job runs. Request bodies are bounded in size by each handler instead
// (http.MaxBytesReader).
func newAPIServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
}

// fleetReconcileLoop periodically reconciles Orchard to match fleet.yaml, the same work
// `grove fleet watch` does, run inline by `grove serve` (see runServe) so a TTL-recycled VM (see
// ARCHITECTURE.md -> "Recycling / hygiene") gets recreated without a separate `grove fleet watch`
// process. Unlike `grove fleet watch` (which loads fleet.yaml once at startup), it reloads and
// re-validates fleet.yaml on every tick — cheap, and it means an operator editing pools in
// fleet.yaml takes effect on the next tick without restarting `grove serve`.
type fleetReconcileLoop struct {
	// gpuNodes says which GPU node pool an approved GPU node belongs to (the roll call's
	// fleet.Options.GPUNodes); nil: none.
	gpuNodes func(name string) (string, bool)

	cfg    *config.Config
	client orchard.Client
	status *server.FleetReconcileStatus

	// warnedInvalid tracks whether the current streak of fleet.yaml load failures has already been
	// logged, so a fleet.yaml that's missing/invalid for an extended period logs once (not once per
	// tick) until it's fixed or starts failing for a new reason.
	warnedInvalid bool
	// warnedBlocked is the blocked-pool message last logged, for the same once-per-streak logging.
	warnedBlocked string

	// nodes purges Nomad nodes that stay down (see fleet.NodeSweeper); nil skips that.
	nodes *fleet.NodeSweeper
	// tokenSweepPaused and nodeSweepPaused hold until when a sweep is skipped after Nomad refused
	// it (403): the Nomad credential can't do it, so retrying every tick only floods the log.
	tokenSweepPaused time.Time
	nodeSweepPaused  time.Time

	// enrolment is what the reconciler remembers about the VMs it has enrolled into Nomad (see
	// fleet.Reconciler.Enrol), and warnedEnrol the enrolment error last logged.
	enrolment   fleet.EnrolState
	warnedEnrol repeatedWarning
	// warnedRefused is the last logged list of VMs that wait for a Nomad identity Enrol won't
	// give them.
	warnedRefused repeatedWarning
	// health is told why pools can't get nodes (enrolment errors, boot loops), so unplaceable
	// jobs fail fast; nil skips that.
	health *fleet.PoolHealth
	// warnedRollCall is the roll call error last logged.
	warnedRollCall repeatedWarning
	// registry is the operator-armed registry pull credential, which Enrol writes into the Linux
	// VMs whose pools' images it covers; nil gives every VM an empty login.
	registry *registryauth.Store
	// images keeps a pool on the last image it ran while the one it names can't be pulled (see
	// fleet.ImageHolds); nil turns that off.
	images *fleet.ImageHolds
	// brokerCAs is when each worker's credential broker made its CA, as its syncs report it
	// (shared with the HTTP server), so VMs that booted trusting an older one are rebuilt.
	brokerCAs   *fleet.BrokerCAs
	vmFirewalls *fleet.VMFirewalls
	// hostLoads says which workers' Macs are overloaded (shared with the HTTP server).
	hostLoads *fleet.HostLoads
	// rejoins is the not-joined VMs each worker asked to have rebuilt (shared with the HTTP
	// server).
	rejoins *fleet.RejoinRequests
	// vmDisks is how much disk each worker's VMs hold, from its broker's reports, so an idle VM
	// that grew past its pool's limit is rebuilt.
	vmDisks *fleet.VMDiskGrowth

	// nomadNodes lists Nomad's nodes, to tell each worker which of its VMs never joined; nil
	// skips that.
	nomadNodes nomad.Client

	// replacements remembers the VMs waiting for their jobs before they are replaced.
	replacements fleet.Replacements

	// jobs, vmLoads and tracker feed elastic pools' autoscaling (see fleet.JobLoad); nil leaves
	// elastic pools at their current size.
	jobs    dispatch.Service
	vmLoads nomad.NodeLoads
	tracker *fleet.LoadTracker
}

// workerListings is, from one listing of Orchard's VMs and Nomad's nodes, each worker's VMs that
// have run for fleet.NotJoinedAfter with no ready Nomad node (for its broker poll's answer) and
// each worker's VMs with their Nomad readiness. Both are nil when a listing failed (the last
// answer stands); not-joined is an empty map when nothing is stuck (every worker's report clears).
func (l *fleetReconcileLoop) workerListings(ctx context.Context, reasons map[string]string, now time.Time) (map[string][]fleet.Problem, map[string][]fleet.WorkerVM) {
	if l.nomadNodes == nil {
		return nil, nil
	}
	vms, err := l.client.ListVMs(ctx)
	if err != nil {
		return nil, nil
	}
	nodes, err := l.nomadNodes.ListNodes(ctx)
	if err != nil {
		return nil, nil
	}
	return fleet.NotJoinedProblemsByWorker(fleet.Problems(vms, nodes, now), reasons), fleet.WorkerVMsByWorker(vms, nodes, now)
}

// scaleUpAfter is how long a job must wait unplaced before it counts as demand for more VMs, so
// a job Nomad places within a scheduling pass or two doesn't start one.
const scaleUpAfter = 30 * time.Second

// jobLoad reads the jobs waiting per pool and which VMs are busy, for the autoscaler. It returns
// nil, and elastic pools hold their size this tick, when either can't be read.
func (l *fleetReconcileLoop) jobLoad(ctx context.Context, now time.Time) *fleet.JobLoad {
	if l.jobs == nil || l.vmLoads == nil || l.tracker == nil {
		return nil
	}
	jobs, err := l.jobs.List(ctx)
	if err != nil {
		slog.Warn("serve: fleet reconciler: can't list jobs; elastic pools hold their size", "err", err)
		return nil
	}
	busy, err := l.vmLoads.VMLoads(ctx)
	if err != nil {
		slog.Warn("serve: fleet reconciler: can't read Nomad node load; elastic pools hold their size", "err", err)
		return nil
	}
	return l.tracker.Observe(now, waitingByPool(jobs, now), busy)
}

// waitingByPool counts the jobs waiting unplaced for at least scaleUpAfter, per the pool they
// wait in: the fallback pool for a job that moved there.
func waitingByPool(jobs []dispatch.Job, now time.Time) map[string]int {
	waiting := map[string]int{}
	for _, j := range jobs {
		if j.Status != dispatch.StatusPending || j.AllocID != "" || now.Sub(j.SubmittedAt) < scaleUpAfter {
			continue
		}
		pool := j.Request.Pool
		if j.Fallback != nil {
			pool = j.Fallback.To
		}
		waiting[pool]++
	}
	return waiting
}

// deniedSweepPause is how long a sweep Nomad refused with a 403 is skipped before trying again,
// in case the operator has fixed the token in the meantime.
const deniedSweepPause = time.Hour

func newFleetReconcileLoop(cfg *config.Config, client orchard.Client, status *server.FleetReconcileStatus) *fleetReconcileLoop {
	return &fleetReconcileLoop{cfg: cfg, client: client, status: status}
}

// run ticks immediately and then every interval until ctx is done.
func (l *fleetReconcileLoop) run(ctx context.Context, interval time.Duration) {
	l.status.SetEnabled(true, interval)

	l.tick(ctx)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			l.tick(ctx)
		}
	}
}

// tick reloads fleet.yaml, plans, and — if the plan does anything — applies it, publishing the
// outcome to l.status either way. A missing/invalid fleet.yaml or a Plan/Apply failure is logged
// and skipped; it never stops the loop or crashes `grove serve`'s API/UI, since the next tick
// retries from scratch.
func (l *fleetReconcileLoop) tick(ctx context.Context) {
	spec, err := fleet.Load(l.cfg.Fleet)
	if err != nil {
		if !l.warnedInvalid {
			slog.Warn("serve: fleet reconciler: fleet spec missing or invalid; skipping until it's fixed", "fleet", l.cfg.Fleet, "err", err)
			l.warnedInvalid = true
		}
		l.status.Report(fleet.Plan{}, err, time.Now())
		return
	}
	l.warnedInvalid = false
	options, err := fleetOptions(l.cfg)
	if err != nil {
		slog.Warn("serve: fleet reconciler: invalid Nomad endpoint; skipping", "err", err)
		l.status.Report(fleet.Plan{}, err, time.Now())
		return
	}

	options.Load = l.jobLoad(ctx, time.Now())
	options.HoldWhenLoadUnknown = true
	options.Replacements = &l.replacements
	options.BrokerCAs = l.brokerCAs
	options.VMFirewalls = l.vmFirewalls
	options.HostLoads = l.hostLoads
	options.Rejoins = l.rejoins
	if l.vmDisks != nil {
		options.VMDisks = l.vmDisks
	}
	options.GPUNodes = l.gpuNodes
	if l.registry != nil {
		options.RegistryPull = l.registry
	}
	if l.images != nil {
		options.Images = l.images
		if vms, verr := l.client.ListVMs(ctx); verr == nil {
			for _, note := range l.images.Observe(spec, vms, time.Now()) {
				slog.Warn("serve: fleet reconciler: " + note)
			}
		}
	}
	r := &fleet.Reconciler{
		Client:  l.client,
		Spec:    spec,
		Options: options,
	}

	plan, err := r.Plan(ctx)
	if err != nil {
		slog.Warn("serve: fleet reconciler: plan failed", "err", err)
		l.status.Report(fleet.Plan{}, err, time.Now())
		return
	}

	// Before applying the plan, whose failure ends the tick: a VM waiting for its Nomad identity
	// must not wait on an unrelated create.
	enrolErr := r.Enrol(ctx, &l.enrolment)
	if l.health != nil {
		l.health.ObserveEnrol(enrolErr)
		if vms, verr := l.client.ListVMs(ctx); verr == nil {
			l.health.ObserveFleet(vms, plan)
		}
	}
	if err := enrolErr; err != nil {
		if l.warnedEnrol.due(err.Error(), time.Now()) {
			slog.Warn("serve: fleet reconciler: enrolling VMs into Nomad failed", "err", err)
		}
	} else {
		l.warnedEnrol.clear()
	}
	reasons := l.enrolment.NotJoinedReasons()
	l.status.SetNotJoinedReasons(reasons)
	if by, vmsBy := l.workerListings(ctx, reasons, time.Now()); by != nil {
		l.status.SetNotJoinedByWorker(by)
		l.status.SetWorkerVMs(vmsBy)
	}
	for _, name := range l.enrolment.Enrolled {
		slog.Info("serve: fleet reconciler: enrolled VM into Nomad", "vm", name)
	}
	if refused := refusedSummary(l.enrolment.Refused); refused != "" {
		if l.warnedRefused.due(refused, time.Now()) {
			slog.Warn("serve: fleet reconciler: not enrolling VMs into Nomad", "vms", refused)
		}
	} else {
		l.warnedRefused.clear()
	}

	actions, err := r.RollCall(ctx)
	for _, a := range actions {
		slog.Warn("serve: fleet reconciler: roll call took a Nomad node out of service",
			"node", a.NodeID, "name", a.Name, "reason", a.Reason, "deletedVM", a.DeletedVM)
	}
	if err != nil {
		if l.warnedRollCall.due(err.Error(), time.Now()) {
			slog.Warn("serve: fleet reconciler: roll call failed", "err", err)
		}
	} else {
		l.warnedRollCall.clear()
	}

	for _, w := range l.replacements.Announce(plan.Waiting) {
		slog.Info("serve: fleet reconciler: VM is waiting for its job before it is replaced", "vm", w.Name, "reason", w.Reason)
	}

	if !plan.Empty() {
		slog.Info("fleet: " + planSummary(plan))
		if err := r.Apply(ctx, plan); err != nil {
			slog.Warn("serve: fleet reconciler: apply failed", "err", err)
			l.status.Report(plan, err, time.Now())
			return
		}
		if l.tracker != nil {
			l.tracker.Applied(plan, time.Now())
		}
	}
	// Every tick, not only when the plan changed something: a deleted VM's token is revoked
	// once Orchard has actually removed the VM, usually ticks after the delete.
	now := time.Now()
	if now.After(l.tokenSweepPaused) {
		if err := r.SweepNodeTokens(ctx); errors.Is(err, nomad.ErrPermissionDenied) {
			l.tokenSweepPaused = now.Add(deniedSweepPause)
			slog.Warn("serve: fleet reconciler: Nomad refused to list ACL tokens, so per-VM node tokens are never revoked; "+
				"set a management token with `grove config set nomad.token -` (`nomad acl bootstrap`, or `nomad acl token create -type=management`). Retrying in "+deniedSweepPause.String(), "err", err)
		} else if err != nil {
			slog.Warn("serve: fleet reconciler: node token sweep failed", "err", err)
		}
	}
	if l.nodes != nil && now.After(l.nodeSweepPaused) {
		purged, err := l.nodes.Sweep(ctx)
		if purged > 0 {
			slog.Info("serve: fleet reconciler: purged Nomad nodes that stayed down", "count", purged)
		}
		if errors.Is(err, nomad.ErrPermissionDenied) {
			l.nodeSweepPaused = now.Add(deniedSweepPause)
			slog.Warn("serve: fleet reconciler: Nomad refused to purge down nodes (needs node:write); "+
				"set a management token with `grove config set nomad.token -`. Retrying in "+deniedSweepPause.String(), "err", err)
		} else if err != nil {
			slog.Warn("serve: fleet reconciler: down-node sweep failed", "err", err)
		}
	}

	// A blocked pool is a configuration problem, not a failed tick: the rest of the plan still
	// applied, but the operator has to see why that pool has no VMs.
	blockedErr := plan.BlockedError()
	blocked := ""
	if blockedErr != nil {
		blocked = blockedErr.Error()
		if blocked != l.warnedBlocked {
			slog.Warn("serve: fleet reconciler: pool blocked", "err", blockedErr)
		}
	}
	l.warnedBlocked = blocked
	l.status.Report(plan, blockedErr, time.Now())
}

// refusedSummary renders Enrol's refusals as e.g. "linux-mac1-0: differs from its spec: shutdown
// script", sorted by VM name so the same refusals always read the same.
func refusedSummary(refused map[string]string) string {
	names := make([]string, 0, len(refused))
	for name := range refused {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, len(names))
	for i, name := range names {
		parts[i] = name + ": " + refused[name]
	}
	return strings.Join(parts, "; ")
}

// planSummary renders a Plan as e.g. "+create linux-mac1-0 / -delete linux-mac2-0" for the
// reconciler's per-tick Info log — only called when the plan actually does something.
func planSummary(plan fleet.Plan) string {
	parts := make([]string, 0, len(plan.Creates)+len(plan.Deletes))
	for _, w := range plan.Waiting {
		if len(w.Drain) > 0 {
			parts = append(parts, "~drain "+w.Name+" ("+w.Reason+")")
		}
	}
	for _, n := range plan.Resume {
		parts = append(parts, "~resume "+n.Name)
	}
	for _, c := range plan.Creates {
		part := "+create " + c.Spec.Name
		if c.Reason != "" {
			part += " (" + c.Reason + ")"
		}
		parts = append(parts, part)
	}
	for _, d := range plan.Deletes {
		parts = append(parts, "-delete "+d.Name+" ("+d.Reason+")")
	}
	return strings.Join(parts, " / ")
}

// allowedImages answers each pool's `environments.allow` from fleet.yaml as it is now
// (dispatch.Options.AllowedImages), so allowing an image needs no restart of `grove serve`. While
// the file can't be read or doesn't validate it keeps the last list that did.
func allowedImages(fleetPath string) func(pool string) ([]string, bool) {
	var mu sync.Mutex
	var last map[string][]string
	return func(pool string) ([]string, bool) {
		mu.Lock()
		defer mu.Unlock()
		if spec, err := fleet.Load(fleetPath); err == nil {
			last = make(map[string][]string, len(spec.Pools))
			for _, p := range spec.Pools {
				if p.Environments != nil {
					last[p.Name] = p.Environments.Allow
				}
			}
		}
		return last[pool], last != nil
	}
}

// poolConfigs reads cfg.Fleet (fleet.yaml) and returns the configured pools' EnsureJobs config, so
// `grove serve` can register grove-<kind>-<pool> jobs for each of them at startup. Returns (nil,
// nil) if no fleet spec is configured.
func poolConfigs(cfg *config.Config) ([]dispatch.PoolConfig, error) {
	if cfg.Fleet == "" {
		return nil, nil
	}
	data, err := os.ReadFile(cfg.Fleet)
	if err != nil {
		return nil, fmt.Errorf("read fleet spec %s: %w", cfg.Fleet, err)
	}
	var spec fleet.Spec
	if err := yaml.Unmarshal(data, &spec); err != nil {
		return nil, fmt.Errorf("parse fleet spec %s: %w", cfg.Fleet, err)
	}
	pools := make([]dispatch.PoolConfig, 0, len(spec.Pools))
	for _, p := range spec.Pools {
		runnerImage, err := dispatch.RunnerImageOrDefault(p.RunnerImage)
		if err != nil {
			return nil, fmt.Errorf("pool %q runnerImage: %w", p.Name, err)
		}
		pc := dispatch.PoolConfig{
			Name:        p.Name,
			RunnerImage: runnerImage,
			CPU:         int(p.JobCPUOrDefault()),
			Memory:      int(p.JobMemoryOrDefault()),
			Isolated:    p.Isolated(),
			Slots:       sealedVMSlots(p),
			OS:          poolOS(p),
			Fallback:    spec.FallbackFor(p),
			NodePool:    nodePoolFor(cfg, p),
		}
		if p.Environments != nil {
			pc.AllowedImages = p.Environments.Allow
		}
		pc.Toolchains = p.Toolchains != nil && p.Toolchains.Enabled
		pc.Offline = p.Offline()
		if p.PrivateModels != nil && p.Offline() && p.MacOS() {
			pc.PrivateModels = slices.Clone(p.PrivateModels.Models)
			pc.PrivateServer = p.PrivateModels.Server
		}
		pc.Xcode = p.HostXcode != nil && p.MacOS() && !p.Isolated()
		if p.GPU != nil && !p.Isolated() {
			pc.GPU = p.GPU.Backend
		}
		if p.Nodes() {
			// GPU nodes join only over Nomad's mutual TLS, into the pool's own node pool.
			pc.NodePool = p.Name
			pc.NoBroker = true
		}
		if p.CloudNodes() {
			// Cloud nodes likewise, through the tunnel grove serve keeps to each (internal/cloudnode).
			pc.NodePool = p.Name
			pc.NoBroker = true
			pc.Untrusted = true
		}
		pools = append(pools, pc)
	}
	return pools, nil
}

// nodePoolFor is the Nomad node pool p's jobs are pinned to: its own name for a shared pool once
// Nomad runs over mutual TLS, since only then do its VMs enrol into that node pool (see
// fleet.Reconciler.Enrol); "" otherwise.
func nodePoolFor(cfg *config.Config, p fleet.Pool) string {
	if cfg.Nomad.NodeCert == "" || p.Isolated() {
		return ""
	}
	return p.Name
}

// poolOS is the guest OS of p's VMs, as `grove sandbox run --os` takes it: sandbox.OSDarwin for
// the macos pool, sandbox.OSLinux for every other.
func poolOS(p fleet.Pool) string {
	if p.MacOS() {
		return sandbox.OSDarwin
	}
	return sandbox.OSLinux
}

// sealedVMGuestReserveMiB is the memory a sealed VM keeps for its own OS and docker daemon when
// sealedVMSlots works out how many jobs fit.
const sealedVMGuestReserveMiB = 512

// sealedVMSlots is how many jobs one VM of a sealed pool runs at once: as many as fit its CPU (at
// Nomad's 2000 MHz per core) and memory at the pool's per-job sizing, and at least one. Nomad
// does this sum for a shared pool's VMs; a sealed VM runs no Nomad client. A sealed macOS VM runs
// exactly one job, and is then deleted and recreated (see internal/sandbox).
func sealedVMSlots(p fleet.Pool) int {
	if !p.Isolated() {
		return 0
	}
	if p.MacOS() {
		return 1
	}
	byCPU := int(p.CPU*2000) / int(p.JobCPUOrDefault())
	byMemory := 0
	if p.Memory > sealedVMGuestReserveMiB {
		byMemory = int(p.Memory-sealedVMGuestReserveMiB) / int(p.JobMemoryOrDefault())
	}
	return max(1, min(byCPU, byMemory))
}

// tailscaleAuthenticator builds the Tailscale identity authenticator for `grove serve`, or nil
// when it is disabled or this machine has no tailscale CLI (tokens then remain the only way in).
func tailscaleAuthenticator(cfg config.ServerTailscaleConfig) *tsauth.Authenticator {
	if cfg.Disabled {
		slog.Info("serve: Tailscale identity auth disabled by server.tailscale.disabled")
		return nil
	}
	bin, err := install.FindTailscale(nil, nil)
	if err != nil {
		slog.Info("serve: Tailscale identity auth off: no usable tailscale CLI", "err", err)
		return nil
	}
	slog.Info("serve: Tailscale identity auth on", "tailscale", bin, "configGrants", len(cfg.Grants),
		"policyCapability", tsauth.CapabilityName)
	return tsauth.New(tsauth.CLIWhoIs{Runner: install.ExecRunner{}, Bin: bin}, cfg.Grants)
}

// gpuNodeEnroller is what hands approved GPU nodes their Nomad identity, or nil when Nomad runs
// without mutual TLS (then nothing may join anyway, and GPU nodes need it). Built from the same
// pieces as the fleet reconciler's enrolment (fleetOptions).
func gpuNodeEnroller(cfg *config.Config) server.GPUNodeEnroller {
	if e := nodeEnroller(cfg); e != nil {
		return e
	}
	return nil
}

// nodeEnroller is gpuNodeEnroller's concrete enroller, which also issues cloud nodes' identities
// (CloudIdentity); nil without mutual TLS.
func nodeEnroller(cfg *config.Config) *fleet.GPUNodeEnroller {
	opts, err := fleetOptions(cfg)
	if err != nil || opts.NodeTLS == nil {
		return nil
	}
	return &fleet.GPUNodeEnroller{
		Spec:       func() (*fleet.Spec, error) { return fleet.Load(cfg.Fleet) },
		CA:         opts.NodeTLS.CA,
		Certs:      opts.NodeCerts,
		Intros:     opts.NodeIntros,
		Pools:      opts.NodePools,
		Nodes:      opts.Nodes,
		RPCAddress: opts.NomadRPCAddress,
	}
}

// newSSHProber builds the control plane's `tailscale ssh` test (internal/sshprobe): it runs this
// machine's own tailscale CLI, and treats a worker bound to an address this machine holds as its own.
func newSSHProber() *sshprobe.Prober {
	return &sshprobe.Prober{
		Bin:    func() (string, error) { return install.FindTailscale(nil, nil) },
		Runner: sshprobe.ExecRunner{},
		Self: func(a netip.Addr) bool {
			ok, _ := broker.HasLocalAddr(a)
			return ok
		},
	}
}

// workersWithVMs lists the workers that some pool of the fleet makes VMs on.
func workersWithVMs(ctx context.Context, fleetPath string, orch orchard.Client, loads *fleet.HostLoads) ([]orchard.Worker, error) {
	spec, err := fleet.Load(fleetPath)
	if err != nil {
		return nil, err
	}
	all, err := orch.ListWorkers(ctx)
	if err != nil {
		return nil, err
	}
	var out []orchard.Worker
	for _, w := range all {
		labels := w.Labels
		if labels == nil {
			labels = map[string]string{} // nil means "unknown" to VMImagesFor
		}
		if _, over := loads.Overloaded(w.Name); over {
			// It has no VMs on purpose, like a paused one: a test job that can't run there must not
			// make the worker go back from its grove, nor stop a rollout.
			w.SchedulingPaused = true
		}
		if len(spec.VMImagesFor(labels)) > 0 {
			out = append(out, w)
		}
	}
	return out, nil
}

// newNomadProber builds the control plane's test-job runner (internal/nomadprobe) from the
// management Nomad client, fleet.yaml's pools (read afresh each run) and Orchard through the
// cutoff gate. A severed worker's VMs are never listed. nil when this Nomad client can't list
// nodes with their node pool, which leaves a worker's request refused.
func newNomadProber(cfg *config.Config, nc nomad.Client, orch orchard.Client, severed *cutoff.Store) *nomadprobe.Prober {
	nodes, ok := nomad.AsNodePurger(nc)
	if !ok {
		return nil
	}
	p := &nomadprobe.Prober{
		Nomad: nc,
		Nodes: nodes,
		Pools: func() (map[string]dispatch.PoolConfig, error) {
			list, err := poolConfigs(cfg)
			if err != nil {
				return nil, err
			}
			out := make(map[string]dispatch.PoolConfig, len(list))
			for _, pc := range list {
				out[pc.Name] = pc
			}
			return out, nil
		},
		VMs: func(ctx context.Context, worker string) ([]orchard.VM, error) {
			if severed != nil && severed.Severed(worker) {
				return nil, nil
			}
			return orch.ListVMs(ctx)
		},
	}
	if loads, ok := nomad.AsRunningVMs(nc); ok {
		p.Loads = loads
	}
	return p
}

// lastGoodAfter is how long this grove serves before it counts as one to go back to.
const lastGoodAfter = 10 * time.Minute

// keepLastGood records this grove for the guard (install/serverguard.go) once it has stayed up.
func keepLastGood(ctx context.Context, dir string, after time.Duration) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(after):
	}
	u, err := newUpdater()
	if err == nil {
		err = install.KeepLastGood(ctx, u.runner, dir, u.exe, Version)
	}
	if err != nil {
		slog.Warn("serve: this grove is not kept as one to go back to", "err", err)
	}
}
