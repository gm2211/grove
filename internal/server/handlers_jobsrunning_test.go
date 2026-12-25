package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"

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

// slowList holds one List until released.
type slowList struct {
	*fakeDispatch
	entered, release chan struct{}
}

func (s *slowList) List(ctx context.Context) ([]*dispatch.Job, error) {
	if s.entered != nil {
		close(s.entered)
		s.entered = nil
		<-s.release
	}
	return s.fakeDispatch.List(ctx)
}

// Brokers poll at once: one that arrives while another is reading the jobs gets the previous look,
// unless that one is too old to trust.
func TestJobsRunningWhileAnotherPollIsReading(t *testing.T) {
	ds := &slowList{fakeDispatch: &fakeDispatch{jobs: map[string]*dispatch.Job{"j": {ID: "j", Status: dispatch.StatusRunning,
		AllocID: "a", Placement: &dispatch.Placement{WorkerID: "mac-1"}}}}}
	srv := newTestServer(nil, nil, ds.fakeDispatch, Options{Token: "operator"})
	srv.dispatch = ds
	ctx := context.Background()
	busy := func(b *bool) bool { return b != nil && *b }
	if !busy(srv.jobsRunningOn(ctx, "mac-1")) {
		t.Fatal("first poll: not busy")
	}
	age := func(d time.Duration) {
		srv.jobsRunning.data.Lock()
		defer srv.jobsRunning.data.Unlock()
		srv.jobsRunning.at = time.Now().Add(-d)
	}
	for _, previous := range []time.Duration{2 * jobsRunningTTL, 2 * jobsRunningStale} {
		age(previous)
		entered, release := make(chan struct{}), make(chan struct{})
		ds.entered, ds.release = entered, release
		first := make(chan *bool)
		go func() { first <- srv.jobsRunningOn(ctx, "mac-1") }()
		<-entered
		second := srv.jobsRunningOn(ctx, "mac-1")
		close(release)
		if !busy(<-first) {
			t.Errorf("previous look %s old: the reading poll: not busy", previous)
		}
		if previous < jobsRunningStale && !busy(second) {
			t.Errorf("previous look %s old: the other poll: %v, want busy", previous, second)
		}
		if previous > jobsRunningStale && second != nil {
			t.Errorf("previous look %s old: the other poll: %v, want unknown", previous, *second)
		}
	}
}
