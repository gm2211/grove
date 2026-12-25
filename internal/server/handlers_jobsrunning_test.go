package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/gm2211/grove/internal/dispatch"
)

// A broker restarts nothing on its own while a job runs on its Mac, so the answer to its poll says
// whether one does, including a job still pulling its image.
func TestBrokerEntries_SayWhetherAJobRunsOnTheWorker(t *testing.T) {
	on := func(worker string, status dispatch.Status) *dispatch.Job {
		return &dispatch.Job{ID: "j", Status: status, AllocID: "a", Placement: &dispatch.Placement{WorkerID: worker}}
	}
	yes, no := true, false
	for name, tc := range map[string]struct {
		job     *dispatch.Job
		listErr error
		want    *bool
	}{
		"no job":               {want: &no},
		"running here":         {job: on("mac-1", dispatch.StatusRunning), want: &yes},
		"being set up here":    {job: on("mac-1", dispatch.StatusPending), want: &yes},
		"running elsewhere":    {job: on("mac-2", dispatch.StatusRunning), want: &no},
		"ended here":           {job: on("mac-1", dispatch.StatusSuccess), want: &no},
		"not placed yet":       {job: &dispatch.Job{ID: "j", Status: dispatch.StatusPending}, want: &no},
		"placed, Mac unknown":  {job: on("", dispatch.StatusRunning)},
		"jobs can't be listed": {listErr: errors.New("nomad is away")},
	} {
		t.Run(name, func(t *testing.T) {
			access, err := NewAccessStore(filepath.Join(t.TempDir(), "devices.json"))
			if err != nil {
				t.Fatal(err)
			}
			ds := &fakeDispatch{jobs: map[string]*dispatch.Job{}, listErr: tc.listErr}
			if tc.job != nil {
				ds.jobs["j"] = tc.job
			}
			srv := newTestServer(nil, nil, ds, Options{Token: "operator", AccessStore: access})
			token, _, err := access.IssueJoinedBound("mac-1", []string{ScopeBroker}, Binding{IP: "127.0.0.1"})
			if err != nil {
				t.Fatal(err)
			}
			rec := peerRequest(srv, http.MethodGet, "/api/v1/broker/entries", "", "127.0.0.1:1", token)
			var resp BrokerEntriesResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("%d %s: %v", rec.Code, rec.Body, err)
			}
			got := resp.JobsRunning
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Errorf("jobsRunning in %s", rec.Body)
			}
		})
	}
}
