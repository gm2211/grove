package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/gm2211/grove/internal/install"
	"github.com/gm2211/grove/internal/server"
)

const (
	tailscaleFirstLook   = 30 * time.Second
	tailscaleLookEvery   = 10 * time.Minute // re-read the local Tailscale
	tailscaleLatestEvery = 6 * time.Hour    // re-read pkgs.tailscale.com
	tailscaleIdleTick    = time.Minute      // a requested update looking again for the jobs to finish
	// tailscaleHelperWait bounds the root helper's update (it bounds itself at 20 minutes).
	tailscaleHelperWait = 25 * time.Minute
	// tailscaleBackWait is how long the update waits for tailscaled to say Running again.
	tailscaleBackWait = 5 * time.Minute
)

// tailscaleState is a long-running grove's view of its machine's Tailscale, as it reports it (the
// broker on each sync, `grove serve` in GET /fleet) and as an operator nudges it (POST
// /workers/{name}/tailscale/update). It implements server.TailscaleUpdater.
type tailscaleState struct {
	mu     sync.Mutex
	report server.TailscaleReport
	nudge  chan struct{}
}

func newTailscaleState() *tailscaleState {
	return &tailscaleState{nudge: make(chan struct{}, 1)}
}

func (s *tailscaleState) Report() server.TailscaleReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.report
}

func (s *tailscaleState) Request() {
	select {
	case s.nudge <- struct{}{}:
	default:
	}
}

func (s *tailscaleState) update(f func(r *server.TailscaleReport)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(&s.report)
}

// tailscaleLoop is runTailscaleUpdates' decisions, with the world injected.
type tailscaleLoop struct {
	st      *tailscaleState
	idle    func(context.Context) bool
	inspect func(context.Context) (install.TailscaleInfo, error)
	latest  func(context.Context) (string, error)
	// blocked says why this process can't update the machine's Tailscale ("" when it can).
	blocked func(install.TailscaleInfo) string
	// apply runs the update and says what it did ("1.106.4 -> 1.106.5").
	apply func(context.Context, install.TailscaleInfo) (string, error)
	// fallback is what a request does where apply can't run (Linux without root: turn on
	// Tailscale's own auto-update); nil does nothing.
	fallback func(context.Context, install.TailscaleInfo) (string, error)
	now      func() time.Time
	backPoll time.Duration

	info       install.TailscaleInfo
	latestV    string
	latestAt   time.Time
	requested  bool
	lastLooked time.Time
}

// look re-reads the local Tailscale (and, when due, the latest release) into the report.
func (l *tailscaleLoop) look(ctx context.Context) {
	info, err := l.inspect(ctx)
	l.info = info
	now := l.now()
	if l.latestAt.IsZero() || now.Sub(l.latestAt) >= tailscaleLatestEvery {
		if v, lerr := l.latest(ctx); lerr == nil {
			l.latestV = v
			l.latestAt = now
		} else if l.latestV == "" {
			slog.Debug("tailscale: cannot look up the latest release", "err", lerr)
		}
	}
	latest := l.latestV
	if latest == "" {
		latest = info.ControlLatest
	}
	blocked := l.blocked(info)
	if err != nil && blocked == "" {
		blocked = "cannot read this machine's Tailscale: " + err.Error()
	}
	l.lastLooked = now
	l.st.update(func(r *server.TailscaleReport) {
		r.Variant, r.Version, r.Installed = info.Variant, info.Version, info.Installed
		r.Latest, r.Node, r.BackendState, r.AutoUpdate = latest, info.Node, info.BackendState, info.AutoUpdate
		r.UpdateBlocked = blocked
	})
}

// step is one wake-up; nudged says an operator asked.
func (l *tailscaleLoop) step(ctx context.Context, nudged bool) {
	if nudged {
		l.requested = true
	}
	if l.requested || l.lastLooked.IsZero() || l.now().Sub(l.lastLooked) >= tailscaleLookEvery {
		l.look(ctx)
	}
	if !l.requested {
		return
	}
	if rep := l.st.Report(); rep.UpdateBlocked != "" {
		l.requested = false
		result, err := "", errors.New(rep.UpdateBlocked)
		if l.fallback != nil {
			result, err = l.fallback(ctx, l.info)
		}
		l.finish(result, err)
		return
	}
	if !l.idle(ctx) {
		l.st.update(func(r *server.TailscaleReport) { r.UpdateState = server.UpdateStateWaiting })
		return
	}
	l.requested = false
	l.st.update(func(r *server.TailscaleReport) { r.UpdateState, r.UpdateError = server.UpdateStateUpdating, "" })
	result, err := l.apply(ctx, l.info)
	if errors.Is(err, context.Canceled) {
		return
	}
	if err == nil {
		l.waitBack(ctx)
	}
	l.look(ctx)
	l.finish(result, err)
}

func (l *tailscaleLoop) finish(result string, err error) {
	done := l.now()
	l.st.update(func(r *server.TailscaleReport) {
		r.CheckedAt, r.UpdateState, r.UpdateError = done, server.UpdateStateCurrent, ""
		if result != "" {
			r.UpdateResult = result
		}
		if err != nil {
			r.UpdateState, r.UpdateError = server.UpdateStateFailed, err.Error()
		}
	})
	if err != nil {
		slog.Warn("tailscale: update failed", "err", err)
	} else if result != "" {
		slog.Info("tailscale: " + result)
	}
}

// waitBack waits for tailscaled to say Running after an update restarted it.
func (l *tailscaleLoop) waitBack(ctx context.Context) {
	deadline := l.now().Add(tailscaleBackWait)
	for {
		if info, err := l.inspect(ctx); err == nil && info.BackendState == "Running" {
			return
		}
		if l.now().After(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(l.backPoll):
		}
	}
}

// runTailscaleUpdates keeps st's report of this machine's Tailscale current (every ten minutes) and
// does an operator's update request once idle says no job depends on this machine's tailnet. On
// macOS the update is the root helper's (install.SubmitRootHelperTailscale); on Linux, as root,
// Tailscale's own `tailscale update` in its own systemd unit, and without root a request turns on
// Tailscale's own auto-update instead.
func runTailscaleUpdates(ctx context.Context, idle func(context.Context) bool, st *tailscaleState) {
	r := install.ExecRunner{}
	opts := install.Options{}
	l := &tailscaleLoop{
		st: st, idle: idle,
		inspect: func(ctx context.Context) (install.TailscaleInfo, error) { return install.InspectTailscale(ctx, r) },
		latest:  func(ctx context.Context) (string, error) { return install.LatestTailscale(ctx, runtime.GOOS) },
		blocked: func(info install.TailscaleInfo) string { return tailscaleBlocked(runtime.GOOS, info, opts) },
		apply: func(ctx context.Context, info install.TailscaleInfo) (string, error) {
			return applyTailscaleUpdate(ctx, r, info, opts)
		},
		now:      time.Now,
		backPoll: 5 * time.Second,
	}
	if runtime.GOOS == "linux" && os.Geteuid() != 0 {
		l.fallback = func(ctx context.Context, info install.TailscaleInfo) (string, error) {
			return linuxAutoUpdateOn(ctx, r, info)
		}
	}
	timer := time.NewTimer(tailscaleFirstLook)
	defer timer.Stop()
	for {
		nudged := false
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-st.nudge:
			nudged = true
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
		l.step(ctx, nudged)
		next := tailscaleLookEvery
		if l.requested {
			next = tailscaleIdleTick
		}
		timer.Reset(next)
	}
}

// Seams: a test must not depend on the root helper of the Mac it runs on.
var (
	rootHelperUpdatesTailscale = install.RootHelperUpdatesTailscale
	rootHelperLacksTailscale   = install.RootHelperLacksTailscale
)

// tailscaleBlocked says why grove can't update this machine's Tailscale, or "".
func tailscaleBlocked(goos string, info install.TailscaleInfo, opts install.Options) string {
	if goos == "linux" {
		if os.Geteuid() == 0 {
			return ""
		}
		return "Tailscale's Linux update needs root, and grove runs as " + currentAccount() + "; an update request turns on Tailscale's own auto-update instead"
	}
	if why := install.TailscaleUpdateBlocked(info.Variant); why != "" {
		return why
	}
	switch {
	case rootHelperUpdatesTailscale(opts):
		return ""
	case rootHelperLacksTailscale(opts):
		return "this Mac's root helper predates Tailscale updates; " + doctorFixHint() + " installs the current one (one admin password, once)"
	default:
		return "updating Tailscale needs this Mac's root helper, which " + currentAccount() + " has none of; " + doctorFixHint() + " installs it (one admin password, once)"
	}
}

func applyTailscaleUpdate(ctx context.Context, r install.Runner, info install.TailscaleInfo, opts install.Options) (string, error) {
	if runtime.GOOS == "linux" {
		return linuxTailscaleUpdate(ctx, r, info)
	}
	st, err := install.SubmitRootHelperTailscale(ctx, opts, install.NewTailscaleRequestID(), tailscaleHelperWait)
	if err != nil {
		return "", err
	}
	if st.From == st.To {
		return "Tailscale " + st.To + " is the latest the " + st.Variant + " install has", nil
	}
	return fmt.Sprintf("Tailscale %s -> %s (%s)", st.From, st.To, st.Variant), nil
}

// linuxTailscaleUpdate is Tailscale's own updater, as root, in a systemd unit of its own when
// systemd-run is there, so restarting tailscaled does not kill the package manager mid-install
// (what Tailscale itself does for an update from its admin console).
func linuxTailscaleUpdate(ctx context.Context, r install.Runner, info install.TailscaleInfo) (string, error) {
	cli, err := install.FindTailscale(nil, nil)
	if err != nil {
		return "", err
	}
	from := info.Version
	if run, err := exec.LookPath("systemd-run"); err == nil {
		_, stderr, err := r.Run(ctx, run, "--wait", "--pipe", "--collect", cli, "update", "--yes")
		if err != nil {
			return "", fmt.Errorf("tailscale update: %v: %s", err, lastLine(stderr))
		}
	} else if _, stderr, err := r.Run(ctx, cli, "update", "--yes"); err != nil {
		return "", fmt.Errorf("tailscale update: %v: %s", err, lastLine(stderr))
	}
	after, err := install.InspectTailscale(ctx, r)
	if err != nil || after.Version == from {
		return "Tailscale " + from + " (no newer package)", nil
	}
	return fmt.Sprintf("Tailscale %s -> %s (linux)", from, after.Version), nil
}

// linuxAutoUpdateOn turns on Tailscale's own auto-update, which needs only Tailscale operator
// rights: tailscaled then updates itself, as root, the way Tailscale's admin console does.
func linuxAutoUpdateOn(ctx context.Context, r install.Runner, info install.TailscaleInfo) (string, error) {
	if info.AutoUpdate == "on" {
		return "", errors.New("Tailscale's own auto-update is already on here; it installs new releases by itself (grove runs as " + currentAccount() + ", not root, so it can't update sooner)")
	}
	cli, err := install.FindTailscale(nil, nil)
	if err != nil {
		return "", err
	}
	if _, stderr, err := r.Run(ctx, cli, "set", "--auto-update=true"); err != nil {
		return "", fmt.Errorf("turn on Tailscale's auto-update: %v: %s (grove runs as %s, which is not root nor Tailscale's operator)", err, lastLine(stderr), currentAccount())
	}
	return "turned on Tailscale's own auto-update: it installs new releases by itself", nil
}

func lastLine(s string) string {
	lines := splitNonEmpty(s)
	if len(lines) == 0 {
		return ""
	}
	return lines[len(lines)-1]
}

func splitNonEmpty(s string) []string {
	var out []string
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == '\n' {
			if line := s[start:i]; len(line) > 0 && line != "\r" {
				out = append(out, line)
			}
			start = i + 1
		}
	}
	return out
}

// doctorFixHint is the exact command that runs this grove's `doctor --fix` from any account in a
// terminal on this Mac: the worker's grove often lives in its own home (~/.local/bin), on no other
// account's PATH, and an admin must never run a copy the worker user can rewrite, so it runs as
// this account, by absolute path, and asks for an admin's password itself.
func doctorFixHint() string {
	exe, err := os.Executable()
	if err != nil {
		return "`grove doctor --fix` there"
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	acct := currentAccount()
	if acct != "" && install.GroveShimServes(acct) {
		return "`grove doctor --fix` there"
	}
	if acct == "" || os.Geteuid() == 0 {
		return "`" + shellWord(exe) + " doctor --fix` there"
	}
	return "`sudo -iu " + shellWord(acct) + " " + shellWord(exe) + " doctor --fix` in a terminal on that Mac, from any admin account,"
}

// shellWord quotes s for a shell only when it needs it.
func shellWord(s string) string {
	for _, c := range s {
		if !(c == '/' || c == '.' || c == '-' || c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
		}
	}
	return s
}
