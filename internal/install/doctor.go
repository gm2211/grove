package install

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/nomad"
	"github.com/gm2211/grove/internal/orchard"
	"github.com/gm2211/grove/internal/pki"
	"github.com/gm2211/grove/internal/registryauth"
	"github.com/gm2211/grove/internal/tsauth"
	"github.com/gm2211/grove/internal/wire"
)

// httpCheckTimeout bounds every doctor HTTP probe so `grove doctor` never hangs waiting on an
// unreachable host.
const httpCheckTimeout = 3 * time.Second

// maxMacOSVMSlots is Apple's Virtualization.framework cap on concurrent macOS guests per host.
const maxMacOSVMSlots = 2

// minTartDiskFreeGiB is the free-space threshold under ~/.tart doctor warns below.
const minTartDiskFreeGiB = 50.0

// minMacOSCPUTotalCompute is the threshold below which a macOS Nomad client's fingerprinted
// cpu.totalcompute (Node.CPUMHz) is almost certainly the broken stock Apple Silicon fingerprint
// (observed as low as 24 on a real M5 Max) rather than a real MHz total — see
// docs/OPERATIONS.md "jobs pending with DimensionExhausted cpu on macOS". Any believable
// per-core-scaled override (internal/fleet/scripts.go: ncpu * 2000) lands far above this.
const minMacOSCPUTotalCompute = 1000

// macOSCPUFingerprintCheckTimeout bounds checkMacOSCPUFingerprint's handful of Nomad API calls
// (ListNodes does one List + one Info + one Allocations call per node), independent of the
// single-call httpCheckTimeout used by checkHTTPEndpoint.
const macOSCPUFingerprintCheckTimeout = 3 * httpCheckTimeout

// CheckResult is one row of `grove doctor`'s table.
type CheckResult struct {
	Name        string
	OK          bool
	Detail      string
	Remediation string // shown only when !OK
	// Warn marks an OK result that is worth a second look: something this install can't have (a
	// rootless worker's VM firewall). It never fails the doctor.
	Warn bool
	// Person marks a failure `grove doctor --fix` can't repair by itself (re-running the install
	// changes nothing): it needs the person at the keyboard, so doctor walks them through it one
	// step at a time instead of offering an automatic fix.
	Person bool
	// Run is the grove command (arguments after `grove`) that repairs a Person failure, when one
	// exists: doctor's walkthrough offers to run it for them.
	Run []string
	// Items are what the failure is about (registry-login: the images that need a login).
	Items []string
	// shapeOnly marks a broker failure that is only its launch shape (still a LaunchAgent): it
	// runs, so RepairNomadJoin goes on with it.
	shapeOnly bool
}

// RunDoctor runs every check and returns them in table order. cfg may be nil if no config.yaml
// exists yet. It never blocks longer than a few seconds total: every network call carries its own
// timeout and errors turn into a failed CheckResult rather than propagating.
func RunDoctor(ctx context.Context, r Runner, opts Options, cfg *config.Config) []CheckResult {
	var results []CheckResult
	if cfg != nil && cfg.Worker.Rootless && !opts.NoAutoRootless && !RootHelperAcceptsV2(opts) {
		opts.Rootless = true // this worker's jobs are LaunchAgents, not LaunchDaemons
	}

	results = append(results, checkTailscale(ctx, opts))
	if opts.goos() == "darwin" {
		results = append(results, checkXcodeCLT(ctx, r, opts))
	}
	if opts.goos() == "darwin" && workerInstalled(opts) {
		results = append(results, checkTailscaleSSH(ctx, r, opts))
		if row, ok := checkSigner(ctx, opts); ok {
			results = append(results, row)
		}
	}
	if opts.goos() == "linux" && cfg != nil && cfg.Server.Listen != "" {
		results = append(results, checkLinger(ctx, r, opts))
	}

	if cfg == nil && OtherUsersWorker(opts) != "" && opts.goos() == "darwin" {
		results = append(results, CheckResult{
			Name: "config", OK: true,
			Detail: "this account has no grove of its own; this Mac's worker runs as " + OtherUsersWorker(opts),
		})
	} else if cfg == nil {
		results = append(results, CheckResult{
			Name:   "config",
			OK:     false,
			Detail: "no config.yaml found",
			Person: true, Remediation: "run `grove install --role worker|control-plane|client`",
			Run: setupRun(opts),
		})
	} else {
		results = append(results,
			controlPlaneEndpoint(ctx, cfg, "orchard-controller", cfg.Orchard, checkOrchard),
			controlPlaneEndpoint(ctx, cfg, "nomad", cfg.Nomad, checkNomad),
			checkNomadTLS(cfg.Nomad, time.Now()),
			checkNomadToken(ctx, cfg.Nomad),
			checkBootLoops(ctx, cfg.Orchard),
			checkVMsJoined(ctx, cfg),
			checkWorkersSSH(ctx, cfg),
			checkHTTPEndpoint(ctx, "grove-server", cfg.Server.URL, "/api/v1/healthz", cfg.Server.Token),
		)
		if cfg.Server.Listen != "" {
			results = append(results, checkListen(ctx, cfg.Server.Listen))
		}
		if cfg.Server.Socket != "" {
			results = append(results, checkLocalSocket(cfg.Server.Socket, cfg.Server.SocketUsers))
		}
		results = append(results, checkMacOSCPUFingerprint(ctx, cfg))
		results = append(results, checkSandboxHost(ctx, cfg))
	}

	results = append(results, checkServiceUnits(opts))
	results = append(results, checkOrchardControllerDrift(ctx, r, opts, cfg)...)
	results = append(results, checkTart(ctx, r, opts)...)
	if _, ok := doctorTart(opts); ok && opts.goos() == "darwin" {
		results = append(results, checkSoftnet(ctx, r, opts, cfg))
	}
	results = append(results, checkTrustedTaps(ctx, r, opts, cfg != nil && cfg.Server.Listen != "")...)
	if !workerInstalled(opts) && opts.goos() == "darwin" {
		if c := checkOtherUsersWorker(ctx, r, opts); c != nil {
			results = append(results, *c)
		}
	}
	if workerInstalled(opts) && opts.goos() == "darwin" {
		if opts.Rootless {
			results = append(results, checkWorkerAgent(ctx, r, opts), checkKeepAwake(ctx, r, opts))
		} else {
			results = append(results, checkWorkerDaemon(ctx, r, opts), checkLoginSession(ctx, r, opts))
		}
		results = append(results, checkWorkerShape(ctx, opts, cfg))
		results = append(results, checkHeadlessTart(ctx, r, opts))
		if c := checkVMStorage(opts); c != nil {
			results = append(results, *c)
		}
		results = append(results, checkBroker(ctx, r, opts))
		if cfg == nil || cfg.Server.Listen == "" { // the control plane's own vms-joined covers its Mac
			results = append(results, checkWorkerVMsJoined(NotJoinedPath(opts), time.Now()))
		}
		if opts.Rootless && !rootlessFirewallWanted(opts) {
			results = append(results, checkRootlessFirewall())
		} else {
			results = append(results, checkHostFirewall(ctx, r, opts))
		}
	}
	if c := checkRegistryLogin(ctx, opts, cfg); c != nil {
		results = append(results, *c)
	}

	return results
}

// controlPlaneEndpoint runs check on endpoint, except where nothing needs it: only `grove serve`
// (a config with server.listen) talks to Orchard and Nomad directly. A worker joined through
// `grove setup` or a client reaches the control plane through server.url, so their config.yaml has
// no orchard or nomad endpoint, and "not configured" there is how it should be, not a failure.
func controlPlaneEndpoint(ctx context.Context, cfg *config.Config, name string, endpoint config.Endpoint, check func(context.Context, config.Endpoint) CheckResult) CheckResult {
	if endpoint.URL == "" && cfg.Server.Listen == "" {
		return CheckResult{Name: name, OK: true, Detail: "not used here (only the control plane talks to it; this machine goes through grove-server)"}
	}
	return check(ctx, endpoint)
}

// checkOrchard and checkNomad use the same authenticated clients as the rest of grove. The
// health probes must not fall back to raw HTTP: Orchard uses its service-account credentials and
// Nomad uses its X-Nomad-Token ACL header, neither of which is the Bearer scheme used by Grove.
func checkOrchard(ctx context.Context, endpoint config.Endpoint) CheckResult {
	client, err := wire.NewOrchardClient(endpoint)
	if err != nil {
		return CheckResult{Name: "orchard-controller", OK: false, Detail: "build authenticated client: " + err.Error()}
	}
	return checkAuthenticatedService(ctx, "orchard-controller", endpoint.URL, client.Ping)
}

func checkNomad(ctx context.Context, endpoint config.Endpoint) CheckResult {
	client, err := wire.NewNomadClient(endpoint)
	if err != nil {
		return CheckResult{Name: "nomad", OK: false, Detail: "build authenticated client: " + err.Error()}
	}
	return checkAuthenticatedService(ctx, "nomad", endpoint.URL, client.Ping)
}

// checkNomadToken fails when Nomad refuses a call only a management token may make. Without
// it the control plane cannot enrol VMs, so no VM becomes a Nomad node and jobs never place.
func checkNomadToken(ctx context.Context, endpoint config.Endpoint) CheckResult {
	const name = "nomad-token"
	if endpoint.URL == "" {
		return CheckResult{Name: name, OK: true, Detail: "skipped: nomad not configured"}
	}
	client, err := wire.NewNomadClient(endpoint)
	if err != nil {
		return CheckResult{Name: name, OK: true, Detail: "skipped: " + err.Error()}
	}
	return nomadTokenResult(ctx, client)
}

func nomadTokenResult(ctx context.Context, client nomad.Client) CheckResult {
	const name = "nomad-token"
	checkCtx, cancel := context.WithTimeout(ctx, httpCheckTimeout)
	defer cancel()
	err := nomad.CheckManagement(checkCtx, client)
	switch {
	case err == nil:
		return CheckResult{Name: name, OK: true, Detail: "can manage ACLs and nodes"}
	case nomad.IsPermissionDenied(err):
		return CheckResult{Name: name, OK: false, Detail: err.Error(), Person: true, Remediation: nomad.ManagementTokenHint}
	default:
		return CheckResult{Name: name, OK: true, Detail: "skipped: " + err.Error()}
	}
}

// checkBootLoops fails when Orchard keeps restarting VMs: a VM whose startup script fails never
// becomes a Nomad node.
func checkBootLoops(ctx context.Context, endpoint config.Endpoint) CheckResult {
	const name = "vm-boot-loops"
	if endpoint.URL == "" {
		return CheckResult{Name: name, OK: true, Detail: "skipped: orchard not configured"}
	}
	client, err := wire.NewOrchardClient(endpoint)
	if err != nil {
		return CheckResult{Name: name, OK: true, Detail: "skipped: " + err.Error()}
	}
	return bootLoopsResult(ctx, client)
}

func bootLoopsResult(ctx context.Context, client orchard.Client) CheckResult {
	const name = "vm-boot-loops"
	checkCtx, cancel := context.WithTimeout(ctx, httpCheckTimeout)
	defer cancel()
	vms, err := client.ListVMs(checkCtx)
	if err != nil {
		return CheckResult{Name: name, OK: true, Detail: "skipped: " + err.Error()}
	}
	loops := fleet.BootLoops(vms)
	var logins []string
	for _, f := range fleet.LoginSessionFailures(vms) {
		logins = append(logins, f.Describe())
	}
	if len(loops) == 0 {
		if len(logins) > 0 {
			// Not a broken image or script: the Mac needs its worker user logged in.
			return CheckResult{Name: name, OK: true, Warn: true, Detail: strings.Join(logins, "; ")}
		}
		return CheckResult{Name: name, OK: true, Detail: "no VM is boot-looping"}
	}
	lines := make([]string, len(loops))
	for i, w := range loops {
		lines[i] = w.Describe()
	}
	return CheckResult{Name: name, OK: false, Detail: strings.Join(append(lines, logins...), "; "),
		Person: true, Remediation: "read the VM's startup log (`grove vm ls`, then the worker's Orchard log); grove rebuilds boot-looping VMs every " + fleet.FailedVMRetry.String()}
}

// fleetViewWorker is a worker's entry in GET /fleet, as far as the checks read it. SSH is the
// control plane's latest `tailscale ssh` verdict for it (absent until a worker asked for one).
type fleetViewWorker struct {
	Name   string `json:"name"`
	Online bool   `json:"online"`
	SSH    *struct {
		Status  string `json:"status"`
		Account string `json:"account"`
		Fix     string `json:"fix"`
	} `json:"ssh"`
}

// fleetView is the part of GET /fleet the vms-joined and workers-ssh checks read.
type fleetView struct {
	Workers  []fleetViewWorker `json:"workers"`
	Problems []fleet.Problem   `json:"problems"`
}

// checkVMsJoined fails when an online worker's running VMs have had no ready Nomad node for
// fleet.NotJoinedAfter: they take no job, and nothing else says so.
func checkVMsJoined(ctx context.Context, cfg *config.Config) CheckResult {
	const name = "vms-joined"
	if cfg.Orchard.URL == "" || cfg.Nomad.URL == "" {
		return CheckResult{Name: name, OK: true, Detail: "skipped: orchard or nomad not configured"}
	}
	oc, err := wire.NewOrchardClient(cfg.Orchard)
	if err != nil {
		return CheckResult{Name: name, OK: true, Detail: "skipped: " + err.Error()}
	}
	nc, err := wire.NewNomadClient(cfg.Nomad)
	if err != nil {
		return CheckResult{Name: name, OK: true, Detail: "skipped: " + err.Error()}
	}
	var fetch func(context.Context) (*fleetView, error)
	if cfg.Server.URL != "" {
		fetch = func(ctx context.Context) (*fleetView, error) {
			token, err := config.ResolveServerToken(ctx, cfg)
			if err != nil {
				return nil, err
			}
			return fetchFleetView(ctx, cfg.Server.URL, token)
		}
	}
	return vmsJoinedResult(ctx, oc, nc, fetch, time.Now())
}

func fetchFleetView(ctx context.Context, base, token string) (*fleetView, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/api/v1/fleet", nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: httpCheckTimeout}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET /fleet: %s", resp.Status)
	}
	var v fleetView
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&v); err != nil {
		return nil, err
	}
	return &v, nil
}

// vmsJoinedResult asks the grove API (fetch, when given) for the problems, which carry each
// worker's grove version and Nomad error, and otherwise works them out from Orchard and Nomad,
// where the version is unknown.
func vmsJoinedResult(ctx context.Context, oc orchard.Client, nc nomad.Client, fetch func(context.Context) (*fleetView, error), now time.Time) CheckResult {
	const name = "vms-joined"
	checkCtx, cancel := context.WithTimeout(ctx, httpCheckTimeout)
	defer cancel()
	var problems []fleet.Problem
	online := map[string]bool{}
	haveAPI := false
	if fetch != nil {
		if v, err := fetch(checkCtx); err == nil {
			haveAPI = true
			problems = v.Problems
			for _, w := range v.Workers {
				online[w.Name] = w.Online
			}
		}
	}
	if !haveAPI {
		workers, err := oc.ListWorkers(checkCtx)
		if err != nil {
			return CheckResult{Name: name, OK: true, Detail: "skipped: " + err.Error()}
		}
		vms, err := oc.ListVMs(checkCtx)
		if err != nil {
			return CheckResult{Name: name, OK: true, Detail: "skipped: " + err.Error()}
		}
		nodes, err := nc.ListNodes(checkCtx)
		if err != nil {
			return CheckResult{Name: name, OK: true, Detail: "skipped: " + err.Error()}
		}
		for _, w := range workers {
			online[w.Name] = !w.Offline
		}
		problems = fleet.Problems(vms, nodes, now)
	}
	stuck := fleet.NotJoinedByWorker(problems, func(w string) bool { return online[w] })
	if len(stuck) == 0 {
		return CheckResult{Name: name, OK: true, Detail: "every online worker's running VMs have joined Nomad"}
	}
	lines := make([]string, len(stuck))
	fixes := make([]string, len(stuck))
	for i, w := range stuck {
		lines[i] = w.Describe(now)
		fixes[i] = w.Worker + ": " + w.Fix
	}
	return CheckResult{Name: name, OK: false, Detail: strings.Join(lines, "; "), Person: true,
		Remediation: "on each Mac, as its worker user, run: " + strings.Join(fixes, "; ")}
}

func checkAuthenticatedService(ctx context.Context, name, endpoint string, ping func(context.Context) error) CheckResult {
	if endpoint == "" {
		return CheckResult{
			Name:   name,
			OK:     false,
			Detail: "not configured",
			Person: true, Remediation: "run `grove install` to set it, or add it to config.yaml",
		}
	}

	checkCtx, cancel := context.WithTimeout(ctx, httpCheckTimeout)
	defer cancel()
	if err := ping(checkCtx); err != nil {
		return CheckResult{
			Name:   name,
			OK:     false,
			Detail: fmt.Sprintf("authenticated health check %s: %v", endpoint, err),
			Person: true, Remediation: "check the service is running, reachable over the tailnet, and its token is valid",
		}
	}
	return CheckResult{Name: name, OK: true, Detail: fmt.Sprintf("authenticated health check %s: OK", endpoint)}
}

// ghcrHost is the one registry grove itself knows to be private-by-default (see docs/IMAGES.md
// "Pushing to GHCR") and so worth a dedicated doctor warning about; a self-hosted or otherwise
// public registry isn't flagged.
const ghcrHost = "ghcr.io"

// checkRegistryLogin fails when fleet.yaml's pools pull images from ghcr.io that ghcr.io won't
// serve without a login (private by default, with no GitHub API to flip that, UI only) and this
// machine has no login for them: neither from the control plane, nor a legacy file, nor a recorded
// `tart login`. It asks ghcr.io anonymously first, so a public image passes with no login at all.
// Left unaddressed, the reconciler's VM create for that pool fails on the worker with an auth
// error (`grove vm ls`'s STATUS column, the Orchard worker's log).
//
// Returns nil (nothing to report) when there's no fleet.yaml configured, it doesn't parse, or none
// of its pools reference ghcr.io at all — mirroring checkTrustedTaps: doctor only complains about
// things that are actually configured.
func checkRegistryLogin(ctx context.Context, opts Options, cfg *config.Config) *CheckResult {
	if cfg == nil || cfg.Fleet == "" {
		return nil
	}
	spec, err := fleet.Load(cfg.Fleet)
	if err != nil {
		return nil // fleet.yaml's own health is checkTrustedTaps/fleet commands' job, not this one
	}

	var images []string
	seen := map[string]bool{}
	for _, p := range spec.Pools {
		if strings.HasPrefix(p.Image, ghcrHost+"/") && !seen[p.Image] {
			seen[p.Image] = true
			images = append(images, p.Image)
		}
	}
	if len(images) == 0 {
		return nil
	}
	sort.Strings(images)

	// The worker wrapper records where its Tart login came from at each start, and the tart shim
	// when it fetches one for a pull (not a secret).
	if b, err := os.ReadFile(registrySourcePath(opts)); err == nil {
		switch strings.TrimSpace(string(b)) {
		case "control-plane":
			return &CheckResult{Name: "registry-login", OK: true, Detail: "ghcr.io login source: control plane (fetched in memory when the Orchard worker starts and again for each image pull; nothing stored on this Mac)"}
		case "legacy-file":
			return &CheckResult{Name: "registry-login", OK: true, Detail: "ghcr.io login source: legacy file " + credentialPath(opts, registryCredentialName) + " (arm a scoped credential on the control plane with `grove registry pull scope --add <owner/name>` to stop storing it here)"}
		}
	}

	marker := registryLoginMarkerPath(opts, ghcrHost)
	if _, err := os.Stat(marker); err == nil {
		return &CheckResult{Name: "registry-login", OK: true, Detail: "tart login ghcr.io recorded (" + marker + ")"}
	}
	// The worker daemon reads its login from this file, so it is enough even where the Keychain
	// login failed (a `su -` shell has no Keychain).
	credPath := credentialPath(opts, registryCredentialName)
	if _, err := readSecretFileRaw(credPath); err == nil {
		return &CheckResult{Name: "registry-login", OK: true, Detail: "ghcr.io login kept in " + credPath}
	}

	// No login here: that is fine for an image anyone may pull.
	var denied, missing, unknown []string
	for _, image := range images {
		access, _ := opts.anonymousPull(ctx, image)
		switch access {
		case registryauth.PullPublic:
		case registryauth.PullDenied:
			denied = append(denied, image)
		case registryauth.PullMissing:
			missing = append(missing, image)
		default:
			unknown = append(unknown, image)
		}
	}
	switch {
	case len(denied) > 0:
		return &CheckResult{
			Name: "registry-login", OK: false, Person: true, Items: denied,
			Detail: "ghcr.io won't let this Mac pull " + strings.Join(denied, ", ") + " without a login (the package is private, or was never pushed), and this Mac has none",
			Remediation: "make the package public (GitHub -> Packages -> <package> -> Package settings -> Change visibility), " +
				"or arm a read:packages token on the control plane (`pbpaste | grove registry pull enable --user <github-login> --repo <owner/name>`), " +
				"or as a last resort `pbpaste | grove registry login --user <github-login>` on this worker",
		}
	case len(missing) > 0:
		return &CheckResult{
			Name: "registry-login", OK: false, Person: true, Items: missing,
			Detail:      "ghcr.io has no " + strings.Join(missing, ", ") + " (the repository is public, but not that tag)",
			Remediation: "push that tag (docs/IMAGES.md), or point the pool at a tag that exists in fleet.yaml",
		}
	case len(unknown) > 0:
		return &CheckResult{
			Name: "registry-login", OK: true, Warn: true,
			Detail: "couldn't ask ghcr.io whether " + strings.Join(unknown, ", ") + " can be pulled without a login, and this Mac has none; VM creation fails if it can't",
		}
	}
	return &CheckResult{Name: "registry-login", OK: true, Detail: "no login needed: ghcr.io serves " + strings.Join(images, ", ") + " to anyone (public)"}
}

func checkTailscale(ctx context.Context, opts Options) CheckResult {
	bin, err := FindTailscale(opts.lookPath(), opts.exists())
	if err != nil {
		return CheckResult{
			Name:   "tailscale",
			OK:     false,
			Detail: err.Error(),
			Person: true, Remediation: "install the standalone Tailscale client and run `tailscale up`",
			Run: setupRun(opts),
		}
	}
	st, err := GetTailscaleStatus(ctx, ExecRunner{}, bin)
	if err != nil {
		return CheckResult{Name: "tailscale", OK: false, Detail: err.Error(), Person: true, Remediation: "run `tailscale up`", Run: setupRun(opts)}
	}
	if st.BackendState != "Running" {
		return CheckResult{
			Name:   "tailscale",
			OK:     false,
			Detail: "backend state: " + st.BackendState,
			Person: true, Remediation: "run `tailscale up`", Run: setupRun(opts),
		}
	}
	return CheckResult{Name: "tailscale", OK: true, Detail: fmt.Sprintf("%s (%s)", st.TailnetIP(), st.Self.DNSName)}
}

// checkHTTPEndpoint GETs base+path with a bounded timeout and an optional bearer token, treating
// any 2xx as healthy. base=="" is reported as not-configured rather than attempted.
func checkHTTPEndpoint(ctx context.Context, name, base, path, token string) CheckResult {
	if base == "" {
		return CheckResult{
			Name:   name,
			OK:     false,
			Detail: "not configured",
			Person: true, Remediation: "run `grove install` to set it, or add it to config.yaml",
		}
	}
	reqCtx, cancel := context.WithTimeout(ctx, httpCheckTimeout)
	defer cancel()

	url := strings.TrimRight(base, "/") + path
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return CheckResult{Name: name, OK: false, Detail: err.Error()}
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := &http.Client{Timeout: httpCheckTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return CheckResult{
			Name:   name,
			OK:     false,
			Detail: fmt.Sprintf("GET %s: %v", url, err),
			Person: true, Remediation: "check the service is running and reachable over the tailnet",
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return CheckResult{
			Name:   name,
			OK:     false,
			Detail: fmt.Sprintf("GET %s: HTTP %d", url, resp.StatusCode),
			Person: true, Remediation: "check the service logs",
		}
	}
	return CheckResult{Name: name, OK: true, Detail: fmt.Sprintf("GET %s: HTTP %d", url, resp.StatusCode)}
}

// checkMacOSCPUFingerprint warns when any macOS Nomad client node in the cluster is fingerprinting
// an implausibly low cpu.totalcompute (Node.CPUMHz) — the Apple Silicon fingerprinter bug that
// makes every job placement fail with DimensionExhausted cpu. internal/fleet/scripts.go's
// StartupScript is supposed to override this at boot (see nomadMetaScript's cpu_total_compute),
// so seeing it this low means that override either didn't run or didn't take effect (e.g. the
// Nomad client wasn't restarted after grove-meta.hcl was written).
//
// This is best-effort: any error reaching Nomad is reported as OK/skipped rather than failing the
// check outright, since the "nomad" checkHTTPEndpoint check above already reports Nomad
// reachability — this check would just be noise duplicating that failure.
func checkMacOSCPUFingerprint(ctx context.Context, cfg *config.Config) CheckResult {
	const name = "macos-cpu-fingerprint"
	if cfg == nil || cfg.Nomad.URL == "" {
		return CheckResult{Name: name, OK: true, Detail: "nomad not configured (skipped)"}
	}

	nc, err := wire.NewNomadClient(cfg.Nomad)
	if err != nil {
		return CheckResult{Name: name, OK: true, Detail: "could not build nomad client (skipped): " + err.Error()}
	}

	reqCtx, cancel := context.WithTimeout(ctx, macOSCPUFingerprintCheckTimeout)
	defer cancel()
	nodes, err := nc.ListNodes(reqCtx)
	if err != nil {
		return CheckResult{Name: name, OK: true, Detail: "could not list nomad nodes (skipped): " + err.Error()}
	}

	var low []string
	for _, n := range nodes {
		// Zero on any node is no CPU fingerprint at all (arm64 Linux has no MHz in
		// /proc/cpuinfo): nothing fits there either.
		lowMacOS := n.NodeClass == "macos" && n.CPUMHz > 0 && n.CPUMHz < minMacOSCPUTotalCompute
		if lowMacOS || n.CPUMHz == 0 {
			low = append(low, fmt.Sprintf("%s(cpu.totalcompute=%d)", n.Name, n.CPUMHz))
		}
	}
	if len(low) > 0 {
		return CheckResult{
			Name:   name,
			OK:     false,
			Detail: "implausibly low CPU fingerprint on: " + strings.Join(low, ", "),
			Person: true, Remediation: "jobs will fail to place with DimensionExhausted cpu — see docs/OPERATIONS.md \"jobs pending with DimensionExhausted cpu\" (set cpu_total_compute in grove-meta.hcl and restart the node's Nomad client)",
		}
	}
	return CheckResult{Name: name, OK: true, Detail: "no undersized CPU fingerprints found"}
}

// checkSandboxHost reports whether a sealed pool's jobs (fleet.yaml network: isolated) have
// somewhere to run: a ready Nomad node advertising grove_sandbox_host, i.e. the control plane's
// own client (see RenderNomadServerConfig), where `grove sandbox run` drives them. Skipped (OK)
// when no pool is sealed.
func checkSandboxHost(ctx context.Context, cfg *config.Config) CheckResult {
	const name = "sandbox-host"
	if cfg == nil || cfg.Fleet == "" || cfg.Nomad.URL == "" {
		return CheckResult{Name: name, OK: true, Detail: "no fleet or nomad configured (skipped)"}
	}
	spec, err := fleet.Load(cfg.Fleet)
	if err != nil {
		return CheckResult{Name: name, OK: true, Detail: "could not read the fleet spec (skipped): " + err.Error()}
	}
	var sealed []string
	for _, pool := range spec.Pools {
		if pool.Isolated() {
			sealed = append(sealed, pool.Name)
		}
	}
	if len(sealed) == 0 {
		return CheckResult{Name: name, OK: true, Detail: "no sealed pools"}
	}

	nc, err := wire.NewNomadClient(cfg.Nomad)
	if err != nil {
		return CheckResult{Name: name, OK: false, Detail: "could not build nomad client: " + err.Error()}
	}
	reqCtx, cancel := context.WithTimeout(ctx, macOSCPUFingerprintCheckTimeout)
	defer cancel()
	nodes, err := nc.ListNodes(reqCtx)
	if err != nil {
		return CheckResult{Name: name, OK: false, Detail: "could not list nomad nodes: " + err.Error()}
	}
	for _, n := range nodes {
		if n.Meta["grove_sandbox_host"] == "true" && n.Status == "ready" {
			return CheckResult{Name: name, OK: true, Detail: fmt.Sprintf("%s runs sealed pools' jobs (%s)", n.Name, strings.Join(sealed, ", "))}
		}
	}
	return CheckResult{
		Name:   name,
		OK:     false,
		Detail: fmt.Sprintf("no ready Nomad node runs sealed pools' jobs, so jobs for %s stay pending", strings.Join(sealed, ", ")),
		Person: true, Run: []string{"install", "--role", "control-plane"}, Remediation: "re-run `grove install --role control-plane` on the control plane: it sets up and registers the sandbox-host Nomad client (com.grove.nomad-sandbox-client / grove-nomad-sandbox-client) that drives sealed VMs",
	}
}

// checkNomadTLS flags a Nomad endpoint without mutual TLS (anything that reaches the server's RPC
// port could then register as a node and be handed jobs), and certificates close to expiry.
func checkNomadTLS(ep config.Endpoint, now time.Time) CheckResult {
	const name = "nomad-tls"
	if ep.URL == "" {
		return CheckResult{Name: name, OK: true, Detail: "nomad not configured (skipped)"}
	}
	if !strings.HasPrefix(ep.URL, "https://") || ep.CACert == "" {
		return CheckResult{
			Name:   name,
			OK:     false,
			Detail: "Nomad runs without mutual TLS: anything that reaches its RPC port can register as a node and receive jobs",
			Person: true, Run: []string{"install", "--role", "control-plane"}, Remediation: "re-run `grove install --role control-plane` on the control plane (it creates grove's Nomad CA and turns on mTLS and strict client introduction)",
		}
	}
	files := map[string]string{"caCert": ep.CACert, "clientCert": ep.ClientCert, "nodeCert": ep.NodeCert}
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var soonest time.Time
	for _, key := range keys {
		path := files[key]
		if path == "" {
			continue
		}
		expiry, err := pki.Expiry(path)
		if err != nil {
			return CheckResult{Name: name, OK: false, Detail: fmt.Sprintf("nomad.%s: %v", key, err),
				Person: true, Run: []string{"install", "--role", "control-plane"}, Remediation: "re-run `grove install --role control-plane` to recreate the Nomad certificates"}
		}
		if now.After(expiry.Add(-pki.RenewBefore)) {
			return CheckResult{Name: name, OK: false, Detail: fmt.Sprintf("nomad.%s (%s) expires %s", key, path, expiry.Format(time.DateOnly)),
				Person: true, Run: []string{"install", "--role", "control-plane"}, Remediation: "re-run `grove install --role control-plane` to renew it; the fleet then recreates its VMs with the new certificate"}
		}
		if soonest.IsZero() || expiry.Before(soonest) {
			soonest = expiry
		}
	}
	return CheckResult{Name: name, OK: true, Detail: "mutual TLS on; certificates valid until " + soonest.Format(time.DateOnly)}
}

// workerInstalled reports whether this Mac has a worker: its LaunchDaemon, a LaunchAgent from an
// earlier grove, or the wrapper either runs.
func workerInstalled(opts Options) bool {
	daemon := filepath.Join(opts.launchDaemonsDir(), orchardWorkerLabel+".plist")
	if OtherUsersWorker(opts) != "" {
		daemon = "" // the LaunchDaemon is another account's worker, not this one's
	}
	for _, p := range []string{
		daemon,
		legacyAgentPlist(opts, orchardWorkerLabel),
		workerWrapperPath(opts),
	} {
		if p == "" {
			continue
		}
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

// OtherUsersWorker is the account this Mac's installed Orchard worker LaunchDaemon runs as, when
// that is not the account this grove runs as (or opts.User), else "". The plist is root-owned in
// /Library/LaunchDaemons, so what it says can be relied on.
func OtherUsersWorker(opts Options) string {
	b, err := os.ReadFile(filepath.Join(opts.launchDaemonsDir(), orchardWorkerLabel+".plist"))
	if err != nil {
		return ""
	}
	m := plistUserNameRE.FindSubmatch(b)
	if m == nil {
		return ""
	}
	owner := html.UnescapeString(string(m[1]))
	me, err := opts.workerUser()
	if err != nil || owner == "" || owner == "root" || owner == me {
		return ""
	}
	return owner
}

// checkServiceUnits reports whether grove's launchd jobs (macOS: per-user agents, and system
// daemons such as the worker's) or systemd --user units (Linux) are present on disk. It doesn't
// require knowing the role: it just lists what it finds.
func checkServiceUnits(opts Options) CheckResult {
	var dirs []string
	var pattern string
	if opts.goos() == "darwin" {
		dirs = []string{opts.LaunchAgentsDir(), opts.launchDaemonsDir()}
		pattern = "com.grove.*.plist"
	} else {
		dirs = []string{opts.SystemdUserDir()}
		pattern = "grove-*.service"
	}
	var matches []string
	for _, dir := range dirs {
		found, _ := filepath.Glob(filepath.Join(dir, pattern))
		matches = append(matches, found...)
	}
	if len(matches) == 0 {
		return CheckResult{
			Name:        "service-units",
			OK:          false,
			Detail:      fmt.Sprintf("none found under %s", strings.Join(dirs, " or ")),
			Remediation: "run `grove install --role worker|control-plane`",
		}
	}
	names := make([]string, len(matches))
	for i, m := range matches {
		names[i] = filepath.Base(m)
	}
	return CheckResult{Name: "service-units", OK: true, Detail: strings.Join(names, ", ")}
}

// doctorTart is the tart doctor asks: the Grove Tart shim the worker runs, by absolute path, when
// it is installed, else a tart on PATH. The worker's wrapper puts the shim first on its own PATH,
// which a login shell's PATH never has, so looking only on PATH reported "tart: not installed" on
// a worker that runs nothing but the Grove Tart copy (the Studio, 2026-11-24).
func doctorTart(opts Options) (string, bool) {
	if info, err := os.Stat(groveTartShimPath(opts)); err == nil && info.Mode().IsRegular() {
		return groveTartShimPath(opts), true
	}
	if _, err := opts.lookPath()("tart"); err == nil {
		return "tart", true
	}
	return "", false
}

// checkTart reports whether Tart is installed and, if so, how many macOS VM slots (grove's
// "macos-*" pool VMs) are currently running against Apple's 2-VM-per-host cap.
func checkTart(ctx context.Context, r Runner, opts Options) []CheckResult {
	tart, ok := doctorTart(opts)
	if !ok {
		return []CheckResult{{
			Name:        "tart",
			OK:          false,
			Detail:      "not installed",
			Remediation: "run `grove doctor --fix`",
		}}
	}
	results := []CheckResult{{Name: "tart", OK: true, Detail: "installed"}}
	if have, old := tartOutdated(ctx, r, opts); old {
		results[0] = CheckResult{Name: "tart", OK: false,
			Detail:      fmt.Sprintf("Tart %s is older than %s: grove's Orchard passes options it refuses, so every VM here fails at launch", have, TartVersion),
			Remediation: "run `grove doctor --fix` (it updates Tart; a grove update does too)"}
	} else if have != "" {
		results[0].Detail = "installed, " + have
	}

	stdout, _, err := r.Run(ctx, tart, "list", "--format", "json")
	if err != nil {
		results = append(results, CheckResult{
			Name:   "tart-vm-slots",
			OK:     false,
			Detail: fmt.Sprintf("`tart list` failed: %v", err),
			Person: true, Remediation: "run `tart list` manually to see what's wrong",
		})
		return append(results, checkTartDiskFree(opts))
	}
	running, err := countRunningMacOSVMs(stdout)
	if err != nil {
		results = append(results, CheckResult{Name: "tart-vm-slots", OK: false, Detail: err.Error()})
	} else {
		results = append(results, CheckResult{
			Name:   "tart-vm-slots",
			OK:     running <= maxMacOSVMSlots,
			Detail: fmt.Sprintf("%d/%d macOS VM slots used", running, maxMacOSVMSlots),
			Person: true, Remediation: "recycle or delete a macOS VM: `grove` fleet reconciler will recreate it",
		})
	}
	return append(results, checkTartDiskFree(opts))
}

// tartVM mirrors Tart's `tart list --format json` VMInfo struct.
type tartVM struct {
	Source  string `json:"Source"`
	Name    string `json:"Name"`
	Running bool   `json:"Running"`
	State   string `json:"State"`
}

func countRunningMacOSVMs(jsonOutput string) (int, error) {
	var vms []tartVM
	if err := json.Unmarshal([]byte(jsonOutput), &vms); err != nil {
		return 0, fmt.Errorf("parse tart list output: %w", err)
	}
	n := 0
	for _, vm := range vms {
		if vm.Running && strings.HasPrefix(vm.Name, "macos-") {
			n++
		}
	}
	return n, nil
}

// FreeGiB is the space this user can still write on dir's volume.
func FreeGiB(dir string) (float64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dir, &stat); err != nil {
		return 0, err
	}
	return float64(uint64(stat.Bavail)*uint64(stat.Bsize)) / (1 << 30), nil
}

func checkTartDiskFree(opts Options) CheckResult {
	dir := TartHome(opts)
	freeGiB, err := FreeGiB(dir)
	if err != nil {
		return CheckResult{Name: "tart-disk-free", OK: true, Detail: fmt.Sprintf("could not stat %s: %v (skipped)", dir, err)}
	}
	ok := freeGiB >= minTartDiskFreeGiB
	r := CheckResult{Name: "tart-disk-free", OK: ok, Detail: fmt.Sprintf("%.1f GiB free under %s", freeGiB, dir)}
	if !ok {
		r.Remediation = "delete unused images/VMs: `tart list`, `tart delete <name>`"
	}
	return r
}

// checkListen fails when `grove serve` is configured to listen anywhere but loopback or the
// tailnet; serve refuses to start in that case too (tsauth.CheckListen).
func checkListen(ctx context.Context, listen string) CheckResult {
	if err := tsauth.CheckListen(ctx, listen, nil); err != nil {
		return CheckResult{
			Name:   "grove-listen",
			OK:     false,
			Detail: err.Error(),
			Person: true, Remediation: "`grove config set server.listen <tailnet-ip>:6120`, then restart grove serve",
		}
	}
	return CheckResult{Name: "grove-listen", OK: true, Detail: listen + " (tailnet or loopback only)"}
}

// checkLocalSocket reports whether grove serve's local socket (server.socket) is up.
func checkLocalSocket(path string, users []string) CheckResult {
	const name = "grove-socket"
	if len(users) == 0 {
		return CheckResult{Name: name, OK: false, Detail: "server.socket is set but server.socketUsers is empty, so grove serve won't start",
			Person: true, Remediation: "`grove config set server.socketUsers <macOS user Argos runs as>`"}
	}
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&os.ModeSocket == 0 {
		return CheckResult{Name: name, OK: false, Detail: path + " is not a socket yet", Person: true, Remediation: "restart grove serve"}
	}
	return CheckResult{Name: name, OK: true, Detail: fmt.Sprintf("%s, for %s only, token required", path, strings.Join(users, ", "))}
}

// checkOtherUsersWorker covers doctor run by an account that is not the worker's on a worker Mac
// (the operator's own account, with the worker installed for e.g. argos). Nothing of the worker is
// in this user's home, so every worker check is skipped, and doctor came out all green on a Mac
// whose rootless worker had not run since a reboot (g-macbook-m5, 2026-12-04). The VM firewall
// LaunchDaemon, which only a worker install puts there, says this is a worker Mac; the process
// list, which any user can read, says whether an Orchard worker runs on it and as whom. Returns
// nil on a Mac that is not a worker.
func checkOtherUsersWorker(ctx context.Context, r Runner, opts Options) *CheckResult {
	owner := OtherUsersWorker(opts)
	if _, installed := hostFirewallPaths(opts); !fileExists(installed) && owner == "" {
		return nil
	}
	const name = "worker"
	var run []string
	if owner != "" {
		// An admin's `grove setup --user` reconciles that account's worker: its own steps as it,
		// the root steps through one sudo.
		run = []string{"setup", "--user", owner}
	}
	stdout, _, err := r.Run(ctx, "/bin/ps", "-axo", "user=,command=")
	if err != nil {
		return &CheckResult{Name: name, OK: false, Detail: "this Mac has grove's VM firewall, but `ps` failed: " + err.Error()}
	}
	if users := orchardWorkerUsers(stdout); len(users) > 0 {
		detail := fmt.Sprintf("runs as %s; `sudo -u %s -H grove doctor` checks it", strings.Join(users, ", "), users[0])
		if owner != "" {
			detail += "; `grove doctor --fix` here repairs it"
		}
		return &CheckResult{Name: name, OK: true, Detail: detail}
	}
	if owner != "" {
		return &CheckResult{
			Name: name, OK: false,
			Detail: "this Mac's worker is installed to run as " + owner + ", but it isn't running",
			Person: true, Run: run, Remediation: "run `grove setup --user " + owner + "` from an admin account: it checks and repairs " + owner + "'s worker",
		}
	}
	return &CheckResult{
		Name: name, OK: false,
		Detail: "this is a worker Mac (" + hostFirewallLabel + " is installed) but no Orchard worker runs on it, " +
			"under any account, so the control plane shows it offline. A worker installed with --rootless runs only " +
			"while its user is logged in at the Mac, so it stops at every reboot",
		Person: true, Remediation: "log the worker's user in at the Mac (fast user switching is fine), or, to have it start at " +
			"boot with nobody logged in, " + otherUsersWorkerFix(),
	}
}

// orchardWorkerUsers are the accounts running `orchard worker run` in a `ps -axo user=,command=`
// listing, sorted and without repeats. The worker's wrapper execs Orchard by absolute path (one
// with a space in it: split on whitespace, the binary is still the token ending in /orchard);
// `grep orchard worker run` and the like don't count.
func orchardWorkerUsers(ps string) []string {
	seen := map[string]bool{}
	var users []string
	for _, line := range strings.Split(ps, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		cmd := f[1:]
		for i := 0; i+2 < len(cmd); i++ {
			if strings.Contains(cmd[i], "/") && filepath.Base(cmd[i]) == orchardBinName && cmd[i+1] == "worker" && cmd[i+2] == "run" {
				if !seen[f[0]] {
					seen[f[0]] = true
					users = append(users, f[0])
				}
				break
			}
		}
	}
	sort.Strings(users)
	return users
}

// setupRun is the grove command that does a first setup, or reconciles one, here: `grove setup`
// guides every prerequisite (Tailscale, Apple's Command Line Tools, linger) and the install, so
// doctor offers to run it instead of telling the person a command. nil where setup doesn't run.
func setupRun(opts Options) []string {
	switch opts.goos() {
	case "darwin", "linux":
		return []string{"setup"}
	}
	return nil
}
