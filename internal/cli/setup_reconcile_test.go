package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/gm2211/grove/internal/install"
)

// installedWorkerHere makes this account look like one whose worker is already installed.
func installedWorkerHere(t *testing.T, server string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("GROVE_CONFIG", filepath.Join(dir, "config.yaml"))
	if err := os.WriteFile(filepath.Join(dir, "run-orchard-worker.zsh"), []byte("#!/bin/zsh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "worker-identity.json"), []byte(`{"name":"studio","labels":"host=studio"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if server != "" {
		if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("server:\n  url: "+server+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

type reconcileSpy struct {
	applied []install.Options
	updated int
	health  int
}

func stubReconcile(t *testing.T, outcome install.RootOutcome, healthErr error) *reconcileSpy {
	t.Helper()
	spy := &reconcileSpy{}
	oldOS, oldUpdate, oldApply, oldHealth := runtimeOS, setupUpdate, setupReconcileApply, setupHealth
	oldServer, oldRejoin, oldUser := setupServer, setupRejoin, setupUser
	t.Cleanup(func() {
		runtimeOS, setupUpdate, setupReconcileApply, setupHealth = oldOS, oldUpdate, oldApply, oldHealth
		setupServer, setupRejoin, setupUser = oldServer, oldRejoin, oldUser
	})
	runtimeOS = func() string { return "darwin" }
	stubPrerequisites(t, true)
	setupUpdate = func(context.Context, io.Writer) { spy.updated++ }
	setupReconcileApply = func(_ *cobra.Command, opts install.Options) (install.RootOutcome, error) {
		spy.applied = append(spy.applied, opts)
		return outcome, nil
	}
	setupHealth = func(context.Context, io.Writer) ([]install.CheckResult, error) {
		spy.health++
		return nil, healthErr
	}
	setupUser, setupRejoin, setupServer = "", false, ""
	return spy
}

func setupCmdForTest() (*cobra.Command, *bytes.Buffer) {
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.Flags().Bool("rootless", false, "")
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetContext(context.Background())
	return cmd, &out
}

// Re-running `grove setup` on a Mac that is already set up must not ask for a new approval: it
// updates grove, re-runs the worker plan (which applies only the steps that differ) and ends with
// the doctor's checks.
func TestSetupOnAnInstalledWorkerReconcilesInsteadOfJoining(t *testing.T) {
	installedWorkerHere(t, "http://100.64.0.1:6130")
	spy := stubReconcile(t, install.RootRan, nil)
	cmd, out := setupCmdForTest()
	if err := runSetup(cmd, nil); err != nil {
		t.Fatalf("runSetup: %v\n%s", err, out)
	}
	if spy.updated != 1 || len(spy.applied) != 1 || spy.health != 1 {
		t.Fatalf("update=%d apply=%d health=%d, want 1 each", spy.updated, len(spy.applied), spy.health)
	}
	if o := spy.applied[0]; o.Role != install.RoleWorker || o.Token != "" || o.Controller != "" {
		t.Errorf("reconcile ran with %+v; want the worker role and no join credentials", o)
	}
	for _, want := range []string{`worker "studio"`, "http://100.64.0.1:6130", "Nothing is joined again", "every check passes"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out.String(), "grove join approve") {
		t.Errorf("a reconcile asked for approval:\n%s", out)
	}
}

// --server naming another control plane is a different Mac's setup, not a repair: refuse unless
// --rejoin, and touch nothing.
func TestSetupReconcileRefusesAnotherServerWithoutRejoin(t *testing.T) {
	installedWorkerHere(t, "http://100.64.0.1:6130")
	spy := stubReconcile(t, install.RootRan, nil)
	setupServer = "http://100.64.0.9:6130/"
	cmd, _ := setupCmdForTest()
	err := runSetup(cmd, nil)
	if err == nil || !strings.Contains(err.Error(), "--rejoin") {
		t.Fatalf("err = %v, want a refusal naming --rejoin", err)
	}
	if spy.updated+len(spy.applied)+spy.health != 0 {
		t.Fatalf("refused setup still did work: %+v", spy)
	}
	// The same server, spelled with a trailing slash, is a reconcile.
	setupServer = "http://100.64.0.1:6130/"
	if err := runSetup(cmd, nil); err != nil || len(spy.applied) != 1 {
		t.Fatalf("same server: err=%v applied=%d", err, len(spy.applied))
	}
}

// Root steps printed for an admin mean the Mac isn't reconciled yet: say so, and don't claim health.
func TestSetupReconcileWithPrintedRootSteps(t *testing.T) {
	installedWorkerHere(t, "")
	spy := stubReconcile(t, install.RootPrinted, nil)
	cmd, _ := setupCmdForTest()
	err := runSetup(cmd, nil)
	if err == nil || !strings.Contains(err.Error(), "root steps are not done yet") {
		t.Fatalf("err = %v", err)
	}
	if spy.health != 0 {
		t.Fatal("health printed before the root steps ran")
	}
}

// Checks that still fail after reconciling fail the command, so a script sees it.
func TestSetupReconcileReportsFailingChecks(t *testing.T) {
	installedWorkerHere(t, "")
	stubReconcile(t, install.RootNone, io.ErrUnexpectedEOF)
	old := stdinIsTerminal
	stdinIsTerminal = func() bool { return false }
	t.Cleanup(func() { stdinIsTerminal = old })
	cmd, _ := setupCmdForTest()
	if err := runSetup(cmd, nil); err == nil || !strings.Contains(err.Error(), "grove doctor") {
		t.Fatalf("err = %v, want one pointing at grove doctor", err)
	}
}

// stubPrerequisites makes the Mac's Command Line Tools (and Xcode) present or not, and returns the
// runner the wizard's commands go to.
func stubPrerequisites(t *testing.T, clt bool) *install.FakeRunner {
	t.Helper()
	fr := install.NewFakeRunner()
	if clt {
		fr.Script("/usr/bin/xcode-select -p", install.FakeResult{Stdout: t.TempDir() + "\n"})
	} else {
		fr.Script("/usr/bin/xcode-select -p", install.FakeResult{Err: io.EOF})
	}
	oldR, oldX := wizardRunner, xcodeAppExists
	t.Cleanup(func() { wizardRunner, xcodeAppExists = oldR, oldX })
	wizardRunner = fr
	xcodeAppExists = func() bool { return true }
	return fr
}
