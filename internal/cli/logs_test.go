package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/apiclient"
	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/joboutput"
	"github.com/spf13/cobra"
)

func TestFollowJobStatusWithoutOutput(t *testing.T) {
	for _, tc := range []struct {
		status dispatch.Status
		code   int
	}{{dispatch.StatusSuccess, 0}, {dispatch.StatusFailed, 127}, {dispatch.StatusCanceled, 1}} {
		t.Run(string(tc.status), func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.URL.Path != "/api/v1/jobs/job-1" {
					t.Error("requested output instead of status")
					w.WriteHeader(500)
					return
				}
				status := dispatch.StatusRunning
				if calls > 1 {
					status = tc.status
				}
				json.NewEncoder(w).Encode(dispatch.Job{ID: "job-1", Status: status, ExitCode: &tc.code, PendingReason: "synthetic-output"})
			}))
			defer srv.Close()
			cmd := &cobra.Command{}
			var stdout, stderr strings.Builder
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			cmd.SetContext(context.Background())
			err := followJob(cmd, apiclient.New(srv.URL, ""), "job-1")
			if tc.code == 0 && err != nil {
				t.Fatal(err)
			}
			if tc.code != 0 {
				var ex *ExitError
				if !errors.As(err, &ex) || ex.Code != tc.code {
					t.Fatalf("exit = %v", err)
				}
			}
			if calls != 2 || stdout.Len() != 0 || strings.Contains(stderr.String(), "synthetic-output") {
				t.Fatal("unsafe follow behavior")
			}
		})
	}
}

func TestFollowJobCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(dispatch.Job{Status: dispatch.StatusRunning})
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	if err := followJob(cmd, apiclient.New(srv.URL, ""), "job"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v", err)
	}
}

func TestLogsCommandRefusesBeforeConfiguration(t *testing.T) {
	cmd, _, err := Root.Find([]string{"logs"})
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.RunE(cmd, []string{"job"}); !errors.Is(err, joboutput.ErrDisabled) {
		t.Fatalf("error = %v", err)
	}
	if !cmd.Hidden {
		t.Fatal("disabled logs command advertised")
	}
}
