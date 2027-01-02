package install

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// runningWorker scripts launchd showing the Orchard worker's daemon running.
func runningWorker(r *FakeRunner) {
	r.Script("launchctl print system/"+orchardWorkerLabel, FakeResult{Stdout: "\tpid = 4242\n"})
}

// The worker runs the shim by path on every tart call, so a shim from another grove is replaced in
// place: a restart would drop the keychain unlock the worker holds in memory, and its jobs.
func TestTartHeadlessStep_StaleShimRestartsNothing(t *testing.T) {
	opts := testWorkerOptions(t.TempDir())
	r := NewFakeRunner()
	laysDownCopy(t, r, opts, "2.41.1")
	runningWorker(r)
	if err := os.WriteFile(groveTartShimPath(opts), []byte("#!/bin/sh\n# an older grove's\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	step := tartHeadlessStep(r, opts)
	if ok, _ := step.Check(context.Background()); ok {
		t.Fatal("a stale shim satisfies the step")
	}
	if err := step.Apply(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, c := range r.Calls {
		if c.Name == "kill" || c.Name == "/usr/bin/ditto" || strings.Contains(c.String(), "--sign") {
			t.Errorf("a shim-only change ran %s", c)
		}
	}
	if got, _ := os.ReadFile(groveTartShimPath(opts)); string(got) != groveTartShim(opts) {
		t.Errorf("shim not rewritten: %s", got)
	}
	if fi, err := os.Stat(groveTartShimPath(opts)); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("shim mode %v, %v", fi, err)
	}
	if left, _ := os.ReadDir(groveTartBinDir(opts)); len(left) != 1 {
		t.Errorf("temporary files left beside the shim: %v", left)
	}
}

func TestTartHeadlessStep_ANewTartStillRebuildsAndRestarts(t *testing.T) {
	opts := testWorkerOptions(t.TempDir())
	r := NewFakeRunner()
	laysDownCopy(t, r, opts, "2.42.0") // the copy was made from 2.41.1
	runningWorker(r)
	if err := tartHeadlessStep(r, opts).Apply(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !r.CalledWith("/usr/bin/ditto "+fakeTartApp+" "+groveTartAppDir(opts)+".new") || !r.CalledWith("kill -TERM 4242") {
		t.Errorf("want a rebuild and a restart, got %v", r.Calls)
	}
}

// The unattended re-install after an update passes no --server. The installed one is kept, so
// neither the wrapper nor the broker's job changes (either change restarts the worker).
func TestWorkerPlan_ReinstallKeepsTheInstalledServerURL(t *testing.T) {
	const server = "https://cp.tailnet.ts.net:8443/?a=1&b=2"
	for name, lay := range map[string]func(Options) (string, string){
		"daemon": func(o Options) (string, string) {
			_, installed := daemonPaths(o, brokerLabel)
			p, _ := workerDaemons(o)[1].Render()
			return installed, p
		},
		"rootless agent": func(o Options) (string, string) {
			p, _ := RenderLaunchAgent(workerDaemons(o)[1].Spec)
			return agentPlistPath(o, brokerLabel), p
		},
		"wrapper only": func(Options) (string, string) { return "", "" },
	} {
		t.Run(name, func(t *testing.T) {
			opts := testWorkerOptions(t.TempDir())
			opts.ServerURL = server
			wrapper := workerWrapper(opts, workerOrchardExecutable(opts))
			files := map[string]string{workerWrapperPath(opts): wrapper}
			if path, plist := lay(opts); path != "" {
				files[path] = plist
			}
			for path, body := range files {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
					t.Fatal(err)
				}
			}

			again := opts
			again.ServerURL, again.Controller, again.Token = "", "", ""
			r := NewFakeRunner()
			scriptTailscaleUp(r)
			steps, err := BuildPlan(r, again, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := stepNamed(t, steps, "orchard-worker-wrapper").Check(context.Background()); err != nil || !ok {
				t.Errorf("the re-install would rewrite the wrapper and restart the worker (%v)", err)
			}
		})
	}
}

// Another account's broker says nothing about this one's control plane.
func TestInstalledServerURL_IgnoresAnotherUsersDaemon(t *testing.T) {
	opts := testWorkerOptions(t.TempDir())
	other := opts
	other.User, other.ServerURL = "somebody-else", "https://other.tailnet.ts.net"
	_, installed := daemonPaths(opts, brokerLabel)
	plist, _ := workerDaemons(other)[1].Render()
	if err := os.MkdirAll(filepath.Dir(installed), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(installed, []byte(plist), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := installedServerURL(opts); got != "" {
		t.Errorf("installedServerURL = %q", got)
	}
}

// An update replaces the grove binary, so the broker is stale while the Orchard worker is not. The
// root script reloads only what needs it.
func TestWorkerDaemonsRootScript_LeavesACurrentWorkerRunning(t *testing.T) {
	opts := testWorkerOptions(t.TempDir())
	r := NewFakeRunner()
	ds := workerDaemons(opts)
	for _, d := range ds {
		_, installed := daemonPaths(opts, d.Label)
		plist, err := d.Render()
		if err != nil {
			t.Fatal(err)
		}
		if d.Label == brokerLabel {
			plist = "an older one"
		}
		if err := os.MkdirAll(filepath.Dir(installed), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(installed, []byte(plist), 0o644); err != nil {
			t.Fatal(err)
		}
		r.Script("launchctl print system/"+d.Label, FakeResult{Stdout: "program = " + d.Program + "\n"})
	}
	script, err := stepNamed(t, planWorker(t, r, opts), "worker-daemons").Root(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(script, orchardWorkerLabel) || !strings.Contains(script, "bootstrap system") || !strings.Contains(script, brokerLabel) {
		t.Errorf("want only the broker reloaded:\n%s", script)
	}
}

// An unattended re-install looks grove up with another PATH than the install did; the daemons keep
// running the grove they were installed with.
func TestWorkerPlan_UnattendedReinstallKeepsTheInstalledGrove(t *testing.T) {
	opts := testWorkerOptions(t.TempDir())
	installedBin := filepath.Join(opts.Home, "admin", "grove")
	opts.GroveBin = installedBin
	wrapper := workerWrapper(opts, workerOrchardExecutable(opts))
	_, installed := daemonPaths(opts, brokerLabel)
	plist, err := workerDaemons(opts)[1].Render()
	if err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{workerWrapperPath(opts): wrapper, installed: plist, installedBin: "grove"} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(UnattendedEnv, "1")
	again := opts
	again.GroveBin, again.Controller, again.Token = "", "", ""
	again.LookPath = lookPathOnly("tailscale", "grove")
	r := NewFakeRunner()
	scriptTailscaleUp(r)
	steps, err := BuildPlan(r, again, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := stepNamed(t, steps, "orchard-worker-wrapper").Check(context.Background()); err != nil || !ok {
		t.Errorf("the re-install would rewrite the wrapper and restart the worker (%v)", err)
	}
}
