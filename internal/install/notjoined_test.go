package install

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/fleet"
)

func TestCheckWorkerVMsJoined(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "not-joined.json")

	if r := checkWorkerVMsJoined(path, now); !r.OK || !strings.Contains(r.Detail, "no report from the control plane yet") {
		t.Fatalf("missing: %+v", r)
	}

	if err := WriteNotJoinedReport(path, nil, nil, nil, nil, nil, now.Add(-30*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if r := checkWorkerVMsJoined(path, now); !r.OK || !r.Warn || !strings.Contains(r.Detail, "30m0s old") {
		t.Fatalf("stale: %+v", r)
	}

	if err := WriteNotJoinedReport(path, nil, nil, nil, nil, nil, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if r := checkWorkerVMsJoined(path, now); !r.OK || r.Warn || !strings.Contains(r.Detail, "have joined Nomad") {
		t.Fatalf("empty: %+v", r)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("mode = %v %v", info, err)
	}

	problems := []fleet.Problem{{Kind: fleet.ProblemNotJoined, VM: "vm-a", Worker: "mac-1",
		Since: now.Add(-12 * time.Minute), Reason: "dial tcp: connection refused", Grove: "0.1.90", Fix: "grove doctor --fix"}}
	if err := WriteNotJoinedReport(path, problems, nil, nil, nil, nil, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	r := checkWorkerVMsJoined(path, now)
	if r.OK || r.Person || !strings.Contains(r.Detail, "mac-1: 1 running VM (vm-a) with no ready Nomad node for 12m") ||
		!strings.Contains(r.Detail, "connection refused") || !strings.Contains(r.Remediation, "grove doctor --fix") {
		t.Fatalf("stuck: %+v", r)
	}
	t.Log(r.Detail)
}
