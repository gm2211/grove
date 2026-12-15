package install

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/broker"
	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/nomadprobe"
)

type joinHarness struct {
	t      *testing.T
	now    time.Time
	dir    string
	tick   func(now time.Time)
	runner *FakeRunner
}

func newJoinHarness(t *testing.T) *joinHarness {
	dir := t.TempDir()
	return &joinHarness{t: t, now: time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC), dir: dir, runner: NewFakeRunner()}
}

func (h *joinHarness) report(problems []fleet.Problem, vms []fleet.WorkerVM, rejoin *fleet.RejoinAnswer) {
	h.t.Helper()
	if err := WriteNotJoinedReport(filepath.Join(h.dir, "not-joined.json"), problems, vms, rejoin, nil, nil, h.now); err != nil {
		h.t.Fatal(err)
	}
}

func (h *joinHarness) wait(relay string) JoinWait {
	return JoinWait{
		ReportPath: filepath.Join(h.dir, "not-joined.json"), RequestPath: filepath.Join(h.dir, "cred", "worker-request.json"),
		Version: "0.1.90", SkipProbe: true, Now: func() time.Time { return h.now },
		Sleep: func(_ context.Context, d time.Duration) error {
			h.now = h.now.Add(d)
			if h.tick != nil {
				h.tick(h.now)
			}
			return nil
		},
		CheckBroker: func(context.Context) CheckResult { return CheckResult{Name: "broker", OK: true} },
		RelayBase:   relay,
		Target:      func(context.Context) (string, error) { return "100.64.0.1:4647", nil },
		Dial:        func(context.Context, string) error { return nil },
	}
}

func relayServer(marker *atomic.Value) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/nomad-relay" {
			if m, _ := marker.Load().(string); m != "" {
				w.Write([]byte(m + "\n"))
				return
			}
		}
		http.NotFound(w, r)
	}))
}

func launchctlCalls(f *FakeRunner) int {
	n := 0
	for _, c := range f.Calls {
		if c.Name == "launchctl" {
			n++
		}
	}
	return n
}

func TestRepairNomadJoin_HealthyMacRestartsNothingAndAsksForNothing(t *testing.T) {
	h := newJoinHarness(t)
	var marker atomic.Value
	marker.Store(broker.NomadRelayMarker)
	srv := relayServer(&marker)
	defer srv.Close()
	h.tick = func(now time.Time) { h.report(nil, []fleet.WorkerVM{{Name: "vm-a", NodeReady: true}}, nil) }
	var out bytes.Buffer
	if err := RepairNomadJoin(context.Background(), h.runner, Options{Home: h.dir}, &out, h.wait(srv.URL)); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if launchctlCalls(h.runner) != 0 {
		t.Errorf("the broker was restarted although the relay answered: %v", h.runner.Calls)
	}
	if _, err := os.Stat(filepath.Join(h.dir, "cred", "worker-request.json")); err == nil {
		t.Error("a rebuild was requested for a healthy Mac")
	}
}

func TestRepairNomadJoin_RestartsTheBrokerOnlyWhenTheMarkerIsMissing(t *testing.T) {
	h := newJoinHarness(t)
	var marker atomic.Value
	srv := relayServer(&marker)
	defer srv.Close()
	h.runner.Script("launchctl print system/com.grove.broker", FakeResult{Stdout: "pid = 4242\n"})
	w := h.wait(srv.URL)
	base := w.Sleep
	w.Sleep = func(ctx context.Context, d time.Duration) error {
		if launchctlCalls(h.runner) > 0 {
			marker.Store(broker.NomadRelayMarker) // the restarted broker is the new one
		}
		return base(ctx, d)
	}
	h.tick = func(time.Time) { h.report(nil, []fleet.WorkerVM{{Name: "vm-a", NodeReady: true}}, nil) }
	var out bytes.Buffer
	if err := RepairNomadJoin(context.Background(), h.runner, Options{Home: h.dir}, &out, w); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if launchctlCalls(h.runner) == 0 || !strings.Contains(out.String(), "restarting") {
		t.Errorf("the broker was not restarted:\n%s", out.String())
	}
}

func TestRepairNomadJoin_OldBrokerNamesTheVersion(t *testing.T) {
	h := newJoinHarness(t)
	var marker atomic.Value
	srv := relayServer(&marker)
	defer srv.Close()
	err := RepairNomadJoin(context.Background(), h.runner, Options{Home: h.dir}, &bytes.Buffer{}, h.wait(srv.URL))
	if err == nil || !strings.Contains(err.Error(), "0.1.90") {
		t.Fatalf("err = %v, want it to name the grove version", err)
	}
}

func TestRepairNomadJoin_UnreachableNomadSaysTheRelayCantHelp(t *testing.T) {
	h := newJoinHarness(t)
	var marker atomic.Value
	marker.Store(broker.NomadRelayMarker)
	srv := relayServer(&marker)
	defer srv.Close()
	w := h.wait(srv.URL)
	w.Dial = func(context.Context, string) error { return os.ErrDeadlineExceeded }
	err := RepairNomadJoin(context.Background(), h.runner, Options{Home: h.dir}, &bytes.Buffer{}, w)
	if err == nil || !strings.Contains(err.Error(), "100.64.0.1:4647") || !strings.Contains(err.Error(), "relay can't help") {
		t.Fatalf("err = %v", err)
	}
}

func TestRepairNomadJoin_RequiresAFreshReport(t *testing.T) {
	h := newJoinHarness(t)
	var marker atomic.Value
	marker.Store(broker.NomadRelayMarker)
	srv := relayServer(&marker)
	defer srv.Close()
	h.report(nil, []fleet.WorkerVM{{Name: "vm-a", NodeReady: true}}, nil) // older than the start
	h.now = h.now.Add(time.Minute)
	err := RepairNomadJoin(context.Background(), h.runner, Options{Home: h.dir}, &bytes.Buffer{}, h.wait(srv.URL))
	if err == nil || !strings.Contains(err.Error(), "has not heard from the control plane") {
		t.Fatalf("err = %v, a stale report must not count", err)
	}
}

func TestRepairNomadJoin_RequestsARebuildAndWaitsForTheNodes(t *testing.T) {
	h := newJoinHarness(t)
	var marker atomic.Value
	marker.Store(broker.NomadRelayMarker)
	srv := relayServer(&marker)
	defer srv.Close()
	stuck := []fleet.Problem{{Kind: fleet.ProblemNotJoined, VM: "vm-a", Worker: "mac-1", Since: h.now.Add(-time.Hour)}}
	vm := func(ready bool) []fleet.WorkerVM {
		return []fleet.WorkerVM{{Name: "vm-a", Status: "running", NodeReady: ready}}
	}
	w := h.wait(srv.URL)
	step := 0
	h.tick = func(now time.Time) {
		req, err := ReadWorkerRequest(w.RequestPath)
		switch {
		case err == nil && step == 0:
			step = 1
			if !req.Rejoin || !workerRequestID.MatchString(req.ID) {
				t.Errorf("request = %+v", req)
			}
			h.report(stuck, vm(false), &fleet.RejoinAnswer{ID: req.ID, Accepted: true, VMs: []string{"vm-a"}})
		case step == 1:
			step = 2
			h.report(nil, vm(true), nil) // rebuilt, joined
		default:
			if step == 0 {
				h.report(stuck, vm(false), nil)
			}
		}
	}
	var out bytes.Buffer
	if err := RepairNomadJoin(context.Background(), h.runner, Options{Home: h.dir}, &out, w); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if step != 2 || !strings.Contains(out.String(), "will rebuild vm-a") {
		t.Fatalf("step %d:\n%s", step, out.String())
	}
}

func TestRepairNomadJoin_TimeoutNamesTheVMs(t *testing.T) {
	h := newJoinHarness(t)
	var marker atomic.Value
	marker.Store(broker.NomadRelayMarker)
	srv := relayServer(&marker)
	defer srv.Close()
	stuck := []fleet.Problem{{Kind: fleet.ProblemNotJoined, VM: "vm-mac", Worker: "mac-1", Since: h.now.Add(-time.Hour)}}
	w := h.wait(srv.URL)
	h.tick = func(time.Time) {
		var ans *fleet.RejoinAnswer
		if req, err := ReadWorkerRequest(w.RequestPath); err == nil {
			ans = &fleet.RejoinAnswer{ID: req.ID, Accepted: true, VMs: []string{"vm-mac"}}
		}
		h.report(stuck, []fleet.WorkerVM{{Name: "vm-mac", Status: "running", StatusMessage: "booted"}}, ans)
	}
	err := RepairNomadJoin(context.Background(), h.runner, Options{Home: h.dir}, &bytes.Buffer{}, w)
	if err == nil || !strings.Contains(err.Error(), "vm-mac") || !strings.Contains(err.Error(), "macOS") {
		t.Fatalf("err = %v", err)
	}
}

func TestVerifyWorkerNomad(t *testing.T) {
	ok := []fleet.WorkerVM{{Name: "a", Status: "running", NodeReady: true}}
	t.Run("joined", func(t *testing.T) {
		h := newJoinHarness(t)
		h.tick = func(time.Time) { h.report(nil, ok, nil) }
		if err := VerifyWorkerNomad(context.Background(), h.runner, Options{Home: h.dir}, &bytes.Buffer{}, 20*time.Minute, h.wait("")); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("no VMs is a warning", func(t *testing.T) {
		h := newJoinHarness(t)
		h.tick = func(time.Time) { h.report(nil, nil, nil) }
		var out bytes.Buffer
		if err := VerifyWorkerNomad(context.Background(), h.runner, Options{Home: h.dir}, &out, 20*time.Minute, h.wait("")); err != nil || !strings.Contains(out.String(), "warning") {
			t.Fatalf("err=%v out=%s", err, out.String())
		}
	})
	t.Run("pending VMs time out naming them", func(t *testing.T) {
		h := newJoinHarness(t)
		h.tick = func(time.Time) {
			h.report(nil, []fleet.WorkerVM{{Name: "slow", Status: "pending", StatusMessage: "pulling image"}}, nil)
		}
		err := VerifyWorkerNomad(context.Background(), h.runner, Options{Home: h.dir}, &bytes.Buffer{}, 10*time.Minute, h.wait(""))
		if err == nil || !strings.Contains(err.Error(), "slow") || !strings.Contains(err.Error(), "pulling image") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("stuck VMs are repaired once", func(t *testing.T) {
		h := newJoinHarness(t)
		var marker atomic.Value
		marker.Store(broker.NomadRelayMarker)
		srv := relayServer(&marker)
		defer srv.Close()
		stuck := []fleet.Problem{{Kind: fleet.ProblemNotJoined, VM: "a", Worker: "w", Since: h.now.Add(-time.Hour)}}
		w := h.wait(srv.URL)
		repairs := 0
		h.tick = func(time.Time) {
			if req, err := ReadWorkerRequest(w.RequestPath); err == nil {
				repairs++
				_ = os.Remove(w.RequestPath)
				h.report(nil, ok, &fleet.RejoinAnswer{ID: req.ID, Accepted: true, VMs: []string{"a"}})
				return
			}
			if repairs == 0 {
				h.report(stuck, []fleet.WorkerVM{{Name: "a", Status: "running"}}, nil)
			} else {
				h.report(nil, ok, nil)
			}
		}
		if err := VerifyWorkerNomad(context.Background(), h.runner, Options{Home: h.dir}, &bytes.Buffer{}, 20*time.Minute, w); err != nil {
			t.Fatal(err)
		}
		if repairs != 1 {
			t.Fatalf("repairs = %d, want 1", repairs)
		}
	})
}

func TestWorkerRequestFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "credentials", "worker-request.json")
	id, _ := NewWorkerRequestID()
	if err := WriteWorkerRequest(path, WorkerRequest{ID: id, Rejoin: true}); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", info.Mode())
	}
	got, err := ReadWorkerRequest(path)
	if err != nil || got.HeaderValue() != "rejoin="+id {
		t.Fatalf("%+v %v", got, err)
	}
	// Strict JSON, oversize and symlinks are refused.
	os.WriteFile(path, []byte(`{"id":"`+id+`","rejoin":true,"extra":1}`), 0o600)
	if _, err := ReadWorkerRequest(path); err == nil {
		t.Error("an unknown field was accepted")
	}
	os.WriteFile(path, []byte(strings.Repeat(" ", WorkerRequestMax+1)), 0o600)
	if _, err := ReadWorkerRequest(path); err == nil {
		t.Error("an oversize file was accepted")
	}
	os.Remove(path)
	real := filepath.Join(dir, "real.json")
	os.WriteFile(real, []byte(`{"id":"`+id+`","rejoin":true}`), 0o600)
	os.Symlink(real, path)
	if _, err := ReadWorkerRequest(path); err == nil {
		t.Error("a symlink was followed")
	}
	if (WorkerRequest{ID: "short", Rejoin: true}).HeaderValue() != "" || (WorkerRequest{ID: id}).HeaderValue() != "" {
		t.Error("an invalid request produced a header")
	}
}

func TestVerifyControlPlaneNomad(t *testing.T) {
	ok := func(name string) func(context.Context) CheckResult {
		return func(context.Context) CheckResult { return CheckResult{Name: name, OK: true, Detail: "fine"} }
	}
	now := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	sleep := func(_ context.Context, d time.Duration) error { now = now.Add(d); return nil }
	v := ControlPlaneVerify{Nomad: ok("nomad"), NomadToken: ok("nomad-token"), NomadTLS: ok("nomad-tls"), Server: ok("grove-server"), Sandbox: ok("sandbox-host"), Joined: ok("vms-joined"),
		Now: func() time.Time { return now }, Sleep: sleep}
	polls := 0
	v.Nomad = func(context.Context) CheckResult {
		polls++
		if polls < 3 {
			return CheckResult{Name: "nomad", Detail: "no leader"}
		}
		return CheckResult{Name: "nomad", OK: true, Detail: "up"}
	}
	var out bytes.Buffer
	if err := v.Run(context.Background(), &out); err != nil || polls != 3 {
		t.Fatalf("err=%v polls=%d", err, polls)
	}
	v.Server = func(context.Context) CheckResult {
		return CheckResult{Name: "grove-server", Detail: "refused", Remediation: "look at the log"}
	}
	err := v.Run(context.Background(), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "grove-server") || !strings.Contains(err.Error(), "1m0s") {
		t.Fatalf("err = %v", err)
	}
	v.Server = ok("grove-server")
	v.Sandbox = func(context.Context) CheckResult { return CheckResult{Name: "sandbox-host", Detail: "no ready node"} }
	if err := v.Run(context.Background(), &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "1m30s") {
		t.Fatalf("sandbox err = %v", err)
	}
	v.Sandbox = ok("sandbox-host")
	v.NomadToken = func(context.Context) CheckResult { return CheckResult{Name: "nomad-token", Detail: "denied"} }
	if err := v.Run(context.Background(), &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "nomad-token") {
		t.Fatalf("token err = %v", err)
	}
}

func probeResult(id string, done bool, vms ...nomadprobe.VMResult) *nomadprobe.Result {
	return &nomadprobe.Result{ID: id, Done: done, VMs: vms}
}

func (h *joinHarness) reportProbe(vms []fleet.WorkerVM, probe *nomadprobe.Result) {
	h.t.Helper()
	if err := WriteNotJoinedReport(filepath.Join(h.dir, "not-joined.json"), nil, vms, nil, probe, nil, h.now); err != nil {
		h.t.Fatal(err)
	}
}

func TestRunNomadProbe(t *testing.T) {
	vms := []fleet.WorkerVM{{Name: "linux-a-1", Status: "running", NodeReady: true}}
	passing := []nomadprobe.VMResult{{VM: "linux-a-1", Pool: "linux", Status: "ok", Detail: "ran a test job"}}
	t.Run("prints a line per VM", func(t *testing.T) {
		h := newJoinHarness(t)
		w := h.wait("")
		var out bytes.Buffer
		h.tick = func(time.Time) {
			req, err := ReadWorkerRequest(w.RequestPath)
			if err != nil {
				return
			}
			if !req.Probe || req.Rejoin || req.HeaderValue() != "probe="+req.ID {
				t.Errorf("request = %+v", req)
			}
			h.reportProbe(vms, probeResult(req.ID, true, append(passing, nomadprobe.VMResult{VM: "linux-a-2", Pool: "linux", Status: "ok", Detail: "running a job"})...))
		}
		if err := RunNomadProbe(context.Background(), Options{Home: h.dir}, &out, w); err != nil {
			t.Fatalf("%v\n%s", err, out.String())
		}
		for _, want := range []string{"✓ linux-a-1 linux: ran a test job", "✓ linux-a-2 linux: running a job"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("output lacks %q:\n%s", want, out.String())
			}
		}
	})
	t.Run("waits through progress and ignores another id's answer", func(t *testing.T) {
		h := newJoinHarness(t)
		w := h.wait("")
		n := 0
		h.tick = func(time.Time) {
			req, err := ReadWorkerRequest(w.RequestPath)
			if err != nil {
				return
			}
			n++
			switch {
			case n == 1:
				h.reportProbe(vms, probeResult("ffffffffffffffffffffffffffffffff", true, nomadprobe.VMResult{VM: "stale", Status: "failed"}))
			case n == 2:
				h.reportProbe(vms, probeResult(req.ID, false))
			default:
				h.reportProbe(vms, probeResult(req.ID, true, passing...))
			}
		}
		if err := RunNomadProbe(context.Background(), Options{Home: h.dir}, &bytes.Buffer{}, w); err != nil || n != 3 {
			t.Fatalf("err=%v n=%d", err, n)
		}
	})
	t.Run("a failure names the VM", func(t *testing.T) {
		h := newJoinHarness(t)
		w := h.wait("")
		h.tick = func(time.Time) {
			if req, err := ReadWorkerRequest(w.RequestPath); err == nil {
				h.reportProbe(vms, probeResult(req.ID, true, passing[0], nomadprobe.VMResult{VM: "linux-a-2", Pool: "linux", Status: "timeout", Detail: "no result in 2m0s"}))
			}
		}
		var out bytes.Buffer
		err := RunNomadProbe(context.Background(), Options{Home: h.dir}, &out, w)
		if err == nil || !strings.Contains(err.Error(), "linux-a-2") || strings.Contains(err.Error(), "linux-a-1") || !strings.Contains(out.String(), "✗ linux-a-2 linux: no result") {
			t.Fatalf("err=%v\n%s", err, out.String())
		}
	})
	t.Run("a refusal is an error, no VMs is a note", func(t *testing.T) {
		h := newJoinHarness(t)
		w := h.wait("")
		h.tick = func(time.Time) {
			if req, err := ReadWorkerRequest(w.RequestPath); err == nil {
				h.reportProbe(vms, &nomadprobe.Result{ID: req.ID, Done: true, Refused: true, Note: "a test job ran for this worker less than 10m0s ago"})
			}
		}
		if err := RunNomadProbe(context.Background(), Options{Home: h.dir}, &bytes.Buffer{}, w); err == nil || !strings.Contains(err.Error(), "less than 10m0s ago") {
			t.Fatalf("refusal: %v", err)
		}
		h.tick = func(time.Time) {
			if req, err := ReadWorkerRequest(w.RequestPath); err == nil {
				h.reportProbe(vms, &nomadprobe.Result{ID: req.ID, Done: true, Note: "no running VM of this worker is in a pool that takes test jobs"})
			}
		}
		var out bytes.Buffer
		if err := RunNomadProbe(context.Background(), Options{Home: h.dir}, &out, w); err != nil || !strings.Contains(out.String(), "nothing to test") {
			t.Fatalf("no VMs: err=%v\n%s", err, out.String())
		}
	})
	t.Run("an older control plane times out and the request is withdrawn", func(t *testing.T) {
		h := newJoinHarness(t)
		w := h.wait("")
		h.tick = func(time.Time) { h.reportProbe(vms, nil) }
		err := RunNomadProbe(context.Background(), Options{Home: h.dir}, &bytes.Buffer{}, w)
		if err == nil || !strings.Contains(err.Error(), "older") {
			t.Fatalf("err = %v", err)
		}
		if _, rerr := ReadWorkerRequest(w.RequestPath); rerr == nil {
			t.Error("the unanswered request file was left behind")
		}
	})
}

func TestVerifyWorkerNomad_TestJob(t *testing.T) {
	ok := []fleet.WorkerVM{{Name: "linux-a-1", Status: "running", NodeReady: true}}
	good := nomadprobe.VMResult{VM: "linux-a-1", Pool: "linux", Status: "ok", Detail: "ran a test job"}
	bad := nomadprobe.VMResult{VM: "linux-a-1", Pool: "linux", Status: "failed", Detail: "driver error"}
	run := func(t *testing.T, skip bool, results ...nomadprobe.VMResult) (error, string, int, int) {
		h := newJoinHarness(t)
		var marker atomic.Value
		marker.Store(broker.NomadRelayMarker)
		srv := relayServer(&marker)
		defer srv.Close()
		w := h.wait(srv.URL)
		w.SkipProbe = skip
		probes, repairs := 0, 0
		h.tick = func(time.Time) {
			req, err := ReadWorkerRequest(w.RequestPath)
			if err != nil {
				h.reportProbe(ok, nil)
				return
			}
			_ = os.Remove(w.RequestPath)
			if req.Probe {
				res := results[min(probes, len(results)-1)]
				probes++
				h.reportProbe(ok, probeResult(req.ID, true, res))
			} else {
				repairs++
				h.report(nil, ok, &fleet.RejoinAnswer{ID: req.ID})
			}
		}
		var out bytes.Buffer
		err := VerifyWorkerNomad(context.Background(), h.runner, Options{Home: h.dir}, &out, 20*time.Minute, w)
		return err, out.String(), probes, repairs
	}
	t.Run("runs once the VMs are nodes", func(t *testing.T) {
		if err, out, probes, _ := run(t, false, good); err != nil || probes != 1 || !strings.Contains(out, "✓ linux-a-1") {
			t.Fatalf("err=%v probes=%d\n%s", err, probes, out)
		}
	})
	t.Run("--no-test-job skips it", func(t *testing.T) {
		if err, _, probes, _ := run(t, true, bad); err != nil || probes != 0 {
			t.Fatalf("err=%v probes=%d", err, probes)
		}
	})
	t.Run("a failure repairs once and probes again", func(t *testing.T) {
		err, out, probes, _ := run(t, false, bad, good)
		if err != nil || probes != 2 || !strings.Contains(out, "repairing once") {
			t.Fatalf("err=%v probes=%d\n%s", err, probes, out)
		}
	})
	t.Run("a failure that stays names the VM", func(t *testing.T) {
		err, _, probes, _ := run(t, false, bad)
		if err == nil || probes != 2 || !strings.Contains(err.Error(), "linux-a-1") || !strings.Contains(err.Error(), "driver error") {
			t.Fatalf("err=%v probes=%d", err, probes)
		}
	})
}

func TestWorkerRequestHeaderValue_Probe(t *testing.T) {
	id, _ := NewWorkerRequestID()
	for req, want := range map[WorkerRequest]string{
		{ID: id, Probe: true}:               "probe=" + id,
		{ID: id, Rejoin: true, Probe: true}: "rejoin=" + id + ",probe=" + id,
		{ID: id}:                            "",
		{ID: "short", Probe: true}:          "",
	} {
		if got := req.HeaderValue(); got != want {
			t.Errorf("%+v = %q, want %q", req, got, want)
		}
	}
}

// A broker that is still a LaunchAgent runs while its user is logged in: the join repair goes on
// with it (the launch shape is doctor's own finding), while a broker that isn't right otherwise
// stops the repair.
func TestRepairNomadJoin_LaunchAgentBrokerIsNotABlocker(t *testing.T) {
	h := newJoinHarness(t)
	var marker atomic.Value
	marker.Store(broker.NomadRelayMarker)
	srv := relayServer(&marker)
	defer srv.Close()
	h.tick = func(now time.Time) { h.report(nil, []fleet.WorkerVM{{Name: "vm-a", NodeReady: true}}, nil) }
	w := h.wait(srv.URL)
	w.CheckBroker = func(context.Context) CheckResult {
		return CheckResult{Name: "broker", Detail: "still a LaunchAgent", shapeOnly: true}
	}
	var out bytes.Buffer
	if err := RepairNomadJoin(context.Background(), h.runner, Options{Home: h.dir}, &out, w); err != nil {
		t.Fatalf("a LaunchAgent broker stopped the repair: %v\n%s", err, out.String())
	}
	w.CheckBroker = func(context.Context) CheckResult {
		return CheckResult{Name: "broker", Detail: "not installed"}
	}
	if err := RepairNomadJoin(context.Background(), h.runner, Options{Home: h.dir}, &out, w); err == nil {
		t.Fatal("a missing broker did not stop the repair")
	}
}
