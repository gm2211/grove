package install

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/sshprobe"
)

func fleetWithSSH(t *testing.T, body string) *fleetView {
	t.Helper()
	var v fleetView
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatal(err)
	}
	return &v
}

func TestWorkersSSHResult(t *testing.T) {
	t.Run("no result in memory is not checked yet, and fine", func(t *testing.T) {
		r := workersSSHResult(fleetWithSSH(t, `{"workers":[{"name":"mac-1","online":true},{"name":"mac-2","online":true}]}`))
		if !r.OK || r.Warn || !strings.Contains(r.Detail, "not checked yet for mac-1, mac-2") {
			t.Fatalf("%+v", r)
		}
	})
	t.Run("offline workers are left out", func(t *testing.T) {
		r := workersSSHResult(fleetWithSSH(t, `{"workers":[{"name":"mac-1","online":false,"ssh":{"status":"policy"}}]}`))
		if !r.OK || !strings.Contains(r.Detail, "no online worker") {
			t.Fatalf("%+v", r)
		}
	})
	t.Run("ok, self and approval", func(t *testing.T) {
		r := workersSSHResult(fleetWithSSH(t, `{"workers":[{"name":"a","online":true,"ssh":{"status":"ok"}},{"name":"b","online":true,"ssh":{"status":"self"}},{"name":"c","online":true,"ssh":{"status":"check"}}]}`))
		if !r.OK || !r.Warn || !strings.Contains(r.Detail, "works to a, b") || !strings.Contains(r.Detail, "after a person approves it to c") {
			t.Fatalf("%+v", r)
		}
	})
	t.Run("a worker it can't reach fails the row with that worker's fix", func(t *testing.T) {
		fix := sshprobe.FixFor(sshprobe.Result{Status: sshprobe.StatusPolicy, Account: "argos"})
		body, _ := json.Marshal(map[string]any{"workers": []any{
			map[string]any{"name": "a", "online": true, "ssh": map[string]any{"status": "ok"}},
			map[string]any{"name": "b", "online": true, "ssh": map[string]any{"status": "policy", "account": "argos", "fix": fix}},
		}})
		r := workersSSHResult(fleetWithSSH(t, string(body)))
		if r.OK || !r.Person || !strings.Contains(r.Detail, "b (policy)") || strings.Contains(r.Detail, "a (") || r.Remediation != "b: "+fix {
			t.Fatalf("%+v", r)
		}
	})
	t.Run("could not be tested is a warning, not a failure", func(t *testing.T) {
		r := workersSSHResult(fleetWithSSH(t, `{"workers":[{"name":"a","online":true,"ssh":{"status":"unavailable"}}]}`))
		if !r.OK || !r.Warn || !strings.Contains(r.Detail, "could not be tested to a") {
			t.Fatalf("%+v", r)
		}
	})
}
