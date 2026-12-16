package apiclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/joboutput"
)

func TestJobOutputRefusedWithoutRequest(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++; w.Write([]byte("synthetic-output")) }))
	defer srv.Close()
	c := New(srv.URL, "")
	for _, follow := range []bool{false, true} {
		body, err := c.JobLogs(context.Background(), "job", follow)
		if body != nil || !errors.Is(err, joboutput.ErrDisabled) {
			t.Fatal("plain logs not refused")
		}
		body, status, err := c.JobLogsNDJSON(context.Background(), "job", follow, 12)
		if body != nil || status != "" || !errors.Is(err, joboutput.ErrDisabled) {
			t.Fatal("NDJSON logs not refused")
		}
	}
	if calls != 0 {
		t.Fatalf("output requests = %d", calls)
	}
}

func TestJobStatusStripsLegacyOutput(t *testing.T) {
	marker := "synthetic-output"
	job := dispatch.Job{ID: "job", Status: dispatch.StatusFailed, PendingReason: marker, Meta: map[string]string{"legacy": marker},
		FailureReason: &marker, Signal: &marker,
		Artifacts: []dispatch.Artifact{{Path: marker, URL: marker}},
		Attempts:  []dispatch.Attempt{{Outcome: marker, Reason: marker}},
		Evictions: []dispatch.Eviction{{Reason: marker}},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/jobs" {
			json.NewEncoder(w).Encode([]dispatch.Job{job})
		} else {
			json.NewEncoder(w).Encode(job)
		}
	}))
	defer srv.Close()
	c := New(srv.URL, "")
	got, err := c.GetJob(context.Background(), "job")
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := c.ListJobs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range append(jobs, *got) {
		data, _ := json.Marshal(record)
		if strings.Contains(string(data), marker) || record.Status != dispatch.StatusFailed {
			t.Fatal("legacy status exposed output or lost status")
		}
	}
}

func TestJobErrorsDoNotExposeLegacyResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500); w.Write([]byte("synthetic-output")) }))
	defer srv.Close()
	_, err := New(srv.URL, "").GetJob(context.Background(), "job")
	if err == nil || strings.Contains(err.Error(), "synthetic-output") {
		t.Fatal("legacy error leaked output")
	}
}

func TestMalformedJobStatusDoesNotExposeValues(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"exitCode":123456789012345678901234567890}`))
	}))
	defer srv.Close()
	_, err := New(srv.URL, "").GetJob(context.Background(), "job")
	if err == nil || strings.Contains(err.Error(), "123456") {
		t.Fatal("decoder error exposed response bytes")
	}
}
