package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/install"
)

var setupServer string
var setupRegistryUser string
var setupYes bool
var setupAdmin string
var setupNoSudo bool
var setupRootless bool
var setupUser string
var setupFromAdmin bool
var setupGroveBin string
var setupRejoin bool

type joinStart struct {
	ID, Secret, Code string
	ExpiresAt        time.Time
	// ExpiresIn is how many seconds the control plane keeps the request; an older one sends only
	// ExpiresAt, on its own clock.
	ExpiresIn int `json:"expiresIn"`
	// deadline is when this Mac stops waiting, on its own clock (set by createJoin).
	deadline time.Time
}

// defaultJoinWait is the control plane's join TTL, for one that doesn't say.
const defaultJoinWait = 10 * time.Minute

// joinDeadline is when to stop waiting for approval, timed on this Mac's clock from when the
// control plane answered. ExpiresAt is the control plane's clock, so it is used only when the
// control plane is too old to send ExpiresIn, and then only when it is plausible: a clock that
// runs a few minutes apart would otherwise cut the wait short without anyone saying so.
func joinDeadline(start *joinStart, now time.Time) time.Time {
	if start.ExpiresIn > 0 {
		return now.Add(time.Duration(start.ExpiresIn) * time.Second)
	}
	if left := start.ExpiresAt.Sub(now); left > time.Minute && left <= time.Hour {
		return start.ExpiresAt
	}
	return now.Add(defaultJoinWait)
}

// joinWaitMessage says how long setup waits, in minutes, and until when on this Mac's clock.
func joinWaitMessage(deadline, now time.Time) string {
	minutes := int(deadline.Sub(now).Round(time.Minute) / time.Minute)
	unit := "minutes"
	if minutes == 1 {
		unit = "minute"
	}
	return fmt.Sprintf("Waiting up to %d %s (until %s)...", minutes, unit, deadline.Format("15:04"))
}

type joinResult struct {
	Status, ControllerURL, BootstrapToken, ServerURL, ClientToken, DeviceID string
	// BrokerToken is this worker's broker credential. A control plane from before the broker
	// sends none.
	BrokerToken  string
	WorkerOnline bool `json:"workerOnline"`
}

var joinHTTPClient = &http.Client{Timeout: 10 * time.Second}

// joinApproveReplace is `grove join approve --replace`.
var joinApproveReplace bool

func init() {
	setupCmd := &cobra.Command{
		Use: "setup", Short: "Discover and securely join this Mac to Grove.",
		Long: "Discovers an existing Grove control plane on the current Tailscale network, requests approval, installs the worker, and verifies that the control plane can see it.\n\n" +
			"Safe to re-run. On a Mac whose worker is already installed, setup does not join again: it\n" +
			"updates grove to the latest verified release, checks every setup step against what that\n" +
			"grove's setup wants, changes only the steps that differ (including steps a newer grove\n" +
			"added), says what changed since the last setup, and ends with `grove doctor`'s checks.\n" +
			"--rejoin starts over with a new approval and new credentials.",
		RunE: runSetup,
	}
	setupCmd.Flags().StringVar(&setupServer, "server", "", "Grove server URL; normally discovered over Tailscale")
	setupCmd.Flags().BoolVar(&setupYes, "yes", false, "join the discovered control plane without asking, when exactly one answers (several always need --server), and run the root steps through sudo without asking")
	setupCmd.Flags().BoolVar(&setupNoSudo, "no-sudo", false, "never run sudo; print the root steps for an admin")
	setupCmd.Flags().StringVar(&setupAdmin, "admin", "", "admin account to run the root steps through (`su <admin>` then sudo), for an account with no sudo; excludes --no-sudo and --user. Over ssh use `ssh -t`")
	setupCmd.Flags().BoolVar(&setupRootless, "rootless", false, "install the worker with no root, as this user's own LaunchAgents (chosen automatically for a user who isn't an admin; --rootless=false keeps the root-based install; see docs/INSTALL.md)")
	setupCmd.Flags().StringVar(&setupRegistryUser, "registry-user", "", "registry username; password/PAT is read from GROVE_REGISTRY_TOKEN")
	setupCmd.Flags().StringVar(&setupUser, "user", "", "run from an admin account: set this Mac up as a worker that runs as this (standard) user, with one sudo password prompt and no `su`")
	setupCmd.Flags().BoolVar(&setupRejoin, "rejoin", false, "join again (new approval, new credentials) even though this Mac's worker (or, with --user, that user's) is already installed, instead of reconciling it in place")
	// --from-admin and --grove-bin are how `grove setup --user` runs the worker user's half; the
	// join result arrives on stdin.
	setupCmd.Flags().BoolVar(&setupFromAdmin, "from-admin", false, "")
	setupCmd.Flags().StringVar(&setupGroveBin, "grove-bin", "", "")
	_ = setupCmd.Flags().MarkHidden("from-admin")
	_ = setupCmd.Flags().MarkHidden("grove-bin")
	for _, hook := range setupFlagHooks {
		hook(setupCmd)
	}
	Root.AddCommand(setupCmd)

	joinCmd := &cobra.Command{Use: "join", Short: "Approve Grove enrollment requests."}
	approve := &cobra.Command{Use: "approve CODE", Args: cobra.ExactArgs(1), Short: "Approve one pending computer", RunE: runJoinApprove,
		Long: "Approve one pending computer. Its broker credential is bound to the tailnet address (and\n" +
			"Tailscale node) the request came from.\n\n" +
			"A request that uses the name of a worker that already exists, from a machine that worker's\n" +
			"broker credential is not bound to, is refused: approving it would hand that machine the\n" +
			"worker's name and its jobs' credentials. The refusal names the address asking. If that is\n" +
			"the same Mac (it enrolled before credentials were bound, or its tailnet address changed) or\n" +
			"its replacement, approve with --replace.\n\n" +
			"So is a request from a worker's own address while that worker is running (its broker polled\n" +
			"in the last 5 minutes): the address says which machine asks, not who on it, so approve it\n" +
			"with --replace only if you ran `grove setup` on that Mac yourself just now."}
	approve.Flags().StringVar(&setupServer, "server", "", "Grove server URL; defaults to configured server")
	approve.Flags().BoolVar(&joinApproveReplace, "replace", false, "approve even though a worker by this name already exists and its broker credential is bound to another machine (or to none), or the worker is running at the address asking")
	joinCmd.AddCommand(approve)
	Root.AddCommand(joinCmd)
}

// setupFlagHooks add flags to `grove setup` from other files (setup_remote.go). Go runs a
// package's init functions file by file in name order, so they register from a var initialiser.
var setupFlagHooks []func(*cobra.Command)

func runSetup(cmd *cobra.Command, _ []string) error {
	if setupRemote != "" {
		return runSetupRemote(cmd)
	}
	if setupFromAdmin {
		return runSetupFromAdmin(cmd)
	}
	switch runtimeOS() {
	case "darwin":
	case "linux":
		return runSetupLinux(cmd)
	default:
		return errors.New("`grove setup` joins Apple Silicon worker Macs and sets up Linux control planes")
	}
	if err := checkAdminFlag(setupAdmin, setupNoSudo); err != nil {
		return err
	}
	if setupAdmin != "" && setupUser != "" {
		return errors.New("--admin is for the worker account that has no sudo; --user already runs from an admin account, drop --admin")
	}
	r := install.ExecRunner{}
	installedHere := install.WorkerInstalledHere(install.Options{})
	other, otherOK := install.FindInstalledWorker(install.Options{})
	if err := runPrerequisites(cmd, "darwin", !installedHere && !otherOK); err != nil {
		return err
	}
	if setupUser == "" && !setupRejoin && !installedHere && setupAdmin == "" && !setupNoSudo {
		if !otherOK {
			if u := install.OtherUsersWorker(install.Options{}); u != "" {
				other, otherOK = install.InstalledWorker{User: u}, true
			}
		}
		if otherOK && other.User != wizardCurrentUser() && canAdminister(cmd.Context(), wizardRunner, "darwin") {
			// This admin set the Mac up for another account before: reconcile that one.
			fmt.Fprintf(cmd.OutOrStdout(), "This Mac's worker runs as %s; reconciling it (`grove setup --user %s`).\n", other.User, other.User)
			setupUser = other.User
		} else if !otherOK {
			account, err := chooseAccount(cmd, "darwin")
			if err != nil {
				return err
			}
			setupUser = account
		}
	}
	var target *workerTarget
	if setupUser != "" {
		if setupNoSudo {
			return errors.New("--user runs the root steps through sudo; drop --no-sudo, or run `grove setup` as that user")
		}
		if setupRootless {
			return errors.New("--rootless is for the user the worker runs as: run `grove setup --rootless` as that user, with no --user")
		}
		var err error
		if target, err = lookupWorkerTarget(cmd.Context(), r, setupUser); err != nil {
			return err
		}
		inst, ok := install.FindInstalledWorker(target.options())
		if !ok && !setupRejoin && install.OtherUsersWorker(install.Options{}) == target.User {
			// Its Orchard worker daemon is installed but not the whole pair (no broker yet, say):
			// still that user's worker, repaired in place, never a second join.
			inst, ok = install.InstalledWorker{User: target.User}, true
		}
		if ok && inst.User == target.User && !setupRejoin {
			if s := strings.TrimRight(setupServer, "/"); s != "" && s != inst.ServerURL {
				return fmt.Errorf("%s's worker is already joined to %s; pass --rejoin to join %s instead", target.User, inst.ServerURL, s)
			}
			return repairForUser(cmd, r, target, inst)
		}
	} else if !setupRejoin && installedHere {
		return reconcileSetup(cmd)
	}
	st, err := ensureTailscale(cmd.Context(), newTailscaleSetup(r, cmd.OutOrStdout()))
	if err != nil {
		return err
	}
	serverURL := strings.TrimRight(setupServer, "/")
	if serverURL == "" {
		var candidates []groveCandidate
		candidates, st = discoverGroveWaiting(cmd.Context(), st, defaultTailscaleRefresh(r), probeGrove, cmd.OutOrStdout(), groveDiscoveryWait, groveDiscoveryPoll)
		if len(candidates) == 0 {
			return noGroveFound(st)
		}
		serverURL, err = chooseGrove(candidates, cmd.InOrStdin(), cmd.OutOrStdout(), stdinIsTerminal(), setupYes)
		if err != nil {
			return err
		}
	}
	if target != nil {
		// The one password prompt, before the approval wait; kept alive until setup returns.
		stop, err := startSudoSession(cmd.Context(), r, stdinIsTerminal(), setupYes)
		if err != nil {
			return err
		}
		defer stop()
	}
	joinOpts := install.Options{}
	if target != nil {
		joinOpts = target.options()
	}
	host := setupJoinName(joinOpts, os.Hostname)
	start, err := createJoin(cmd.Context(), serverURL, host, st.TailnetIP())
	if err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Found Grove at %s.\n\nApproval required. On control-plane machine, run:\n\n  grove join approve %s\n\n%s\n", serverURL, start.Code, joinWaitMessage(start.deadline, time.Now()))
	result, err := waitForJoin(cmd.Context(), serverURL, start, cmd.ErrOrStderr())
	if err != nil {
		return err
	}
	if result.ControllerURL == "" || result.BootstrapToken == "" {
		return errors.New("control plane approved join but returned incomplete worker credentials")
	}
	if target != nil {
		if result.BrokerToken == "" {
			fmt.Fprintln(cmd.ErrOrStderr(), "warning: the control plane sent no broker credential, so jobs on this Mac can't use credentials yet. Update Grove on the control plane, then run `grove setup --user` again.")
		}
		outcome, err := setupForUser(cmd.Context(), r, target.options(), handoffFor(result, os.Getenv("GROVE_REGISTRY_TOKEN")), setupRegistryUser, install.RootOptions{
			Interactive: stdinIsTerminal(), Yes: setupYes, In: cmd.InOrStdin(), Out: cmd.OutOrStdout(),
		})
		if err != nil {
			return err
		}
		if outcome == install.RootPrinted {
			return fmt.Errorf("the root steps are not done yet: run the block printed above, then `grove setup --user %s` again to finish", target.User)
		}
		if err := waitForWorker(cmd.Context(), result.ServerURL, start); err != nil {
			return fmt.Errorf("worker installed but not yet visible: %w. Check %s/Library/Logs/grove/orchard-worker.err.log, then run `grove setup --user %s` again", err, target.Home, target.User)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "\nGrove worker %q (running as %s) is online and discoverable.\n", host, target.User)
		return setupVerifyNomad(cmd.Context(), r, cmd.OutOrStdout(), target.User, target.GroveBin)
	}
	opts := install.Options{
		Role: install.RoleWorker, Softnet: true, Controller: result.ControllerURL, ServerURL: result.ServerURL,
		Token: result.BootstrapToken, BrokerToken: result.BrokerToken, RegistryUser: setupRegistryUser,
		RegistryToken: os.Getenv("GROVE_REGISTRY_TOKEN"),
	}
	opts.Rootless, opts.NoAutoRootless = rootlessFlag(cmd, setupRootless)
	if result.BrokerToken == "" {
		fmt.Fprintln(cmd.ErrOrStderr(), "warning: the control plane sent no broker credential, so jobs on this Mac can't use credentials yet. Update Grove on the control plane, then run `grove setup` here again.")
	}
	rootOutcome, err := applyInstall(cmd, opts, false, setupYes, setupNoSudo, setupAdmin)
	if err != nil {
		return err
	}
	if result.ClientToken == "" || result.DeviceID == "" {
		return errors.New("control plane approved join but returned incomplete dispatcher credentials")
	}
	if err := saveJoinedServer(cmd.Context(), r, cmd.ErrOrStderr(), result.ServerURL, result.DeviceID, result.ClientToken, true); err != nil {
		return err
	}
	if rootOutcome == install.RootPrinted {
		return errors.New("the root steps are not done yet: an admin must run the block printed above, then run `grove setup` again to finish (the worker cannot come online before that)")
	}
	if err := waitForWorker(cmd.Context(), result.ServerURL, start); err != nil {
		return fmt.Errorf("worker installed but not yet visible: %w. Check ~/Library/Logs/grove/orchard-worker.err.log; if the root steps block above was not run, an admin must run it first. Setup will finish after rerun", err)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "\nGrove worker %q is online and discoverable. This device can view and dispatch jobs. Run `grove ui` to open Map.\n", host)
	return setupVerifyNomad(cmd.Context(), r, cmd.OutOrStdout(), "", "")
}

var runtimeOS = func() string { return runtime.GOOS }

// setupJoinName is the worker name a join asks for: the name this user's worker is already
// installed under, when it has one, else the Mac's hostname. A re-run that joined under the
// hostname instead (often just "Mac") left the installed worker running under its own name with
// credentials for another, and the control plane refused it ("a worker account can act only on its
// own worker"): the Mac dropped out of the fleet.
func setupJoinName(opts install.Options, hostname func() (string, error)) string {
	if name := install.InstalledWorkerName(opts); name != "" {
		return name
	}
	h, _ := hostname()
	return h
}

// groveCandidate is one tailnet peer that answered like a Grove control plane.
type groveCandidate struct {
	URL  string // http://<tailnet-ip>:6130
	Name string // the peer's MagicDNS name, for the operator to recognise
}

// probeGrove reports whether base answers /api/v1/healthz like a Grove control plane.
func probeGrove(ctx context.Context, base string) bool {
	client := &http.Client{Timeout: 1200 * time.Millisecond}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/healthz", nil)
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var body struct {
		Version string `json:"version"`
		Orchard string `json:"orchard"`
		Nomad   string `json:"nomad"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body)
	return err == nil && (body.Orchard != "" || body.Nomad != "")
}

// discoverGrove probes every online tailnet peer (and this machine) on :6130 and returns all that
// answer like Grove, sorted for a stable listing. It never picks one: see chooseGrove.
func discoverGrove(ctx context.Context, st *install.TailscaleStatus, probe func(context.Context, string) bool) []groveCandidate {
	type target struct{ ip, name string }
	var targets []target
	for name, peerIPs := range st.TailnetPeers() {
		for _, ip := range peerIPs {
			targets = append(targets, target{ip, name})
		}
	}
	if st.TailnetIP() != "" {
		targets = append(targets, target{st.TailnetIP(), st.Self.DNSName + " (this machine)"})
	}
	var found []groveCandidate
	for _, t := range targets {
		if net.ParseIP(t.ip) == nil || strings.Contains(t.ip, ":") {
			continue
		}
		base := "http://" + net.JoinHostPort(t.ip, "6130")
		if probe(ctx, base) {
			found = append(found, groveCandidate{URL: base, Name: strings.TrimSuffix(t.name, ".")})
		}
	}
	sort.Slice(found, func(i, j int) bool { return found[i].URL < found[j].URL })
	return found
}

var stdinIsTerminal = func() bool {
	// A real terminal, not just a character device: /dev/null is one too.
	return term.IsTerminal(int(os.Stdin.Fd()))
}

// chooseGrove turns discovery results into the server setup will enrol with. A discovered peer is
// only a tailnet node answering plain HTTP on :6130, so setup never silently trusts one: a single
// candidate is shown and needs confirmation (or --yes); several are listed and the operator picks
// one (or passes --server). Without a terminal and without --yes/--server it refuses.
func chooseGrove(found []groveCandidate, in io.Reader, out io.Writer, interactive, yes bool) (string, error) {
	switch len(found) {
	case 0:
		return "", errors.New("no Grove control plane answered on this tailnet; rerun with `grove setup --server http://<control-plane>:6130`")
	case 1:
		c := found[0]
		fmt.Fprintf(out, "Found a grove control plane on your tailnet: %s (%s, %s).\n", machineName(c.Name), c.Name, c.URL)
		if yes {
			return c.URL, nil
		}
		if !interactive {
			return "", fmt.Errorf("refusing to enrol with a discovered control plane unattended; confirm it is yours, then rerun with `--yes` or `--server %s`", c.URL)
		}
		fmt.Fprintf(out, "Is %s yours? Answer y to join it: this Mac asks it for approval, then runs its jobs. [y/N] ", machineName(c.Name))
		answer, _ := bufio.NewReader(in).ReadString('\n')
		switch strings.ToLower(strings.TrimSpace(answer)) {
		case "y", "yes":
			return c.URL, nil
		}
		return "", fmt.Errorf("setup stopped: nothing was sent to %s. If it isn't your control plane, take it off your tailnet (or out of grove) and run `grove setup` again", machineName(c.Name))
	}
	var list strings.Builder
	for i, c := range found {
		fmt.Fprintf(&list, "  %d) %s  (%s, %s)\n", i+1, machineName(c.Name), c.Name, c.URL)
	}
	fmt.Fprintf(out, "Several tailnet peers answer like a Grove control plane:\n\n%s\n", list.String())
	if !interactive {
		return "", fmt.Errorf("multiple Grove control planes found; rerun with `grove setup --server URL` naming the one to join")
	}
	fmt.Fprintf(out, "Which one should this Mac join? [1-%d, anything else cancels] ", len(found))
	answer, _ := bufio.NewReader(in).ReadString('\n')
	n, err := strconv.Atoi(strings.TrimSpace(answer))
	if err != nil || n < 1 || n > len(found) {
		return "", errors.New("setup stopped: nothing was sent; run `grove setup` again and pick one by its number")
	}
	return found[n-1].URL, nil
}

func createJoin(ctx context.Context, serverURL, name, ip string) (*joinStart, error) {
	body, _ := json.Marshal(map[string]string{"name": name, "tailnetIp": ip})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, serverURL+"/api/v1/join/requests", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := joinHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request Grove enrollment: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if resp.StatusCode == http.StatusNotFound {
			return nil, errors.New("control plane needs guided-enrollment support. On that machine run `brew upgrade grove`, restart `com.grove.server`, then rerun `grove setup`")
		}
		return nil, fmt.Errorf("request Grove enrollment: %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	var out joinStart
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	out.deadline = joinDeadline(&out, time.Now())
	return &out, nil
}

// joinPollInterval is how often setup asks whether it has been approved.
var joinPollInterval = 2 * time.Second

// waitForJoin polls until the request is approved or start.deadline passes. A poll that fails
// on the way (a dropped connection, a timeout, the control plane restarting) is retried until
// then: one blip must not end a wait the operator is in the middle of answering. Only an answer
// that the request is gone ends it early, and it says so.
func waitForJoin(ctx context.Context, serverURL string, start *joinStart, warn io.Writer) (*joinResult, error) {
	deadline := time.NewTimer(time.Until(start.deadline))
	defer deadline.Stop()
	ticker := time.NewTicker(joinPollInterval)
	defer ticker.Stop()
	var lastErr error
	for {
		result, pending, err := pollJoin(ctx, serverURL, start)
		var pe *joinPollError
		switch {
		case err == nil && !pending:
			return result, nil
		case errors.As(err, &pe) && pe.Status == http.StatusNotFound:
			return nil, errors.New("the control plane no longer has this join request: it restarted (for example to update) or the request expired. Run `grove setup` again for a new code")
		case errors.As(err, &pe) && pe.Status == http.StatusForbidden:
			return nil, errors.New(joinDeniedMessage)
		case errors.As(err, &pe) && pe.Status == http.StatusGone:
			return nil, errors.New("join approval expired; run `grove setup` again")
		case err != nil:
			if lastErr == nil && ctx.Err() == nil {
				fmt.Fprintf(warn, "Lost touch with the control plane (%v); still waiting.\n", err)
			}
			lastErr = err
		default:
			if lastErr != nil {
				fmt.Fprintln(warn, "Reached the control plane again; still waiting.")
			}
			lastErr = nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			if lastErr != nil {
				return nil, fmt.Errorf("join approval expired while the control plane was unreachable (%v); run `grove setup` again", lastErr)
			}
			return nil, errors.New("join approval expired; run `grove setup` again")
		case <-ticker.C:
		}
	}
}

// joinDeniedMessage is what the joiner is told when the operator denied its request.
const joinDeniedMessage = "the operator denied this join on the control plane"

// joinPollError is a poll the control plane answered with an unexpected status.
type joinPollError struct {
	Status int
	Msg    string
}

func (e *joinPollError) Error() string { return e.Msg }

func pollJoin(ctx context.Context, serverURL string, start *joinStart) (*joinResult, bool, error) {
	return pollJoinPhase(ctx, serverURL, start, "")
}

func pollJoinPhase(ctx context.Context, serverURL string, start *joinStart, phase string) (*joinResult, bool, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, serverURL+"/api/v1/join/requests/"+url.PathEscape(start.ID), nil)
	req.Header.Set("X-Grove-Join-Secret", start.Secret)
	if phase != "" {
		req.Header.Set("X-Grove-Join-Phase", phase)
	}
	resp, err := joinHTTPClient.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, false, &joinPollError{Status: resp.StatusCode, Msg: fmt.Sprintf("poll enrollment: %s: %s", resp.Status, strings.TrimSpace(string(b)))}
	}
	var out joinResult
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, false, err
	}
	return &out, resp.StatusCode == http.StatusAccepted, nil
}

func runJoinApprove(cmd *cobra.Command, args []string) error {
	cfg, _, err := config.Load()
	if err != nil {
		return fmt.Errorf("load configured control plane: %w", err)
	}
	base := strings.TrimRight(setupServer, "/")
	if base == "" {
		base = strings.TrimRight(cfg.Server.URL, "/")
	}
	target := base + "/api/v1/join/approve/" + url.PathEscape(strings.ToUpper(args[0]))
	if joinApproveReplace {
		target += "?replace=true"
	}
	req, _ := http.NewRequestWithContext(cmd.Context(), http.MethodPost, target, nil)
	token, err := config.ResolveOperatorToken(cfg)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := joinHTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("approve join: %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	fmt.Fprintln(cmd.OutOrStdout(), "Join approved. New computer will finish setup automatically.")
	return nil
}

// saveJoinedServer records the control plane and this device's dispatch credential. The credential
// goes in the login Keychain, which a shell reached with `su - <user>` doesn't have (no default
// keychain, nothing to authorize with). That is not worth failing a worker setup over: the worker
// and broker use files, so it warns and leaves the device without dispatch rights until `grove
// setup` runs again from a login session.
//
// keychain false skips the Keychain outright (the worker user's half of `grove setup --user`,
// where trying could put a Keychain password prompt on the admin's terminal).
func saveJoinedServer(ctx context.Context, r install.Runner, warn io.Writer, serverURL, deviceID, token string, keychain bool) error {
	cfg, path, err := config.Load()
	if err != nil {
		if !errors.Is(err, config.ErrNotFound) {
			return err
		}
		cfg = &config.Config{}
		path, err = config.DefaultPath()
		if err != nil {
			return err
		}
	}
	cfg.Server.URL = serverURL
	if !keychain {
		fmt.Fprintln(warn, "note: this device's dispatch credential was not stored (the worker is unaffected). Run `grove setup` once from a login session of this user if you also want `grove ui` or job dispatch as it.")
		cfg.Server.TokenKeychain = ""
	} else if err := install.StoreKeychainSecret(ctx, r, deviceID, config.ServerTokenKeychainService, token); err != nil {
		fmt.Fprintf(warn, "warning: could not store this device's dispatch credential in Keychain (%v).\n"+
			"The worker is unaffected, but `grove ui` and job dispatch from this Mac need it: run `grove setup` again from a login session (Terminal on the Mac itself, not `su -`) to add it.\n", err)
		cfg.Server.TokenKeychain = ""
	} else {
		cfg.Server.TokenKeychain = deviceID
	}
	return config.Save(path, cfg)
}

func waitForWorker(ctx context.Context, serverURL string, start *joinStart) error {
	deadline := time.NewTimer(90 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		result, _, err := pollJoinPhase(ctx, serverURL, start, "verify")
		if err == nil && result.WorkerOnline {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return errors.New("timed out waiting for worker registration")
		case <-ticker.C:
		}
	}
}

// machineName is a tailnet peer's MagicDNS name as a person knows it: its first label
// ("g-studio" for g-studio.tail4bb5af.ts.net), keeping any note such as " (this machine)".
func machineName(dnsName string) string {
	host, note, _ := strings.Cut(dnsName, " ")
	if i := strings.Index(host, "."); i > 0 {
		host = host[:i]
	}
	if note != "" {
		return host + " " + note
	}
	return host
}
