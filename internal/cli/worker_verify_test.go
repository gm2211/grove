package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/install"
)

// grove doctor --fix on a Mac with a worker re-runs its install and then repairs the VMs that
// never joined Nomad.
func TestFixDoctor_RepairsNomadJoinAfterTheWorkerInstall(t *testing.T) {
	installedWorkerHere(t, "http://100.64.0.1:6130")
	calls, probes := 0, 0
	oldRepair, oldProbe, oldRunner := repairNomadJoin, runNomadProbe, doctorRunner
	t.Cleanup(func() { repairNomadJoin, runNomadProbe, doctorRunner = oldRepair, oldProbe, oldRunner })
	repairNomadJoin = func(context.Context, io.Writer) error { calls++; return nil }
	runNomadProbe = func(context.Context, io.Writer) error { probes++; return nil }
	fake := install.NewFakeRunner()
	fake.Script("/usr/bin/id -Gn", install.FakeResult{Stdout: "staff admin\n"})
	doctorRunner = fake
	var out bytes.Buffer
	if err := fixDoctor(context.Background(), strings.NewReader(""), &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if calls != 1 {
		t.Fatalf("repairNomadJoin called %d times, want once\n%s", calls, out.String())
	}
	if probes != 1 {
		t.Fatalf("the test job ran %d times, want once after the repair\n%s", probes, out.String())
	}
}

// A failed repair is not followed by a test job, and a failed test job fails the fix.
func TestFixDoctor_TestJobOnlyAfterASuccessfulRepairAndItsFailureFails(t *testing.T) {
	installedWorkerHere(t, "http://100.64.0.1:6130")
	oldRepair, oldProbe, oldRunner := repairNomadJoin, runNomadProbe, doctorRunner
	t.Cleanup(func() { repairNomadJoin, runNomadProbe, doctorRunner = oldRepair, oldProbe, oldRunner })
	fake := install.NewFakeRunner()
	fake.Script("/usr/bin/id -Gn", install.FakeResult{Stdout: "staff admin\n"})
	doctorRunner = fake
	probes := 0
	runNomadProbe = func(context.Context, io.Writer) error { probes++; return errors.New("the test job failed on vm-a") }
	repairNomadJoin = func(context.Context, io.Writer) error { return errors.New("relay down") }
	var out bytes.Buffer
	if err := fixDoctor(context.Background(), strings.NewReader(""), &out); err == nil || probes != 0 {
		t.Fatalf("failed repair: err=%v probes=%d", err, probes)
	}
	repairNomadJoin = func(context.Context, io.Writer) error { return nil }
	err := fixDoctor(context.Background(), strings.NewReader(""), &out)
	if err == nil || probes != 1 || !strings.Contains(err.Error(), "vm-a") {
		t.Fatalf("failed test job: err=%v probes=%d", err, probes)
	}
}

// grove setup waits for this Mac's nodes once the worker is online (and, for --user, runs
// `grove worker verify` as the worker user through the admin's sudo session).
func TestSetupVerifyNomad_RunsWorkerVerifyAsTheUser(t *testing.T) {
	fake := install.NewFakeRunner()
	var out bytes.Buffer
	if err := setupVerifyNomadImpl(context.Background(), fake, &out, "argos", "/opt/grove"); err != nil {
		t.Fatal(err)
	}
	got := ""
	for _, c := range fake.Calls {
		got = c.Name + " " + strings.Join(c.Args, " ")
	}
	if got != "/usr/bin/sudo -n -u argos -H -- /opt/grove worker verify" {
		t.Fatalf("ran %q", got)
	}
	called := 0
	old := verifyWorkerNomad
	t.Cleanup(func() { verifyWorkerNomad = old })
	verifyWorkerNomad = func(context.Context, io.Writer, time.Duration, bool) error { called++; return nil }
	if err := setupVerifyNomadImpl(context.Background(), fake, &out, "", ""); err != nil || called != 1 {
		t.Fatalf("in-process verify: err=%v called=%d", err, called)
	}
}

func TestSetupReconcile_VerifiesNomadAndFailsWhenTheNodesDontJoin(t *testing.T) {
	installedWorkerHere(t, "http://100.64.0.1:6130")
	stubReconcile(t, install.RootRan, nil)
	calls := 0
	old := setupVerifyNomad
	t.Cleanup(func() { setupVerifyNomad = old })
	setupVerifyNomad = func(context.Context, install.Runner, io.Writer, string, string) error {
		calls++
		return context.DeadlineExceeded
	}
	cmd, out := setupCmdForTest()
	err := runSetup(cmd, nil)
	if err == nil || calls != 1 {
		t.Fatalf("err=%v calls=%d\n%s", err, calls, out)
	}
	if strings.Contains(out.String(), "every check passes") {
		t.Errorf("setup claimed success:\n%s", out)
	}
}
