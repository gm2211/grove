package install

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func namedSteps(names ...string) []Step {
	out := make([]Step, len(names))
	for i, n := range names {
		out[i] = Step{Name: n}
	}
	return out
}

// A re-run must know which grove last brought this machine to its plan, per role, and keep the
// other role's record when it writes its own.
func TestSetupStateRoundTrip(t *testing.T) {
	t.Setenv("GROVE_CONFIG", filepath.Join(t.TempDir(), "config.yaml"))
	opts := Options{}
	if _, ok := LoadSetupState(opts, RoleWorker); ok {
		t.Fatal("no record yet, but LoadSetupState found one")
	}
	at := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	if err := RecordSetupState(opts, RoleWorker, "v0.1.80", namedSteps("tart", "worker-daemons"), at); err != nil {
		t.Fatal(err)
	}
	if err := RecordSetupState(opts, RoleClient, "v0.1.81", namedSteps("config"), at); err != nil {
		t.Fatal(err)
	}
	got, ok := LoadSetupState(opts, RoleWorker)
	if !ok || got.Version != "v0.1.80" || !got.At.Equal(at) || strings.Join(got.Steps, ",") != "tart,worker-daemons" {
		t.Fatalf("worker record = %+v, %v", got, ok)
	}
	if c, ok := LoadSetupState(opts, RoleClient); !ok || c.Version != "v0.1.81" {
		t.Fatalf("client record lost: %+v, %v", c, ok)
	}
}

func TestDiffSetup(t *testing.T) {
	prev := SetupState{Steps: []string{"tart", "launchagent:orchard-worker", "host-firewall"}}
	d := DiffSetup(prev, namedSteps("tart", "worker-daemons", "host-firewall", "disable-sleep"))
	if strings.Join(d.Added, ",") != "worker-daemons,disable-sleep" {
		t.Errorf("added = %v", d.Added)
	}
	if strings.Join(d.Removed, ",") != "launchagent:orchard-worker" {
		t.Errorf("removed = %v", d.Removed)
	}
}

// The line a re-run ends with counts every step: a step with no result was already right.
func TestSummarizePlan(t *testing.T) {
	steps := namedSteps("a", "b", "c", "d", "e", "f")
	results := []StepResult{
		{Step: "b", Needed: true, Applied: true},
		{Step: "c", Needed: true, Skipped: true},
		{Step: "d", Unavailable: "rootless"},
		{Step: "e", Needed: true, Err: errors.New("boom")},
	}
	s := SummarizePlan(steps, results)
	want := PlanSummary{Checked: 6, Right: 2, Changed: 1, Root: 1, Unavailable: 1, Failed: 1}
	if s != want {
		t.Fatalf("summary = %+v, want %+v", s, want)
	}
	if got := s.String(); got != "checked 6 steps: 2 already right, 1 changed, 1 need root, 1 not available here, 1 failed" {
		t.Errorf("String() = %q", got)
	}
}

func TestPrintSetupDiff(t *testing.T) {
	prev := SetupState{Version: "v0.1.80", At: time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC), Steps: []string{"tart", "old"}}
	var buf bytes.Buffer
	PrintSetupDiff(&buf, prev, false, "v0.1.83", namedSteps("tart"))
	if buf.Len() != 0 {
		t.Fatalf("first install printed %q", buf.String())
	}
	PrintSetupDiff(&buf, SetupState{Version: "v0.1.83", Steps: []string{"tart"}}, true, "v0.1.83", namedSteps("tart"))
	if buf.Len() != 0 {
		t.Fatalf("same grove, same steps printed %q", buf.String())
	}
	PrintSetupDiff(&buf, prev, true, "v0.1.83", namedSteps("tart", "new"))
	out := buf.String()
	for _, want := range []string{"grove 0.1.80", "grove 0.1.83", "new steps since then:   new", "steps no longer in it:  old"} {
		if !strings.Contains(out, want) {
			t.Errorf("diff output lacks %q:\n%s", want, out)
		}
	}
}
