package server

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/dispatch"
)

type statusRollout struct {
	fakeRollout
	status RolloutStatus
}

func (f *statusRollout) Status() RolloutStatus { return f.status }

func getRollout(t *testing.T, srv *Server, token string) (int, RolloutStatus, string) {
	t.Helper()
	rec := do(t, srv, http.MethodGet, "/api/v1/fleet/rollout", "", token)
	var st RolloutStatus
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
			t.Fatal(err)
		}
	}
	return rec.Code, st, rec.Body.String()
}

// GET /fleet/rollout says where the latest release is, for anyone who may read the fleet, and
// puts the control plane last.
func TestFleetRollout(t *testing.T) {
	access, err := NewAccessStore(filepath.Join(t.TempDir(), "devices.json"))
	if err != nil {
		t.Fatal(err)
	}
	reader, _, err := access.Issue("laptop", []string{ScopeRead})
	if err != nil {
		t.Fatal(err)
	}
	order := &statusRollout{status: RolloutStatus{Target: "0.2.0", Waiting: "a is being checked",
		Machines: []RolloutMachine{{Name: "a", Version: "0.2.0", State: RolloutChecking}, {Name: "b", Version: "0.1.0", State: RolloutQueued}}}}
	srv := newTestServer(&fakeOrchard{}, nil, &fakeDispatch{jobs: map[string]*dispatch.Job{}},
		Options{Token: "operator", AccessStore: access, Rollout: order, Version: "0.1.0"})

	code, st, body := getRollout(t, srv, reader)
	if code != http.StatusOK {
		t.Fatalf("a reader: %d %s", code, body)
	}
	if !st.Ordered || st.Target != "0.2.0" || len(st.Machines) != 2 || st.ControlPlane.State != RolloutQueued || st.ControlPlane.Version != "0.1.0" {
		t.Fatalf("status = %s", body)
	}
	if strings.Contains(body, "operator") {
		t.Fatalf("the answer carries a credential: %s", body)
	}
	order.status.Done = true
	if _, st, _ := getRollout(t, srv, reader); st.ControlPlane.State != RolloutUpdating {
		t.Fatalf("control plane after the workers: %+v", st.ControlPlane)
	}
	order.status.Target = "v0.1.0"
	if _, st, _ := getRollout(t, srv, reader); st.ControlPlane.State != RolloutCurrent {
		t.Fatalf("control plane on the target: %+v", st.ControlPlane)
	}
	if code, _, _ := getRollout(t, srv, ""); code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", code)
	}

	// A control plane that runs no test jobs orders nothing: every machine moves by itself.
	plain := newTestServer(&fakeOrchard{}, nil, &fakeDispatch{jobs: map[string]*dispatch.Job{}}, Options{Token: "operator"})
	if _, st, body := getRollout(t, plain, "operator"); st.Ordered || st.Machines == nil {
		t.Fatalf("no rollout: %s", body)
	}
}
