package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/gm2211/grove/internal/apiclient"
	"github.com/gm2211/grove/internal/broker"
	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/install"
	"github.com/gm2211/grove/internal/nomadprobe"
	"github.com/gm2211/grove/internal/server"
	"github.com/gm2211/grove/internal/sshprobe"
)

var (
	brokerListen       string
	brokerServer       string
	brokerCADir        string
	brokerSyncInterval time.Duration
)

var brokerCmd = &cobra.Command{
	Use:   "broker",
	Short: "Run this worker's credential broker: the proxy job VMs use, which swaps placeholders for real tokens.",
	Long: `Run this worker's credential broker.

Job VMs on this Mac send their traffic through the broker (HTTPS_PROXY). Requests to GitHub,
Anthropic and OpenAI carry a placeholder ("gph1_…"); the broker swaps it for the real token,
and masks that token in the response, so a job never holds a real credential. Everything else
is tunnelled, to public internet addresses only.

The broker pulls this worker's entries from the control plane with a device credential that
has only the broker scope and is named after the worker. Each entry names the job's VM; the
broker asks this worker's Tart for that VM's address on the bridge and honours the placeholder
only from there, and not at all until the VM has an address. ` + "`grove setup`" + ` gets one when the
control plane approves this Mac, keeps it in a 0600 file under ~/.config/grove/credentials, and
installs the broker as a boot-time LaunchDaemon that runs as the installing user
(com.grove.broker), so there is normally nothing to run by hand.

It listens on the VM bridge address (vmnet's gateway, 192.168.64.1 by default) on port 3128,
waits for that address to exist (vmnet creates the bridge with the first VM), and refuses any
address that isn't private.`,
	Args: cobra.NoArgs,
	RunE: runBroker,
}

func init() {
	brokerCmd.Flags().StringVar(&brokerListen, "listen", "", "IP address to listen on, always on port "+strconv.Itoa(broker.Port)+" (default: the vmnet gateway)")
	brokerCmd.Flags().StringVar(&brokerServer, "server", "", "Grove server URL (default: server.url from the grove config)")
	brokerCmd.Flags().StringVar(&brokerCADir, "ca-dir", "", "directory holding the broker CA (default: <grove config dir>/broker)")
	brokerCmd.Flags().DurationVar(&brokerSyncInterval, "sync-interval", broker.DefaultSyncInterval, "how often to pull entries from the control plane")
	brokerPullLoginCmd.Flags().StringVar(&brokerServer, "server", "", "Grove server URL (default: server.url from the grove config)")
	brokerCmd.AddCommand(brokerPullLoginCmd)
	Root.AddCommand(brokerCmd)
}

// brokerPullLoginCmd is what a worker's Orchard wrapper runs at start: it asks the control plane
// (GET /broker/entries?vmImagePull=1, with this worker's broker credential) for the registry login
// covering its pools' VM images, and prints the user and the token, one per line, on stdout for
// the wrapper to read into TART_REGISTRY_* in memory. It prints nothing and exits non-zero when
// there is nothing to hand over or the control plane can't be reached. Never a flag for the
// token, never a log line with it.
var brokerPullLoginCmd = &cobra.Command{
	Use:    "pull-login",
	Short:  "Print the registry login for this worker's VM images (used by the Orchard worker's wrapper).",
	Hidden: true,
	Args:   cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		serverURL := brokerServer
		if serverURL == "" {
			if cfg, _, err := config.Load(); err == nil {
				serverURL = cfg.Server.URL
			}
		}
		if serverURL == "" {
			return errors.New("no control plane: pass --server, or set server.url in the grove config")
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 10*time.Second)
		defer cancel()
		token, err := config.ResolveBrokerToken(ctx)
		if err != nil {
			return err
		}
		return printVMImagePullLogin(ctx, cmd.OutOrStdout(), apiclient.New(serverURL, token))
	},
}

type vmImagePullFetcher interface {
	BrokerVMImagePull(ctx context.Context) (*server.VMImagePullLogin, error)
}

func printVMImagePullLogin(ctx context.Context, out io.Writer, c vmImagePullFetcher) error {
	login, err := c.BrokerVMImagePull(ctx)
	if err != nil {
		return err
	}
	if login == nil || login.User == "" || login.Token == "" {
		return errors.New("the control plane has no registry login for this worker's VM images")
	}
	if strings.ContainsAny(login.User+login.Token, "\r\n") {
		return errors.New("the control plane sent a malformed registry login")
	}
	_, err = fmt.Fprintf(out, "%s\n%s\n", login.User, login.Token)
	return err
}

func runBroker(cmd *cobra.Command, _ []string) error {
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	listen, err := brokerListenAddr(ctx, brokerListen)
	if err != nil {
		return err
	}
	if err := broker.CheckListenAddr(listen.Addr()); err != nil {
		return err
	}
	caDir := brokerCADir
	if caDir == "" {
		path, err := config.DefaultPath()
		if err != nil {
			return err
		}
		caDir = filepath.Join(filepath.Dir(path), "broker")
	}
	ca, err := broker.LoadOrCreateCA(caDir)
	if err != nil {
		return err
	}
	serverURL := brokerServer
	nomadURL := ""
	if cfg, _, err := config.Load(); err == nil {
		if serverURL == "" {
			serverURL = cfg.Server.URL
		}
		nomadURL = cfg.Nomad.URL
	}
	if serverURL == "" {
		return errors.New("no control plane to sync with: pass --server, or set server.url in the grove config")
	}

	brokerNotJoinedPath = install.NotJoinedPath(install.Options{})
	brokerRequestPath = install.WorkerRequestPath(install.Options{})
	store := broker.NewStore(0)
	unlocks := newKeychainHandoff()
	selfUpdate := newSelfUpdateState()
	selfUpdate.Turn(server.GroveHold) // until the control plane has answered
	tailscale := newTailscaleState()
	sources := brokerSources(install.ExecRunner{})
	brokerVMDisks = cachedVMDisks(5*time.Minute, sources.DiskGB)
	syncer := &broker.Syncer{
		Fetch:    brokerFetch(serverURL, ca.MadeAt(), config.ResolveBrokerToken, unlocks.offer, selfUpdate, tailscale),
		Sources:  sources,
		Store:    store,
		Interval: brokerSyncInterval,
	}
	go unlocks.run(ctx)
	relay := &broker.NomadRelay{Target: nomadRelayTarget(nomadURL, serverURL, lookupNomadHost)}
	proxy := &broker.Proxy{Store: store, CA: ca, Resync: syncer.Resync, Synced: syncer.Synced, NomadRelay: true, Sites: &brokerSites}
	go syncer.Run(ctx)
	// What restarts things here on its own waits until no job runs on this Mac; with no word from
	// the control plane, until no entries: no job is using a credential that a restart would drop.
	gate := func(atMost time.Duration) *idleGate {
		return &idleGate{st: selfUpdate, unknown: func() bool { return store.Len() == 0 }, atMost: atMost, now: time.Now}
	}
	go runAutoUpdate(ctx, "broker", gate(busyRestartWait).idle, restartSelf, selfUpdate, true, nil)
	goBack := gate(busyRestartWait)
	go runWorkerGuard(ctx, selfUpdate, func() bool { return goBack.idle(ctx) }, time.Minute)
	go runTailscaleUpdates(ctx, gate(tailscaleBusyWait).idle, tailscale)
	// Logs, the binaries self-update keeps and Tart's image cache must not fill this Mac's disk.
	go install.WorkerDiskGuard(install.ExecRunner{}, install.Options{}).Run(ctx)

	slog.Info("broker: starting", "listen", listen, "ca", filepath.Join(caDir, "broker-ca.pem"))
	for ctx.Err() == nil {
		if err := waitForLocalAddr(ctx, listen.Addr()); err != nil {
			return nil
		}
		l, err := net.Listen("tcp", listen.String())
		if err != nil {
			slog.Warn("broker: listen failed; retrying", "listen", listen, "err", err)
			sleepCtx(ctx, 5*time.Second)
			continue
		}
		slog.Info("broker: listening", "listen", listen)
		lctx, cancel := context.WithCancel(ctx)
		go func() {
			// vmnet removes the bridge when its last VM stops; start over and wait for it again.
			for lctx.Err() == nil {
				sleepCtx(lctx, 5*time.Second)
				if ok, _ := broker.HasLocalAddr(listen.Addr()); !ok {
					slog.Info("broker: bridge address went away; waiting for it", "addr", listen.Addr())
					cancel()
				}
			}
		}()
		err = proxy.Serve(lctx, relay.Split(lctx, l))
		cancel()
		l.Close()
		if err != nil && ctx.Err() == nil {
			slog.Warn("broker: proxy stopped; restarting", "err", err)
		}
	}
	return nil
}

// brokerSources resolves a job VM's bridge address through the worker's own Tart: the Grove Tart
// shim, by absolute path, the one the worker daemon's wrapper puts first on PATH. Never a bare
// `tart`, which launchd's PATH or Homebrew could answer. With no shim there (not a worker, or not
// installed yet), or no home directory to look for it under, every resolution fails and the broker
// installs no entry.
func brokerSources(r broker.Runner) *broker.TartSources {
	s := &broker.TartSources{Runner: r}
	if _, err := os.UserHomeDir(); err == nil || os.Getenv("GROVE_CONFIG") != "" {
		s.Bin = install.GroveTartPath(install.Options{})
	}
	return s
}

// brokerNotJoinedPath is where brokerFetch writes the control plane's not-joined report for
// `grove doctor`; "" (tests) writes nothing.
var brokerNotJoinedPath string

// brokerVMFirewall is this Mac's VM firewall state for the broker's report, asked at most once a
// minute; tests replace it.
var brokerVMFirewall = cachedVMFirewall(time.Minute, func(ctx context.Context) string {
	return install.VMFirewallState(ctx, install.ExecRunner{}, install.Options{})
})

// brokerHostLoad is how loaded this Mac is, for the broker's report; nil when it can't tell. Tests
// replace it.
var brokerHostLoad = func(ctx context.Context) *fleet.HostLoad {
	return install.HostLoad(ctx, install.ExecRunner{}, install.Options{})
}

// cachedVMFirewall asks check at most once per ttl. "missing" is reported only once two checks in
// a row said so: the control plane deletes this Mac's idle shared VMs on that word, and one odd
// answer (launchctl asked while the loader runs) must not do that.
func cachedVMFirewall(ttl time.Duration, check func(context.Context) string) func(context.Context) string {
	var mu sync.Mutex
	var at time.Time
	var reported string
	misses := 0
	return func(ctx context.Context) string {
		mu.Lock()
		defer mu.Unlock()
		if !at.IsZero() && time.Since(at) < ttl {
			return reported
		}
		at = time.Now()
		switch state := check(ctx); {
		case state != fleet.VMFirewallMissing:
			reported, misses = state, 0
		case misses >= 1:
			reported = state
		default:
			misses++
		}
		return reported
	}
}

// brokerVMDisks is how many GB each of this Mac's running VMs holds, for the broker's report;
// nil when unknown. runBroker points it at the worker's Tart; tests replace it.
var brokerVMDisks = func(context.Context) map[string]int { return nil }

// cachedVMDisks asks Tart at most once per ttl and keeps the last answer through a failure.
func cachedVMDisks(ttl time.Duration, ask func(context.Context) (map[string]int, error)) func(context.Context) map[string]int {
	var mu sync.Mutex
	var at time.Time
	var last map[string]int
	return func(ctx context.Context) map[string]int {
		mu.Lock()
		defer mu.Unlock()
		if !at.IsZero() && time.Since(at) < ttl {
			return last
		}
		at = time.Now()
		if sizes, err := ask(ctx); err == nil {
			last = sizes
		}
		return last
	}
}

// brokerKeychain is this Mac's login keychain state as the worker wrapper last wrote it
// (install.KeychainStateFileName), for the broker's report; "" when there is none. Tests replace it.
var brokerKeychain = func() string {
	dir, err := config.CredentialsDir()
	if err != nil {
		return ""
	}
	return install.ReadKeychainState(filepath.Join(dir, install.KeychainStateFileName))
}

// brokerRequestPath is the worker request file brokerFetch sends; "" (tests) sends none.
var brokerRequestPath string

// brokerFetch pulls this worker's entries from serverURL with the broker credential token
// returns. It reads the credential on first use and keeps it once found: until `grove setup` has
// stored one, every sync fails (and says why) but the broker keeps serving, so job VMs still get
// its CA and plain tunnels. Setup restarts the broker when it stores a new credential.
//
// Each sync also reports this grove's version and self-update state (selfUpdate.Report), and an
// answer asking for an update (an operator's POST /workers/{name}/update) nudges selfUpdate: the
// worker then looks up the latest verified release itself, as its hourly round does. A nil
// selfUpdate reports nothing.
//
// It reports this Mac's Tailscale the same way (tailscale.Report), and an answer asking for a
// Tailscale update (POST /workers/{name}/tailscale/update) nudges tailscale. A nil tailscale
// reports nothing.
func brokerFetch(serverURL string, caMade time.Time, token func(context.Context) (string, error), unlock func(password string), selfUpdate *selfUpdateState, tailscale server.TailscaleUpdater) func(context.Context) ([]broker.Entry, error) {
	var mu sync.Mutex
	var client *apiclient.Client
	// The last answer to a worker request stays in the report, so a waiter that polls the file
	// less often than the broker syncs still sees it.
	var lastRejoin *fleet.RejoinAnswer
	var lastProbe *nomadprobe.Result
	var lastSSH *sshprobe.Result
	return func(ctx context.Context) ([]broker.Entry, error) {
		mu.Lock()
		if client == nil {
			t, err := token(ctx)
			if err != nil {
				mu.Unlock()
				return nil, err
			}
			client = apiclient.New(serverURL, t)
		}
		c := client
		mu.Unlock()
		var report *server.GroveReport
		if selfUpdate != nil {
			r := selfUpdate.Report()
			r.VMFirewall = brokerVMFirewall(ctx)
			r.Keychain = brokerKeychain()
			r.HostLoad = brokerHostLoad(ctx)
			r.OtherSites = brokerSites.Others()
			r.VMDisks = brokerVMDisks(ctx)
			report = &r
		}
		var tsReport *server.TailscaleReport
		if tailscale != nil {
			r := tailscale.Report()
			tsReport = &r
		}
		// A request `grove doctor --fix` left for the control plane (rejoin its not-joined VMs),
		// sent on every sync until the answer comes back with its id.
		var req install.WorkerRequest
		if brokerRequestPath != "" {
			var rerr error
			if req, rerr = install.ReadWorkerRequest(brokerRequestPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				slog.Warn("broker: ignoring an unusable worker request file", "err", rerr)
			}
		}
		resp, err := c.BrokerSyncRequest(ctx, caMade, report, tsReport, req.HeaderValue())
		if err != nil {
			if selfUpdate != nil && ctx.Err() == nil {
				selfUpdate.unreached(time.Now())
			}
			return nil, err
		}
		mu.Lock()
		if resp.Rejoin != nil {
			lastRejoin = resp.Rejoin
		}
		if resp.Probe != nil {
			lastProbe = resp.Probe
		}
		if resp.SSH != nil {
			lastSSH = resp.SSH
		}
		rejoin, probe, ssh := lastRejoin, lastProbe, lastSSH
		mu.Unlock()
		if brokerNotJoinedPath != "" {
			if err := install.WriteNotJoinedReport(brokerNotJoinedPath, resp.NotJoined, resp.VMs, rejoin, probe, ssh, time.Now()); err != nil {
				slog.Debug("broker: cannot write the not-joined report", "err", err)
			}
		}
		// The request file goes once every kind it asked for has its final answer.
		if req.Valid() &&
			(!req.Rejoin || (rejoin != nil && rejoin.ID == req.ID)) &&
			(!req.Probe || (probe != nil && probe.ID == req.ID && probe.Done)) &&
			(!req.SSH || (ssh != nil && ssh.ID == req.ID && ssh.Done)) {
			if err := install.RemoveWorkerRequest(brokerRequestPath); err != nil {
				slog.Warn("broker: cannot delete the answered worker request", "err", err)
			}
		}
		if resp.KeychainUnlock != "" && unlock != nil {
			unlock(resp.KeychainUnlock)
		}
		if selfUpdate != nil {
			selfUpdate.Turn(resp.GroveRollout)
			selfUpdate.heard(resp.JobCheck)
			selfUpdate.ordered(resp.OwnerOrder)
			selfUpdate.heardJobs(resp.JobsRunning)
			if resp.UpdateGrove {
				selfUpdate.Request()
			}
		}
		if resp.UpdateTailscale && tailscale != nil {
			tailscale.Request()
		}
		return resp.Entries, nil
	}
}

// brokerSites is what this broker saw jobs reach beyond the base list, reported on each sync.
var brokerSites broker.Sites

// brokerListenAddr is --listen, or vmnet's gateway, on broker.Port. The port is fixed because the
// job VMs' firewalls open exactly that one.
func brokerListenAddr(ctx context.Context, flag string) (netip.AddrPort, error) {
	if flag != "" {
		a, err := netip.ParseAddr(flag)
		if err != nil {
			return netip.AddrPort{}, fmt.Errorf("--listen %q: want an IP address (the port is always %d): %w", flag, broker.Port, err)
		}
		return netip.AddrPortFrom(a, broker.Port), nil
	}
	gw, err := install.VMNetGateway(ctx, install.ExecRunner{})
	if err != nil {
		return netip.AddrPort{}, err
	}
	return netip.AddrPortFrom(gw, broker.Port), nil
}

// waitForLocalAddr returns once an interface holds a, or ctx's error once it is done.
func waitForLocalAddr(ctx context.Context, a netip.Addr) error {
	logged := false
	for {
		if ok, err := broker.HasLocalAddr(a); err == nil && ok {
			return nil
		}
		if !logged {
			slog.Info("broker: waiting for the VM bridge address (vmnet creates it with the first VM)", "addr", a)
			logged = true
		}
		if err := sleepCtx(ctx, 2*time.Second); err != nil {
			return err
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// nomadRelayTarget is install.NomadRelayTarget (shared with `grove doctor --fix`, which dials the
// same address to see whether this Mac can reach the control plane's Nomad at all).
func nomadRelayTarget(nomadURL, serverURL string, lookup func(ctx context.Context, network, host string) ([]net.IP, error)) func(context.Context) (string, error) {
	return install.NomadRelayTarget(nomadURL, serverURL, lookup)
}
