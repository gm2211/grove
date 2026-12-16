package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/conformance"
	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/joboutput"
)

// Compare the observable HTTP responses, including legacy records, rather than
// asking a policy helper a second time. Keep the public request and status fixed.
func TestSpec_JobOutput(t *testing.T) {
	oracle := conformance.LeanBinary(t)
	var queries, results []string
	type route struct{ channel, path string }
	for _, r := range []route{
		{"log", "/api/v1/jobs/a/logs"},
		{"log", "/api/v1/jobs/a/logs?follow=true&format=ndjson"},
		{"artifact", "/api/v1/jobs/a/artifacts/result.bin"},
		{"diagnostic", "/api/v1/jobs/a"},
		{"diagnostic", "/api/v1/jobs"},
	} {
		var baseline string
		for i, payload := range []string{"", "example-a", "example-b", "derived%2Fvalue", strings.Repeat("untrusted", 512)} {
			ds := &fakeDispatch{jobs: map[string]*dispatch.Job{"a": {
				ID: "a", Status: dispatch.StatusSuccess, Artifacts: []dispatch.Artifact{{Path: payload, URL: payload}},
				Signal: &payload, PendingReason: payload, Meta: map[string]string{"output": payload},
				FailureReason: &payload, Attempts: []dispatch.Attempt{{Reason: payload, Outcome: dispatch.AttemptExited}},
				Fallback: &dispatch.Fallback{Reason: payload}, Evictions: []dispatch.Eviction{{Reason: payload}},
			}}}
			server := newTestServer(nil, nil, ds, Options{InsecureNoAuth: true})
			w := httptest.NewRecorder()
			server.ServeHTTP(w, httptest.NewRequest(http.MethodGet, r.path, nil))
			body := w.Body.String()
			if i == 0 {
				baseline = body
			}
			refused := w.Code == http.StatusForbidden && strings.TrimSpace(body) == joboutput.ErrDisabled.Error()
			if r.channel == "diagnostic" {
				refused = w.Code == http.StatusOK && body == baseline && strings.Contains(body, "success")
			}
			if !refused {
				t.Fatalf("%s leaked output or lost its public status (variant %d, HTTP %d)", r.path, i, w.Code)
			}
			queries = append(queries, strings.Join([]string{"output", r.channel, payload}, "\t"))
			results = append(results, "refused")
		}
	}
	oracle.Compare(t, queries, results)
}
