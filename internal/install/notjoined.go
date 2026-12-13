package install

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gm2211/grove/internal/fleet"
)

// notJoinedName is the non-secret file the worker's broker writes after every successful sync:
// this Mac's own VMs the control plane saw run for fleet.NotJoinedAfter with no ready Nomad node
// (names, times and Nomad's error text, never a credential). `grove doctor` reads it, because a
// worker's credential can't read /fleet.
const notJoinedName = "not-joined.json"

// notJoinedStale is how old the control plane's last report may be before doctor says so.
const notJoinedStale = 10 * time.Minute

// NotJoinedPath is where the broker writes its report, beside the registry-source marker.
func NotJoinedPath(opts Options) string {
	return filepath.Join(opts.ConfigDir(), notJoinedName)
}

// NotJoinedReport is not-joined.json.
type NotJoinedReport struct {
	At       time.Time       `json:"at"`
	Problems []fleet.Problem `json:"problems"`
}

// WriteNotJoinedReport writes the report to path atomically (temp file, rename; mode 0644). An
// empty problems list is written too, so a recovered Mac's earlier report is cleared.
func WriteNotJoinedReport(path string, problems []fleet.Problem, now time.Time) error {
	if problems == nil {
		problems = []fleet.Problem{}
	}
	data, err := json.Marshal(NotJoinedReport{At: now.UTC(), Problems: problems})
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, notJoinedName+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// checkWorkerVMsJoined says whether this Mac's own VMs have joined Nomad, from the report the
// control plane last handed its broker (path).
func checkWorkerVMsJoined(path string, now time.Time) CheckResult {
	const name = "vms-joined"
	data, err := os.ReadFile(path)
	if err != nil {
		return CheckResult{Name: name, OK: true, Detail: "skipped: no report from the control plane yet"}
	}
	var rep NotJoinedReport
	if err := json.Unmarshal(data, &rep); err != nil || rep.At.IsZero() {
		return CheckResult{Name: name, OK: true, Warn: true, Detail: "skipped: the control plane's report is unreadable"}
	}
	if age := now.Sub(rep.At); age > notJoinedStale {
		return CheckResult{Name: name, OK: true, Warn: true,
			Detail: fmt.Sprintf("the control plane's last report is %s old", age.Round(time.Minute))}
	}
	stuck := fleet.NotJoinedByWorker(rep.Problems, nil)
	if len(stuck) == 0 {
		return CheckResult{Name: name, OK: true, Detail: "this Mac's VMs have joined Nomad"}
	}
	var lines []string
	for _, w := range stuck {
		lines = append(lines, w.Describe(now))
	}
	return CheckResult{Name: name, OK: false, Person: true, Detail: strings.Join(lines, "; "),
		Remediation: "run `grove doctor --fix` on this Mac (it re-runs the worker install, which sets up the broker's Nomad relay); " +
			"if that doesn't clear it within a few minutes, share this line with whoever runs the control plane"}
}
