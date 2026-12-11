package cli

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"
)

var workerUpdateAll bool

var workerUpdateCmd = &cobra.Command{
	Use:   "update [<worker>...] | --all",
	Short: "Update grove on workers from the control plane, with no SSH",
	Long: `Asks each named worker (or, with --all, every worker and the control plane itself) to update
grove now. The worker's credential broker picks the request up on its next poll (every 30 seconds),
looks up the latest release on GitHub itself, and installs it only when it is newer and its
checksum and build provenance verify, exactly as its hourly self-update does. It waits until no
job is running on that Mac, then restarts onto the new grove. The control plane never chooses the
version or sends code: the most a request does is make a worker update sooner.

` + "`grove worker ls`" + ` shows each worker's grove version and how its update is doing. A worker whose
grove came from Homebrew, which its user can't upgrade, installs its own verified copy in
~/.local/bin instead and switches its worker to it; from then on it keeps itself current.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if workerUpdateAll == (len(args) > 0) {
			return errors.New("name the workers to update, or pass --all")
		}
		api, err := newAPIClient()
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		if workerUpdateAll {
			resp, err := api.UpdateFleet(cmd.Context())
			if err != nil {
				return err
			}
			for _, w := range resp.Workers {
				fmt.Fprintf(out, "%s: %s\n", w.Worker, w.Note)
			}
			if resp.ControlPlane {
				fmt.Fprintln(out, "control plane: updates once no job is pending or running, then restarts")
			}
			fmt.Fprintln(out, "\nWatch it with `grove worker ls`.")
			return nil
		}
		var errs []error
		for _, name := range args {
			resp, err := api.UpdateWorker(cmd.Context(), name)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", name, err))
				continue
			}
			fmt.Fprintf(out, "%s: %s\n", name, resp.Note)
		}
		return errors.Join(errs...)
	},
}

func init() {
	workerUpdateCmd.Flags().BoolVar(&workerUpdateAll, "all", false, "every worker, and the control plane itself")
	workerCmd.AddCommand(workerUpdateCmd)
}
