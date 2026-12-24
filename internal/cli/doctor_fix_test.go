package cli

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/gm2211/grove/internal/install"
)

// runRoot runs the real command tree, the way a person typing grove does, so a flag that isn't
// wired up fails here ("unknown flag"), not on a Mac.
func runRoot(t *testing.T, args ...string) (string, error) {
	t.Helper()
	reset := func() {
		doctorFixFlag, doctorWorkerUser = false, ""
		for _, c := range []*cobra.Command{doctorCmd, selfUpdateCmd} {
			c.Flags().VisitAll(func(f *pflag.Flag) { f.Changed = false })
		}
	}
	reset()
	var out bytes.Buffer
	Root.SetOut(&out)
	Root.SetErr(&out)
	Root.SetArgs(args)
	t.Cleanup(func() {
		Root.SetArgs(nil)
		Root.SetOut(nil)
		Root.SetErr(nil)
		reset()
	})
	_, err := Root.ExecuteC()
	return out.String(), err
}

func TestDoctorFixFlagReachesTheFix(t *testing.T) {
	called := 0
	old := doctorFix
	doctorFix = func(context.Context, io.Reader, io.Writer) error { called++; return context.Canceled }
	t.Cleanup(func() { doctorFix = old })
	oldEUID := doctorEUID
	doctorEUID = func() int { return 501 }
	t.Cleanup(func() { doctorEUID = oldEUID })

	_, err := runRoot(t, "doctor", "--fix")
	if err != context.Canceled || called != 1 {
		t.Fatalf("grove doctor --fix: err %v, fix called %d times; want the fix's own error, once", err, called)
	}
}

func TestDoctorFixAsRootReachesFixAsRoot(t *testing.T) {
	var got string
	old := doctorFixRoot
	doctorFixRoot = func(context.Context, io.Writer) error { got = doctorWorkerUser; return nil }
	t.Cleanup(func() { doctorFixRoot = old })
	oldEUID := doctorEUID
	doctorEUID = func() int { return 0 }
	t.Cleanup(func() { doctorEUID = oldEUID })

	if _, err := runRoot(t, "doctor", "--fix", "--worker-user", "argos"); err != nil {
		t.Fatal(err)
	}
	if got != "argos" {
		t.Fatalf("worker user %q reached FixAsRoot, want argos", got)
	}
	if _, err := runRoot(t, "doctor"); err == nil {
		t.Fatal("root without --fix must refuse")
	}
}

func TestDoctorHelpShowsFixAndUpdateIsACommand(t *testing.T) {
	out, err := runRoot(t, "doctor", "--help")
	if err != nil || !strings.Contains(out, "--fix") {
		t.Fatalf("grove doctor --help doesn't offer --fix (err %v):\n%s", err, out)
	}
	if strings.Contains(out, "--worker-user") {
		t.Fatalf("--worker-user is internal and should be hidden:\n%s", out)
	}
	for _, name := range []string{"update", "self-update"} {
		out, err := runRoot(t, name, "--help")
		if err != nil || !strings.Contains(out, "--check") {
			t.Fatalf("grove %s --help: err %v\n%s", name, err, out)
		}
	}
}

// `grove doctor --fix` repairs an outdated grove-managed Tart by re-running the worker install,
// whose tart step reinstalls it.
func TestDoctorFixRerunsTheWorkerInstall(t *testing.T) {
	r := install.NewFakeRunner()
	var out strings.Builder
	if err := fixWorkerInstall(context.Background(), strings.NewReader(""), &out, r, "/x/grove", true); err != nil {
		t.Fatal(err)
	}
	if !r.CalledWith("/x/grove install --role worker") {
		t.Errorf("calls: %v", r.Calls)
	}
}
