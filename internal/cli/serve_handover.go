package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/gm2211/grove/internal/broker"
)

// A `grove serve` that updates while jobs wait or run gives the next one its broker entries, which
// live in memory only: it writes them into a pipe, stops answering, and execs the new binary in its
// own place, which reads them back first thing. The tokens are only ever in the two processes'
// memory and the kernel's pipe between them; the environment names only the pipe's descriptor.

const (
	// handoverEnv names the descriptor of the pipe that holds the previous process's entries.
	handoverEnv = "GROVE_HANDOVER_FD"
	// serveBusyWait is how long an update waits for a moment with no job before it goes ahead with
	// jobs around: a restart is still a few seconds in which nobody can submit or follow a job.
	serveBusyWait = 30 * time.Minute
	// serveStopWait is how long requests being answered get to finish.
	serveStopWait = 10 * time.Second
)

// serveGate says when `grove serve` may restart onto a newer grove: at once when no job is pending
// or running, and once it has waited atMost when the jobs that are would lose nothing by it.
type serveGate struct {
	idle   func(context.Context) bool
	safe   func(context.Context) bool
	atMost time.Duration
	now    func() time.Time
	since  time.Time
}

func (g *serveGate) ready(ctx context.Context) bool {
	if g.idle(ctx) {
		g.since = time.Time{}
		return true
	}
	now := g.now()
	if g.since.IsZero() {
		g.since = now
	}
	return now.Sub(g.since) >= g.atMost && g.safe(ctx)
}

// restartServe ends this process for the newer grove on disk, by itself when nothing is lost by
// that, else by handOver. It returns only if handOver failed after requests were cut off.
func restartServe(ctx context.Context, idle, safe func(context.Context) bool, handOver func() error, sleep func(time.Duration)) {
	for ctx.Err() == nil {
		if idle(ctx) {
			restartSelf()
			return
		}
		if safe(ctx) {
			err := handOver()
			if errors.Is(err, errHandoverStopped) {
				slog.Error("serve: could not start the newer grove in place; restarting without the jobs' credentials", "err", err)
				restartSelf()
				return
			}
			slog.Warn("serve: could not hand over to the newer grove; trying again", "err", err)
		}
		sleep(time.Minute)
	}
}

// errHandoverStopped: the handover failed after this process stopped answering requests.
var errHandoverStopped = errors.New("serve: stopped, but the newer grove did not start")

// execSelf replaces this process with the binary at the path it was started as.
func execSelf(env []string) error {
	bin, err := exec.LookPath(os.Args[0])
	if err != nil {
		return err
	}
	return syscall.Exec(bin, os.Args, env)
}

// handOver gives reg's entries to the process that replace starts in this one's place. stop ends
// the API server. It returns only on failure; until stop was called, nothing has changed then.
func handOver(reg *broker.Registry, stop func(), replace func(env []string) error) error {
	data, err := reg.Seal()
	if err != nil {
		return err
	}
	jobs := len(reg.Jobs())
	r, err := pipeHolding(data)
	clear(data)
	if err != nil {
		reg.Unseal()
		return err
	}
	defer r.Close()
	stop()
	slog.Info("serve: handing over to the grove now installed", "jobsWithCredentials", jobs)
	// The pipe is inheritable only while nothing else can fork, so no other child ever gets it.
	fd := int(r.Fd())
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, 0); err != nil {
		return fmt.Errorf("%w: %w", errHandoverStopped, err)
	}
	err = replace(append(os.Environ(), handoverEnv+"="+strconv.Itoa(fd)))
	unix.CloseOnExec(fd)
	return fmt.Errorf("%w: %w", errHandoverStopped, err)
}

// pipeHolding returns the read end of a pipe that holds all of data, its write end closed.
func pipeHolding(data []byte) (*os.File, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer w.Close()
	// Nobody reads yet: a pipe too small for data must fail, not block.
	err = w.SetWriteDeadline(time.Now().Add(time.Second))
	if err == nil {
		_, err = w.Write(data)
	}
	if err != nil {
		r.Close()
		return nil, fmt.Errorf("fill the handover pipe: %w", err)
	}
	return r, nil
}

// takeOver puts the entries the previous process handed over into reg. The descriptor is closed and
// its variable gone before anything else starts, so no child of this process sees either.
func takeOver(reg *broker.Registry) error {
	val, ok := os.LookupEnv(handoverEnv)
	if !ok {
		return nil
	}
	_ = os.Unsetenv(handoverEnv)
	fd, err := strconv.Atoi(val)
	if err != nil || fd < 3 {
		return fmt.Errorf("serve: %s names no descriptor", handoverEnv)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || uint32(st.Mode)&unix.S_IFMT != unix.S_IFIFO {
		return fmt.Errorf("serve: %s names no pipe", handoverEnv)
	}
	unix.CloseOnExec(fd)
	f := os.NewFile(uintptr(fd), "handover")
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, broker.MaxHandover+1))
	defer clear(data)
	if err != nil {
		return fmt.Errorf("serve: read the handover: %w", err)
	}
	n, err := reg.Restore(data)
	if err != nil {
		return err
	}
	slog.Info("serve: took over from the previous grove", "jobsWithCredentials", n)
	return nil
}
