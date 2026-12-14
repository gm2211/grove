package install

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const staleLstartFmt = "Mon Jan _2 15:04:05 2006"

// staleEnv is a daemon whose program is a real file (reached through a symlink, like brew's) with
// the given age, and a runner that scripts launchd and ps for it.
func staleEnv(t *testing.T, binaryAge time.Duration, pid bool) (*FakeRunner, daemon) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "grove-real")
	if err := os.WriteFile(bin, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	mt := time.Now().Add(-binaryAge)
	if err := os.Chtimes(bin, mt, mt); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "grove")
	if err := os.Symlink(bin, link); err != nil {
		t.Fatal(err)
	}
	d := daemon{Name: "broker", Label: brokerLabel, Program: link}
	r := NewFakeRunner()
	out := "program = " + link + "\n"
	if pid {
		out += "\tpid = 4242\n"
	}
	r.Script("launchctl print system/"+brokerLabel, FakeResult{Stdout: out})
	// The process started an hour ago, in ps's lstart format.
	r.Script("ps -o lstart= -p 4242", FakeResult{Stdout: time.Now().Add(-time.Hour).Format(staleLstartFmt) + "\n"})
	r.Script("ps -o comm= -p 4242", FakeResult{Stdout: link + "\n"})
	return r, d
}

func TestDaemonStale(t *testing.T) {
	ctx := context.Background()
	t.Run("binary newer than process is stale", func(t *testing.T) {
		r, d := staleEnv(t, time.Minute, true)
		if !daemonStale(ctx, r, d) {
			t.Error("want stale")
		}
	})
	t.Run("binary older than process is fresh", func(t *testing.T) {
		r, d := staleEnv(t, 24*time.Hour, true)
		if daemonStale(ctx, r, d) {
			t.Error("want fresh")
		}
	})
	t.Run("no pid is not stale", func(t *testing.T) {
		r, d := staleEnv(t, time.Minute, false)
		if daemonStale(ctx, r, d) {
			t.Error("not running is handled elsewhere")
		}
	})
	t.Run("ps failure is not stale", func(t *testing.T) {
		r, d := staleEnv(t, time.Minute, true)
		r.Script("ps -o lstart= -p 4242", FakeResult{Err: errors.New("no such process")})
		if daemonStale(ctx, r, d) {
			t.Error("uncertainty must not be stale")
		}
	})
	t.Run("unparseable start time is not stale", func(t *testing.T) {
		r, d := staleEnv(t, time.Minute, true)
		r.Script("ps -o lstart= -p 4242", FakeResult{Stdout: "garbage"})
		if daemonStale(ctx, r, d) {
			t.Error("uncertainty must not be stale")
		}
	})
	t.Run("deleted executable is stale", func(t *testing.T) {
		r, d := staleEnv(t, 24*time.Hour, true)
		r.Script("ps -o comm= -p 4242", FakeResult{Stdout: "/nonexistent/Cellar/grove/0.1.70/bin/grove\n"})
		if !daemonStale(ctx, r, d) {
			t.Error("want stale")
		}
	})
	t.Run("launchctl failure is not stale", func(t *testing.T) {
		r, d := staleEnv(t, time.Minute, true)
		r.Script("launchctl print system/"+brokerLabel, FakeResult{Err: errors.New("not loaded")})
		if daemonStale(ctx, r, d) {
			t.Error("not loaded is not stale")
		}
	})
}
