package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/install"
)

// staleWorld stubs what restartStaleDaemons looks at: whether a worker is here, which daemons
// launchd reports stale (one answer per call), and the install re-run.
func staleWorld(t *testing.T, worker bool, answers ...[]string) (reruns *[]string, calls *int) {
	t.Helper()
	oldW, oldS, oldR := doctorWorkerHere, staleWorkerDaemons, rerunWorkerInstall
	var ran []string
	n := 0
	doctorWorkerHere = func() bool { return worker }
	staleWorkerDaemons = func(context.Context, install.Runner, install.Options) []string {
		i := n
		n++
		if i >= len(answers) {
			i = len(answers) - 1
		}
		return answers[i]
	}
	rerunWorkerInstall = func(_ context.Context, _ *updater, bin string) error {
		ran = append(ran, bin)
		return nil
	}
	t.Cleanup(func() { doctorWorkerHere, staleWorkerDaemons, rerunWorkerInstall = oldW, oldS, oldR })
	return &ran, &n
}

func newTestUpdater(t *testing.T) *updater {
	t.Helper()
	exe := "/opt/test/grove"
	return &updater{runner: install.NewFakeRunner(), exe: exe, invoked: exe, dir: t.TempDir()}
}

func TestRestartStaleDaemons_StaleBrokerReruns(t *testing.T) {
	ran, _ := staleWorld(t, true, []string{"broker"}, nil)
	var out strings.Builder
	if err := newTestUpdater(t).restartStaleDaemons(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	if len(*ran) != 1 || (*ran)[0] != "/opt/test/grove" {
		t.Fatalf("install re-runs = %v", *ran)
	}
	if !strings.Contains(out.String(), "broker is running an older grove") || !strings.Contains(out.String(), "restarted the broker") {
		t.Errorf("output %q", out.String())
	}
}

func TestRestartStaleDaemons_FreshDoesNothing(t *testing.T) {
	ran, _ := staleWorld(t, true, nil)
	var out strings.Builder
	if err := newTestUpdater(t).restartStaleDaemons(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	if len(*ran) != 0 || out.Len() != 0 {
		t.Fatalf("re-runs %v, output %q", *ran, out.String())
	}
}

func TestRestartStaleDaemons_NotAWorkerDoesNothing(t *testing.T) {
	ran, calls := staleWorld(t, false, []string{"broker"})
	var out strings.Builder
	if err := newTestUpdater(t).restartStaleDaemons(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	if len(*ran) != 0 || *calls != 0 || out.Len() != 0 {
		t.Fatalf("re-runs %v, launchd looked %d times, output %q", *ran, *calls, out.String())
	}
}

func TestRestartStaleDaemons_StillStaleNamesDoctorFix(t *testing.T) {
	staleWorld(t, true, []string{"orchard-worker"}, []string{"orchard-worker"})
	var out strings.Builder
	if err := newTestUpdater(t).restartStaleDaemons(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "grove doctor --fix") {
		t.Errorf("output %q doesn't name the remediation", out.String())
	}
}

func TestRunSelfUpdate_AlreadyLatestRestartsStale(t *testing.T) {
	exe := ownBinary(t)
	stubUpdate(t, "0.1.97", exe, "v0.1.97", nil)
	ran, _ := staleWorld(t, true, []string{"broker"}, nil) // after stubUpdate, which resets the worker stub
	var out strings.Builder
	cmd := selfUpdateCmd
	cmd.SetOut(&out)
	cmd.SetContext(context.Background())
	if err := runSelfUpdate(cmd, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "is the latest release") || !strings.Contains(out.String(), "restarted the broker") || len(*ran) != 1 {
		t.Errorf("output %q, re-runs %v", out.String(), *ran)
	}
}
