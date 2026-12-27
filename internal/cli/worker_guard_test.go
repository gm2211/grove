package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/install"
	"github.com/gm2211/grove/internal/nomadprobe"
)

func TestWorkerGuard_KeepsWhatWorksAndLeavesWhatDoesNot(t *testing.T) {
	var kept, back, restarted int
	idle, backErr := true, error(nil)
	g := &workerGuard{st: newSelfUpdateState(), idle: func() bool { return idle },
		keep: func(context.Context) error { kept++; return nil },
		goBack: func(context.Context) (string, error) {
			back++
			if backErr != nil {
				return "", backErr
			}
			return "0.2.8", nil
		},
		restart: func() { restarted++ }}
	step := func(word string) bool { g.st.heard(word); return g.step(context.Background()) }

	if step("") || kept+back != 0 {
		t.Fatal("acted on no word")
	}
	step(nomadprobe.VerdictPassed)
	if step(nomadprobe.VerdictPassed); kept != 1 {
		t.Fatalf("kept %d times", kept)
	}
	idle = false
	if step(nomadprobe.VerdictFailing) || back != 0 {
		t.Fatal("went back under a running job")
	}
	idle, backErr = true, install.ErrNothingToGoBackTo
	step(nomadprobe.VerdictFailing)
	if step(nomadprobe.VerdictFailing) || back != 1 || restarted != 0 {
		t.Fatalf("nothing to go back to: tried %d times, restarted %d", back, restarted)
	}
	g.over, backErr = false, nil
	if !step(nomadprobe.VerdictFailing) || restarted != 1 {
		t.Fatal("did not go back")
	}
}

// 2026-12-16: the update also replaced the program that starts the VMs, so the earlier grove must
// redo its own worker install, also when this process dies in between.
func TestUpdaterGoBack_RedoesTheEarlierGrovesInstall(t *testing.T) {
	old := Version
	Version = "0.2.9"
	defer func() { Version = old }()
	home := t.TempDir()
	opts := install.Options{Home: home}
	u := &updater{runner: install.ExecRunner{}, opts: opts, exe: filepath.Join(home, "grove"), dir: filepath.Join(home, "cfg")}
	fake := func(v string) {
		if err := os.WriteFile(u.exe, []byte("#!/bin/sh\necho grove version "+v+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	fake("0.2.8")
	if err := install.KeepLastGood(context.Background(), u.runner, install.WorkerGuardDir(u.dir), u.exe, "0.2.8"); err != nil {
		t.Fatal(err)
	}
	fake("0.2.9")
	wrapper := filepath.Join(opts.ConfigDir(), "run-orchard-worker.zsh")
	if err := os.MkdirAll(filepath.Dir(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if !install.WorkerInstalledHere(opts) {
		t.Skip("this fixture is no installed worker here")
	}
	var ran []string
	prev := rerunWorkerInstall
	rerunWorkerInstall = func(_ context.Context, _ *updater, bin string) error {
		b, _ := os.ReadFile(bin)
		ran = append(ran, string(b))
		return errors.New("cut off")
	}
	defer func() { rerunWorkerInstall = prev }()
	v, err := u.goBack(context.Background(), io.Discard)
	if v != "0.2.8" || err == nil {
		t.Fatalf("went back to %q, %v", v, err)
	}
	if len(ran) != 1 || !strings.Contains(ran[0], "0.2.8") {
		t.Fatalf("ran the install of %q", ran)
	}
	if _, err := os.Stat(u.pendingPath()); err != nil {
		t.Fatal("an unfinished install is not finished at the next start")
	}
	if err := u.update(context.Background(), "v0.2.9", io.Discard); err == nil || !strings.Contains(err.Error(), "did not work on this machine") {
		t.Fatalf("the refused version came back: %v", err)
	}
}

// 2026-12-26: g-macbook-m5 lost the control plane for hours just after installing 0.1.123. Its
// test job failed as it would on any grove, and the guard refused a good release.
func TestWorkerGuard_ANetworkOutageIsNotTheReleasesFault(t *testing.T) {
	var back int
	now := time.Unix(1_800_000_000, 0)
	g := &workerGuard{st: newSelfUpdateState(), idle: func() bool { return true }, now: func() time.Time { return now },
		keep:    func(context.Context) error { return nil },
		goBack:  func(context.Context) (string, error) { back++; return "0.2.8", nil },
		restart: func() {}}
	g.st.unreached(now.Add(-time.Minute))
	g.st.heard(nomadprobe.VerdictFailing)
	if g.step(context.Background()) || back != 0 {
		t.Fatal("went back from a grove while the control plane was out of reach")
	}
	now = now.Add(outageWindow - 2*time.Minute)
	if g.step(context.Background()) || back != 0 {
		t.Fatal("went back too soon after the outage")
	}
	now = now.Add(2 * time.Minute)
	if !g.step(context.Background()) || back != 1 {
		t.Fatal("a failure long after the network came back must still go back")
	}
}
