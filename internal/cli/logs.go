package cli

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/gm2211/grove/internal/apiclient"
	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/joboutput"
)

func init() {
	cmd := &cobra.Command{
		Use: "logs <id>", Short: "Job output is disabled.", Hidden: true,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return joboutput.ErrDisabled },
	}
	cmd.Flags().Bool("follow", false, "unavailable: job output is disabled")
	Root.AddCommand(cmd)
}

// newAPIClient builds an apiclient.Client from the loaded grove config.
func newAPIClient() (*apiclient.Client, error) {
	cfg, _, err := config.Load()
	if err != nil {
		return nil, err
	}
	if cfg.Server.URL == "" {
		return nil, fmt.Errorf("server.url is not set in the grove config; run `grove config init` or set GROVE_CONFIG")
	}
	token, err := config.ResolveServerToken(context.Background(), cfg)
	if err != nil {
		return nil, err
	}
	return apiclient.New(cfg.Server.URL, token), nil
}

// ExitError signals that the RunE that returned it has already printed everything the user needs
// to see (e.g. followJob's one-line job-failure summary) and only wants the process to
// exit with Code — main.go special-cases this to skip its usual "grove: <err>" prefix, which would
// otherwise print a redundant (and, since Error() is empty, blank-looking) second line.
type ExitError struct{ Code int }

func (e *ExitError) Error() string { return "" }

// followJob waits for the job's terminal status without requesting output.
func followJob(cmd *cobra.Command, client *apiclient.Client, id string) error {
	ctx := cmd.Context()
	for {
		job, err := client.GetJob(ctx, id)
		if err != nil {
			return fmt.Errorf("check job status: %w", err)
		}
		if isTerminalStatus(job.Status) {
			return exitForJob(job, cmd.ErrOrStderr())
		}
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// isTerminalStatus reports whether status is one grove considers final — the job will never
// produce more log output or change status again.
func isTerminalStatus(status dispatch.Status) bool {
	switch status {
	case dispatch.StatusSuccess, dispatch.StatusFailed, dispatch.StatusCanceled, dispatch.StatusLost:
		return true
	default:
		return false
	}
}

// exitForJob returns nil for a successfully-completed job. For anything else it prints a one-line
// "job <id> failed (exit N) on <node>" summary to stderr and returns an *ExitError carrying the
// process exit code that should result: the job's own ExitCode when it has one, 124 for a job
// run.sh's own timeout wrapper killed (see Job.TimedOut), or a generic 1 for a lost/canceled job
// with neither (e.g. it never got as far as producing an exit code at all).
func exitForJob(job *dispatch.Job, stderr io.Writer) error {
	if job.Status == dispatch.StatusSuccess {
		return nil
	}
	code := 1
	switch {
	case job.ExitCode != nil:
		code = *job.ExitCode
	case job.TimedOut:
		code = 124
	}
	if code == 0 {
		code = 1
	}
	node := job.Node
	if node == "" {
		node = "unknown"
	}
	fmt.Fprintf(stderr, "job %s failed (exit %d) on %s\n", job.ID, code, node)
	return &ExitError{Code: code}
}
