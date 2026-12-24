package cli

import (
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/fleet"
)

func TestPrintPlan_ShowsVMsWaitingForTheirJobs(t *testing.T) {
	var out strings.Builder
	printPlan(&out, fleet.Plan{
		Waiting: []fleet.PlannedWait{{Name: "linux-mac1-0", Pool: "linux", Worker: "mac1", Reason: "spec changed: image"}},
		Resume:  []fleet.PlannedResume{{Name: "linux-mac2-0", NodeID: "n2"}},
	})
	got := out.String()
	for _, want := range []string{"~ wait   linux-mac1-0", "running a job", "~ resume linux-mac2-0"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "up to date") {
		t.Errorf("a plan with a waiting VM is not up to date:\n%s", got)
	}
}
