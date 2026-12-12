package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/gm2211/grove/internal/server"
	"github.com/gm2211/grove/internal/tui"
)

var cutoffCmd = &cobra.Command{
	Use:     "cutoff",
	Aliases: []string{"kill-switch"},
	Short:   "Emergency: cut every node off from the control plane (each must be re-enrolled on the machine).",
	Long: `Pull grove's emergency kill switch. The control plane, in one go:

  - records the cutoff, so the fleet reconciler stops seeing every worker: no VM is placed on one
    and none of its VMs is enrolled into Nomad, even if its Orchard worker reconnects;
  - drops every pending or approved join request and every waiting keychain password;
  - revokes every node's grove credentials (each worker's broker and client credentials, every
    client Mac's join credential) and ends their requests in flight;
  - cancels every pending and running job, so no broker is handed a job's tokens again;
  - revokes every VM's Nomad token and drains every VM's Nomad node;
  - pauses every Orchard worker and deletes every VM.

Your operator token, and credentials you issued that are no node's (an orchestrator's, Argos's
emergency:cutoff one), keep working, so you can watch and let machines back in.

There is no undo from here, deliberately. A machine comes back only from the machine itself:
run ` + "`grove setup`" + ` on it (` + "`grove install --role worker`" + ` on the control plane's own Mac)
and approve its join (` + "`grove join approve CODE`" + ` or the panel). Approval re-admits that worker
and resumes it.

` + "`grove cutoff status`" + ` shows which machines are still cut off. Needs the operator, or a
credential with the emergency:cutoff scope (` + "`grove access issue argos --scope emergency:cutoff`" + `).`,
	Args: cobra.NoArgs,
	RunE: runCutoff,
}

var cutoffStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show the emergency cutoff and which machines are still cut off.",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		client, err := newAPIClient()
		if err != nil {
			return err
		}
		st, err := client.Cutoff(cmd.Context())
		if err != nil {
			return err
		}
		printCutoffStatus(cmd.OutOrStdout(), st)
		return nil
	},
}

var (
	cutoffYes    bool
	cutoffReason string
)

func init() {
	cutoffCmd.Flags().BoolVar(&cutoffYes, "yes", false, "don't ask; pull the kill switch now")
	cutoffCmd.Flags().StringVar(&cutoffReason, "reason", "", "a note kept with the cutoff (why)")
	cutoffCmd.AddCommand(cutoffStatusCmd)
	Root.AddCommand(cutoffCmd)
}

func runCutoff(cmd *cobra.Command, _ []string) error {
	client, err := newAPIClient()
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if !cutoffYes {
		pr := tui.Prompts(cmd.InOrStdin(), out)
		fmt.Fprintln(out, "This cuts EVERY node off from grove: credentials revoked, jobs cancelled, VMs deleted.")
		fmt.Fprintln(out, "Each machine then has to be enrolled again on the machine itself (`grove setup`).")
		typed, err := pr.Input(fmt.Sprintf("Type %s to continue", server.CutoffConfirmation), "")
		if err != nil {
			if errors.Is(err, tui.ErrAborted) || errors.Is(err, io.EOF) {
				return errors.New("not cut off (no confirmation; pass --yes to skip it)")
			}
			return err
		}
		if strings.TrimSpace(typed) != server.CutoffConfirmation {
			return errors.New("not cut off: the confirmation didn't match")
		}
	}
	report, err := client.EngageCutoff(cmd.Context(), cutoffReason)
	if err != nil {
		return fmt.Errorf("cutoff: %w", err)
	}
	fmt.Fprintf(out, "Emergency cutoff engaged at %s.\n", report.Cutoff.EngagedAt.Local().Format(time.DateTime))
	fmt.Fprintf(out, "  credentials revoked:   %d\n", len(report.RevokedCredentials))
	fmt.Fprintf(out, "  requests ended:        %d\n", report.SeveredRequests)
	fmt.Fprintf(out, "  join requests dropped: %d\n", report.DroppedJoins)
	fmt.Fprintf(out, "  jobs cancelled:        %d\n", len(report.CanceledJobs))
	fmt.Fprintf(out, "  Nomad tokens revoked:  %d\n", report.RevokedNodeTokens)
	fmt.Fprintf(out, "  Nomad nodes drained:   %d\n", len(report.DrainedNodes))
	fmt.Fprintf(out, "  workers paused:        %d\n", len(report.PausedWorkers))
	fmt.Fprintf(out, "  VMs deleted:           %d\n", len(report.DeletedVMs))
	for _, e := range report.Errors {
		fmt.Fprintf(out, "  ! %s\n", e)
	}
	for _, r := range report.Remaining {
		fmt.Fprintf(out, "  note: %s\n", r)
	}
	fmt.Fprintln(out)
	printCutoffStatus(out, &server.CutoffStatus{State: report.Cutoff, Engaged: report.Cutoff.Engaged()})
	if len(report.Errors) > 0 {
		fmt.Fprintln(os.Stderr, "Some steps failed; run `grove cutoff --yes` again to retry them (it is safe to repeat).")
		return &ExitError{Code: 1}
	}
	return nil
}

func printCutoffStatus(out io.Writer, st *server.CutoffStatus) {
	if st.EngagedAt.IsZero() {
		fmt.Fprintln(out, "No emergency cutoff has been engaged.")
		return
	}
	state := "over (every machine was enrolled again)"
	if st.Engaged {
		state = "IN FORCE"
	}
	fmt.Fprintf(out, "Emergency cutoff %s: engaged %s by %s", state, st.EngagedAt.Local().Format(time.DateTime), st.By)
	if st.Reason != "" {
		fmt.Fprintf(out, " (%s)", st.Reason)
	}
	fmt.Fprintln(out)
	for _, w := range st.Workers {
		if w.RestoredAt != nil {
			fmt.Fprintf(out, "  %-24s back since %s\n", w.Name, w.RestoredAt.Local().Format(time.DateTime))
		} else {
			fmt.Fprintf(out, "  %-24s cut off: run `grove setup` on it, then approve its join\n", w.Name)
		}
	}
}
