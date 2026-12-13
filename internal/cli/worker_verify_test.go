package cli

import (
	"bytes"
	"context"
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
	calls := 0
	oldRepair, oldRunner := repairNomadJoin, doctorRunner
	t.Cleanup(func() { repairNomadJoin, doctorRunner = oldRepair, oldRunner })
	repairNomadJoin = func(context.Context, io.Writer) error { calls++; return nil }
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
	verifyWorkerNomad = func(context.Context, io.Writer, time.Duration) error { called++; return nil }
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
