package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/install"
	"github.com/gm2211/grove/internal/server"
)

type fakeSnoozer struct {
	already bool
	calls   []string
}

func (f *fakeSnoozer) WorkerSnooze(context.Context, string) (*server.SnoozeStatus, error) {
	return &server.SnoozeStatus{Snoozed: f.already}, nil
}
func (f *fakeSnoozer) SnoozeWorker(context.Context, string, server.SnoozeRequest) (*server.SnoozeResponse, error) {
	f.calls = append(f.calls, "snooze")
	return &server.SnoozeResponse{}, nil
}
func (f *fakeSnoozer) WakeWorker(context.Context, string) (*server.WakeResponse, error) {
	f.calls = append(f.calls, "wake")
	return &server.WakeResponse{}, nil
}

// storageRunner answers tart list from a script of running states, df and diskutil as an APFS
// drive, and plays the restarted worker's answer when the daemon is asked for.
type storageRunner struct {
	*install.FakeRunner
	lists  []string
	state  string
	onDisk string
}

func (r *storageRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	line := strings.Join(append([]string{filepath.Base(name)}, args...), " ")
	_, _, _ = r.FakeRunner.Run(ctx, name, args...)
	switch {
	case strings.HasPrefix(line, "tart list"):
		out := r.lists[0]
		if len(r.lists) > 1 {
			r.lists = r.lists[1:]
		}
		return out, "", nil
	case strings.HasPrefix(line, "df "):
		return "h\n/dev/disk9s1 1 1 1 1% /Volumes/Fast\n", "", nil
	case strings.HasPrefix(line, "diskutil info"):
		return "   Type (Bundle):   apfs\n", "", nil
	case strings.HasPrefix(line, "launchctl print"):
		return "", "", errors.Join(os.WriteFile(r.onDisk, []byte(r.state+"\n"), 0o600))
	}
	return "", "", nil
}

const busyVMs = `[{"Name":"orchard-linux-0","Running":true},{"Name":"mine","Running":false}]`
const noVMs = `[{"Name":"mine","Running":false}]`

func TestMoveWorkerStorage(t *testing.T) {
	for _, tc := range []struct {
		name    string
		already bool
		lists   []string
		state   string
		wait    time.Duration
		wantErr string
		moved   bool
		calls   string
		cleared bool
	}{
		{name: "waits for the running VM, then switches", lists: []string{busyVMs, busyVMs, noVMs}, state: "ok", wait: time.Minute, moved: true, calls: "snooze wake", cleared: true},
		{name: "a job that never ends changes nothing", lists: []string{busyVMs}, state: "ok", wait: 0, wantErr: "nothing was changed", calls: "snooze wake"},
		{name: "someone's own snooze stays", already: true, lists: []string{noVMs}, state: "ok", wait: time.Minute, moved: true, cleared: true},
		{name: "a refused drive keeps the old images", lists: []string{noVMs}, state: "denied", wait: time.Minute, wantErr: "can't use", moved: true, calls: "snooze wake"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			opts := install.Options{Home: home}
			cfgPath := filepath.Join(opts.ConfigDir(), "config.yaml")
			t.Setenv("GROVE_CONFIG", cfgPath)
			if err := config.Save(cfgPath, &config.Config{Server: config.ServerConfig{URL: "http://kept"}}); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(home, ".tart"), 0o700); err != nil {
				t.Fatal(err)
			}
			r := &storageRunner{FakeRunner: install.NewFakeRunner(), lists: tc.lists, state: tc.state, onDisk: filepath.Join(opts.ConfigDir(), "vm-storage-state")}
			c := &fakeSnoozer{already: tc.already}
			dir := filepath.Join(home, "drive")
			var out bytes.Buffer
			err = moveWorkerStorage(context.Background(), r, c, opts, "studio", dir, tc.wait, time.Millisecond, &out)
			if (err == nil) != (tc.wantErr == "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q\n%s", err, tc.wantErr, out.String())
			}
			cfg, err := config.LoadFrom(cfgPath)
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Worker.VMStorage == dir; got != tc.moved || cfg.Server.URL != "http://kept" {
				t.Errorf("moved = %v (server %q), want %v", got, cfg.Server.URL, tc.moved)
			}
			if got := strings.Join(c.calls, " "); got != tc.calls {
				t.Errorf("calls = %q, want %q", got, tc.calls)
			}
			cleared := false
			for _, call := range r.Calls {
				if strings.Contains(call.String(), "prune") {
					cleared = strings.Contains(call.String(), "TART_HOME="+filepath.Join(home, ".tart")+" ")
				}
			}
			if cleared != tc.cleared {
				t.Errorf("old images cleared = %v, want %v", cleared, tc.cleared)
			}
		})
	}
}
