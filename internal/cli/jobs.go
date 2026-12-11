package cli

import (
	"encoding/json"
	"fmt"
	"github.com/gm2211/grove/internal/tui"
	"time"

	"github.com/spf13/cobra"
)

func init() {
	jobsCmd := &cobra.Command{
		Use:   "jobs",
		Short: "List and manage grove jobs.",
	}

	lsCmd := &cobra.Command{
		Use:   "ls",
		Short: "List jobs.",
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := newAPIClient()
			if err != nil {
				return err
			}
			jobs, err := client.ListJobs(cmd.Context())
			if err != nil {
				return err
			}
			var rows [][]string
			for _, j := range jobs {
				rows = append(rows, []string{j.ID, string(j.Request.Kind), j.Request.Pool, string(j.Status), j.SubmittedAt.Format(time.RFC3339)})
			}
			return tui.For(cmd.OutOrStdout()).Table([]string{"ID", "KIND", "POOL", "STATUS", "SUBMITTED"}, rows, tui.TableOpts{StatusCols: []int{3}})
		},
	}

	getCmd := &cobra.Command{
		Use:   "get <id>",
		Short: "Show a job's full status as JSON.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := newAPIClient()
			if err != nil {
				return err
			}
			job, err := client.GetJob(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			data, err := json.MarshalIndent(job, "", "  ")
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), string(data))
			return nil
		},
	}

	cancelCmd := &cobra.Command{
		Use:   "cancel <id>",
		Short: "Cancel a running or pending job.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := newAPIClient()
			if err != nil {
				return err
			}
			if err := client.CancelJob(cmd.Context(), args[0]); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "canceled:", args[0])
			return nil
		},
	}

	jobsCmd.AddCommand(lsCmd, getCmd, cancelCmd)
	Root.AddCommand(jobsCmd)
}
