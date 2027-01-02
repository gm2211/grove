package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/user"
	"strings"
	"sync"
	"time"

	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/install"
	"github.com/gm2211/grove/internal/ownerkey"
	"github.com/gm2211/grove/internal/server"
)

const (
	autoUpdateFirstCheck = 2 * time.Minute
	autoUpdateTick       = 10 * time.Minute
	autoUpdateEvery      = time.Hour // between look-ups of the latest release on its own
	// requestedUpdateTick is how often a requested update looks again for the jobs to finish.
	requestedUpdateTick = time.Minute
	// requestEcho: a request arriving this soon after a requested look-up finished is the same
	// one, still pending on the control plane until the next poll reports the look-up.
	requestEcho = 2 * time.Minute
)

// selfUpdateState is a long-running grove's self-update, as it reports it (the broker on each sync,
// `grove serve` in GET /fleet) and as an operator nudges it (POST /workers/{name}/update). It
// implements server.SelfUpdater.
type selfUpdateState struct {
	mu     sync.Mutex
	report server.GroveReport
	nudge  chan struct{}
	// rollout is the control plane's last word on this machine's turn (server.GroveRollout), or
	// "" when it orders no updates; asked is an operator's own request, which needs no turn
	// except on the control plane itself (strict): it goes last whoever asks.
	rollout string
	asked   bool
	strict  bool
	// jobs is the control plane's last word on whether a job runs on this Mac, and jobsAt when
	// it said so (idle_gate.go).
	jobs   *bool
	jobsAt time.Time
	// jobCheck is the control plane's last word on whether jobs run here on this version.
	jobCheck string
	// ownerOrder is an order passed on as the fleet owner's, not checked yet.
	ownerOrder *ownerkey.Signed
	// unreachedAt is when this broker last failed to reach the control plane (worker_guard.go).
	unreachedAt time.Time
}

func newSelfUpdateState() *selfUpdateState {
	return &selfUpdateState{
		report: server.GroveReport{Version: Version, UpdateMode: server.UpdateModeAuto, Account: currentAccount()},
		nudge:  make(chan struct{}, 1),
	}
}

// Report is what this process says about its grove.
func (s *selfUpdateState) Report() server.GroveReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.report
}

// Request asks for an update now (once idle). It never blocks, and many requests before the loop
// gets to them are one.
func (s *selfUpdateState) Request() {
	s.mu.Lock()
	s.asked = true
	s.mu.Unlock()
	s.wake()
}

// Turn records the control plane's word on this machine's turn, and looks for the update at once
// when the turn has come. A machine that doesn't update by itself is never woken.
func (s *selfUpdateState) Turn(rollout string) {
	s.mu.Lock()
	come := rollout != s.rollout && rollout != "" && rollout != server.GroveHold &&
		install.NewerVersion(rollout, Version) && s.report.UpdateMode == server.UpdateModeAuto
	s.rollout = rollout
	s.mu.Unlock()
	if come {
		s.wake()
	}
}

// mayInstall says whether this machine may install version now: an operator asked, its turn has
// come for exactly that version, or the control plane orders no updates.
func (s *selfUpdateState) mayInstall(version string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return (s.asked && !s.strict) || s.rollout == "" || sameVersion(s.rollout, version)
}

// answered ends an operator's request: the look-up it asked for has been done.
func (s *selfUpdateState) answered() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = false
}

func sameVersion(a, b string) bool { return strings.TrimPrefix(a, "v") == strings.TrimPrefix(b, "v") }

func (s *selfUpdateState) wake() {
	select {
	case s.nudge <- struct{}{}:
	default:
	}
}

func (s *selfUpdateState) update(f func(r *server.GroveReport)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(&s.report)
}

func (s *selfUpdateState) setState(state string) {
	s.update(func(r *server.GroveReport) { r.UpdateState = state })
}

// updateMode names how the binary at exe can be kept current, and why not when it can't.
func updateMode(exe string, auto bool) (string, error) {
	if !install.NewerVersion("v999999.0.0", Version) {
		return server.UpdateModeDev, errors.New("a development build never updates")
	}
	if err := install.SelfUpdatable(exe); err != nil {
		if errors.Is(err, install.ErrHomebrew) {
			return server.UpdateModeHomebrew, err
		}
		return server.UpdateModeReadOnly, err
	}
	if !auto {
		return server.UpdateModeManual, nil
	}
	return server.UpdateModeAuto, nil
}

// autoUpdateLoop is runAutoUpdate's decisions, with the world (clock, look-up, disk) injected.
type autoUpdateLoop struct {
	name string
	st   *selfUpdateState
	auto bool // look up releases hourly on its own (update.auto, and a binary it can replace)
	// watchDisk restarts onto a newer binary someone else installed (brew) while idle.
	watchDisk bool
	blocked   error // why this binary can't be replaced (Homebrew, unwritable, development build)
	// ownCopy: a Homebrew grove this user can't upgrade; an operator's request installs this
	// user's own copy (install.UserGroveBin) instead, and the worker install switches to it.
	ownCopy bool
	idle    func(context.Context) bool
	// check looks up the latest release and installs it if newer (updater.check); ownCopy as above.
	check func(ctx context.Context, ownCopy bool) (string, error)
	// stranded says why this process still runs an older grove than the one installed for it
	// (its own copy, which its LaunchDaemons don't run yet), or "".
	stranded func(context.Context) string
	// installedNewer says whether the binary on disk is newer than this process.
	installedNewer func(context.Context) bool
	// hold, when set, says this process must neither install nor restart onto a newer grove yet:
	// `grove serve` waits until the workers have proven it.
	hold func() bool
	// preflight has that binary check this machine's settings: one that would not start never
	// replaces a process that runs.
	preflight func(context.Context) error
	restart   func()
	now       func() time.Time

	requested     bool
	waiting       bool      // something is to be done once idle
	lastLookup    time.Time // zero: never
	lastRequested time.Time // when a requested look-up last finished
}

// step is one wake-up: a tick, or a request when nudged. It returns whether the process is
// restarting (the loop then ends).
func (l *autoUpdateLoop) step(ctx context.Context, nudged bool) bool {
	now := l.now()
	if nudged && (l.lastRequested.IsZero() || now.Sub(l.lastRequested) >= requestEcho) {
		l.requested = true
	}
	if l.requested && l.blocked != nil && !l.ownCopy {
		// Nothing this process can do; say why, and count the request as answered.
		l.requested = false
		l.lastRequested = now
		l.st.update(func(r *server.GroveReport) {
			r.UpdateState, r.UpdateError, r.CheckedAt = server.UpdateStateFailed, l.blocked.Error(), now
		})
		return false
	}
	if !l.requested && !l.auto && !l.watchDisk {
		return false
	}
	if l.hold != nil && l.hold() {
		if l.requested {
			l.st.setState(server.UpdateStateWaiting)
		}
		return false
	}
	due := l.requested || (l.auto && (l.lastLookup.IsZero() || now.Sub(l.lastLookup) >= autoUpdateEvery))
	ownCopy := l.requested && l.blocked != nil && l.ownCopy
	look := due && (l.blocked == nil || ownCopy)
	// idle is asked only with something to do: its bounded wait counts from the first time.
	l.waiting = false
	if !look && !l.installedNewer(ctx) {
		return false
	}
	if !l.idle(ctx) {
		l.waiting = true
		if l.requested {
			l.st.setState(server.UpdateStateWaiting)
		}
		return false
	}
	if look {
		wasRequested := l.requested
		l.st.setState(server.UpdateStateUpdating)
		latest, err := l.check(ctx, ownCopy)
		l.st.answered()
		done := l.now()
		l.lastLookup = done
		l.requested = false
		if wasRequested {
			l.lastRequested = done
		}
		if errors.Is(err, context.Canceled) {
			return false
		}
		l.st.update(func(r *server.GroveReport) {
			r.CheckedAt, r.UpdateError, r.UpdateState = done, "", server.UpdateStateCurrent
			if err != nil {
				r.UpdateState, r.UpdateError = server.UpdateStateFailed, err.Error()
			}
		})
		if err != nil {
			slog.Warn(l.name+": self-update failed; trying again in an hour", "err", err, "latest", latest)
		}
		if err == nil && l.stranded != nil {
			if why := l.stranded(ctx); why != "" {
				l.st.update(func(r *server.GroveReport) { r.UpdateState, r.UpdateError = server.UpdateStateFailed, why })
				slog.Warn(l.name + ": " + why)
			}
		}
	}
	if l.installedNewer(ctx) {
		if l.preflight != nil {
			if err := l.preflight(ctx); err != nil {
				l.st.update(func(r *server.GroveReport) {
					r.UpdateState, r.UpdateError = server.UpdateStateFailed, "not restarting onto the grove now installed: "+err.Error()
				})
				slog.Warn(l.name+": not restarting onto the grove now installed", "err", err, "running", Version)
				return false
			}
		}
		l.st.setState(server.UpdateStateRestart)
		slog.Info(l.name+": restarting onto the grove now installed", "running", Version)
		l.restart()
		return true
	}
	return false
}

// runAutoUpdate keeps a long-running grove daemon (name, for the log) on the latest release:
// hourly, and whenever st is nudged (an operator's POST /workers/{name}/update reaching the broker,
// or POST /fleet/update reaching `grove serve`), while idle() says no job depends on this process,
// it installs a newer release; and whenever the binary on disk is newer than this process, it
// calls restart, which must end the process so its supervisor (launchd KeepAlive, systemd
// Restart=always) starts the new binary. update.auto: false turns off the hourly round only: an
// operator's request still updates. A development build, or an install it can't replace, only
// reports why.
//
// ownCopy (the broker) lets a request reach a Homebrew grove this user can't upgrade: the update
// goes to this user's own copy (install.UserGroveBin) and the worker install that follows makes
// the worker's daemons or agents run it from then on. hold is autoUpdateLoop's.
func runAutoUpdate(ctx context.Context, name string, idle func(context.Context) bool, restart func(), st *selfUpdateState, ownCopy bool, hold func() bool) {
	if st == nil {
		st = newSelfUpdateState()
	}
	u, err := newUpdater()
	if err != nil {
		st.update(func(r *server.GroveReport) { r.UpdateMode, r.UpdateError = server.UpdateModeReadOnly, err.Error() })
		return
	}
	u.mayInstall = st.mayInstall
	auto := true
	if cfg, _, err := config.Load(); err == nil && !cfg.AutoUpdate() {
		slog.Info(name + ": self-update is off (update.auto: false); an operator's request still updates")
		auto = false
	}
	mode, blocked := updateMode(u.exe, auto)
	st.update(func(r *server.GroveReport) { r.UpdateMode = mode })
	if blocked != nil && mode != server.UpdateModeDev {
		slog.Info(name+": not updating grove by itself", "reason", blocked.Error())
	}
	l := &autoUpdateLoop{
		name: name, st: st, auto: auto && blocked == nil, watchDisk: auto && mode != server.UpdateModeDev,
		blocked: blocked, idle: idle, ownCopy: ownCopy && mode == server.UpdateModeHomebrew,
		check: u.check, hold: hold,
		stranded: func(ctx context.Context) string {
			own := install.UserGroveBin(u.opts)
			if u.exe == own {
				return ""
			}
			v, err := install.InstalledGroveVersion(ctx, u.runner, own)
			if err != nil || !install.NewerVersion(v, Version) {
				return ""
			}
			return fmt.Sprintf("grove %s is installed at %s, but this Mac's worker LaunchDaemons still run %s (%s); on that Mac run `grove doctor --fix` as the worker user (no admin needed with the root helper; without it, an admin runs `sudo grove doctor --fix` once)", v, own, u.exe, Version)
		},
		installedNewer: func(ctx context.Context) bool {
			// Still restart onto a binary someone else (brew) upgraded underneath.
			return u.upgradedUnderneath(ctx)
		},
		preflight: u.preflightInstalled,
		restart:   restart,
		now:       time.Now,
	}
	if mode == server.UpdateModeDev {
		l.installedNewer = func(context.Context) bool { return false }
	}
	timer := time.NewTimer(autoUpdateFirstCheck)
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
		if l.step(ctx, nudged) {
			return
		}
		next := autoUpdateTick
		if l.requested || l.waiting {
			next = requestedUpdateTick
		}
		timer.Reset(next)
	}
}

// check finishes a pending worker re-install, looks up the latest release, and installs it when
// it is newer than the binary on disk. It returns the latest release it found.
func (u *updater) check(ctx context.Context, ownCopy bool) (string, error) {
	if ownCopy {
		if err := u.useOwnCopy(); err != nil {
			return "", fmt.Errorf("install grove for this user instead of Homebrew's: %w", err)
		}
	}
	var log bytes.Buffer
	// A pending worker re-install that fails must not stop the look for a newer release: the
	// newer grove may be what fixes it (0.1.45 could never get past its own failing re-install to
	// the release that repaired it).
	pendingErr := u.finishPending(ctx, &log)
	latest, err := install.LatestGroveRelease(ctx, u.runner)
	if err != nil {
		return "", errors.Join(pendingErr, err)
	}
	if !install.NewerVersion(latest, u.destVersion(ctx)) {
		return latest, pendingErr
	}
	if u.mayInstall != nil && !u.mayInstall(latest) {
		return latest, pendingErr // not this machine's turn yet (internal/rollout)
	}
	err = u.update(ctx, latest, &log)
	for _, line := range strings.Split(strings.TrimSpace(log.String()), "\n") {
		if line != "" {
			slog.Info("self-update: " + line)
		}
	}
	if err != nil {
		return latest, fmt.Errorf("install grove %s: %w", latest, err)
	}
	return latest, nil
}

// currentAccount is the account this process runs as, for the report.
func currentAccount() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return ""
}
