package fleet

import (
	"strings"
	"testing"
	"time"
)

func TestNotJoinedByWorker(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	old := now.Add(-39 * time.Hour)
	ps := []Problem{
		{Kind: ProblemNotJoined, VM: "macos-b-0", Worker: "b", Since: now.Add(-time.Hour)},
		{Kind: ProblemNotJoined, VM: "linux-a-1", Worker: "a", Since: old.Add(time.Hour), Reason: "dial tcp 1.2.3.4:4647: i/o timeout", Fix: NotJoinedFix(""), Grove: ""},
		{Kind: ProblemNotJoined, VM: "linux-a-0", Worker: "a", Since: old, Fix: NotJoinedFix("")},
		{Kind: ProblemBootLoop, VM: "x", Worker: "a"},
		{Kind: ProblemNotJoined, VM: "gone", Worker: "off"},
	}
	got := NotJoinedByWorker(ps, func(w string) bool { return w != "off" })
	if len(got) != 2 || got[0].Worker != "a" || got[1].Worker != "b" {
		t.Fatalf("got %+v", got)
	}
	line := got[0].Describe(now)
	for _, want := range []string{
		"a: 2 running VMs (linux-a-0, linux-a-1) with no ready Nomad node for 39h",
		"grove too old to report its version",
		"last Nomad error: dial tcp 1.2.3.4:4647: i/o timeout",
		"Fix, on that Mac as its worker user: brew upgrade gm2211/grove/grove && grove install --role worker",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("missing %q in %q", want, line)
		}
	}
	unk := got[1].Describe(now)
	if !strings.Contains(unk, "grove version unknown here") || strings.Contains(unk, "too old") || !strings.Contains(unk, "1 running VM (") {
		t.Errorf("unknown: %q", unk)
	}
	cur := NotJoinedWorker{Worker: "c", VMs: []string{"v"}, Grove: "0.1.90", VersionKnown: true, Fix: NotJoinedFix("0.1.90")}
	if l := cur.Describe(now); !strings.Contains(l, "runs grove 0.1.90") || !strings.HasSuffix(l, "grove doctor --fix") {
		t.Errorf("current: %q", l)
	}
}
