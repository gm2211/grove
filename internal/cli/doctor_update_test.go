package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/install"
)

// stubUpdate makes doctor's grove-version row see this grove at version cur, at exe, with latest
// as the newest release (or lookupErr).
func stubUpdate(t *testing.T, cur, exe, latest string, lookupErr error) *install.FakeRunner {
	t.Helper()
	r := install.NewFakeRunner()
	r.NoDefault = true
	r.Script(exe+" --version", install.FakeResult{Stdout: "grove version " + cur + "\n"})
	oldV, oldU, oldL, oldB, oldW := Version, doctorUpdater, doctorLatestRelease, doctorBrew, doctorWorkerHere
	Version = cur
	doctorUpdater = func() (*updater, error) {
		return &updater{runner: r, exe: exe, invoked: exe, dir: t.TempDir()}, nil
	}
	doctorLatestRelease = func(context.Context, install.Runner) (string, error) { return latest, lookupErr }
	doctorBrew = func(string) string { return "" }
	doctorWorkerHere = func() bool { return false }
	t.Cleanup(func() {
		Version, doctorUpdater, doctorLatestRelease, doctorBrew, doctorWorkerHere = oldV, oldU, oldL, oldB, oldW
	})
	return r
}

func ownBinary(t *testing.T) string {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "grove")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return exe
}

func TestGroveVersion_NewerReleaseIsAnAutomaticFix(t *testing.T) {
	stubUpdate(t, "0.1.82", ownBinary(t), "v0.1.90", nil)
	r := groveVersionResult(context.Background())
	if r == nil || r.OK || r.Person || r.Name != groveVersionCheck {
		t.Fatalf("got %+v, want a failed row --fix repairs", r)
	}
	if !strings.Contains(r.Detail, "0.1.90 is out") || !strings.Contains(r.Detail, "0.1.82") {
		t.Errorf("detail %q doesn't name both versions", r.Detail)
	}
	if next, ok := onlyUpdate([]install.CheckResult{*r}); !ok || next != "0.1.90" {
		t.Errorf("onlyUpdate = %q, %v", next, ok)
	}
}

func TestGroveVersion_UpToDateAndOffline(t *testing.T) {
	stubUpdate(t, "0.1.90", ownBinary(t), "v0.1.90", nil)
	if r := groveVersionResult(context.Background()); r == nil || !r.OK || r.Warn {
		t.Fatalf("latest: got %+v, want OK", r)
	}
	stubUpdate(t, "0.1.90", ownBinary(t), "", errors.New("no network"))
	if r := groveVersionResult(context.Background()); r == nil || !r.OK || !r.Warn {
		t.Fatalf("offline: got %+v, want a warning that never fails the doctor", r)
	}
}

func TestGroveVersion_DevelopmentBuildHasNoRow(t *testing.T) {
	stubUpdate(t, "dev", ownBinary(t), "v0.1.90", nil)
	if r := groveVersionResult(context.Background()); r != nil {
		t.Fatalf("got %+v for a development build", r)
	}
}

func TestGroveVersion_HomebrewThisUserCantUpgradeNeedsThePerson(t *testing.T) {
	stubUpdate(t, "0.1.82", "/opt/homebrew/Cellar/grove/0.1.82/bin/grove", "v0.1.90", nil)
	r := groveVersionResult(context.Background())
	if r == nil || r.OK || !r.Person || !strings.Contains(r.Remediation, "brew upgrade grove") {
		t.Fatalf("got %+v, want a person step naming brew upgrade", r)
	}
}

func TestGroveVersion_HomebrewUpgradesThroughBrew(t *testing.T) {
	exe := "/opt/homebrew/Cellar/grove/0.1.82/bin/grove"
	r := stubUpdate(t, "0.1.82", exe, "v0.1.90", nil)
	doctorBrew = func(string) string { return "/opt/homebrew/bin/brew" }
	if row := groveVersionResult(context.Background()); row == nil || row.OK || row.Person {
		t.Fatalf("got %+v, want a row --fix repairs", row)
	}
	oldRunner := doctorRunner
	brewRan := false
	doctorRunner = attachedRunner{f: func(name string, args ...string) error {
		if name != "/opt/homebrew/bin/brew" || strings.Join(args, " ") != "upgrade gm2211/grove/grove" {
			t.Errorf("ran %s %v", name, args)
		}
		brewRan = true
		r.Script(exe+" --version", install.FakeResult{Stdout: "grove version 0.1.90\n"})
		return nil
	}}
	t.Cleanup(func() { doctorRunner = oldRunner })
	bin, err := updateGrove(context.Background(), io.Discard)
	if err != nil || !brewRan || bin != exe {
		t.Fatalf("updateGrove = %q, %v (brew ran: %v)", bin, err, brewRan)
	}
}

// Only a newer grove: doctor asks to update and does only that, never the worker install.
func TestDoctor_OnlyAnUpdateAsksToUpdate(t *testing.T) {
	row := install.CheckResult{Name: groveVersionCheck, Detail: "grove 0.1.90 is out; this is 0.1.82", Items: []string{"0.1.90"}}
	fixes := stubDoctor(t, true, []install.CheckResult{okRow, row}, []install.CheckResult{okRow})
	updated := 0
	old := doctorUpdateOnly
	doctorUpdateOnly = func(context.Context, io.Writer) error { updated++; return nil }
	t.Cleanup(func() { doctorUpdateOnly = old })
	out, err := runDoctorWith(t, "y\n")
	if err != nil || updated != 1 || *fixes != 0 {
		t.Fatalf("err %v, updated %d, full fixes %d:\n%s", err, updated, *fixes, out)
	}
	if !strings.Contains(out, "grove 0.1.90 is out. Update now?") {
		t.Errorf("no update prompt:\n%s", out)
	}
}

// attachedRunner is a Runner whose RunAttached is f; anything else panics.
type attachedRunner struct {
	install.Runner
	f func(name string, args ...string) error
}

func (a attachedRunner) RunAttached(_ context.Context, name string, args ...string) error {
	return a.f(name, args...)
}
