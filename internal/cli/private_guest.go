package cli

import (
	"os"

	"github.com/spf13/cobra"

	"github.com/gm2211/grove/internal/privatejob"
)

// privateGuestCmd is the guest helper a private job runs in its offline macOS VM
// (privatejob.Guest). Hidden: only grove's sealed runner starts it, from the job's bundle. It
// prints only sealed frames; its exit code is its whole report.
var privateGuestCmd = &cobra.Command{
	Use:    "private-guest",
	Short:  "Run a private job's model in its offline VM (started by grove, not by hand)",
	Hidden: true,
	Args:   cobra.NoArgs,
	// Errors would be printed, and nothing but frames may be.
	SilenceErrors: true,
	SilenceUsage:  true,
}

func init() {
	var g privatejob.Guest
	privateGuestCmd.Flags().StringVar(&g.RunDir, "run-dir", "", "the job's run directory on its RAM disk")
	privateGuestCmd.Flags().StringVar(&g.Ticket, "ticket", "", "the job's ticket")
	privateGuestCmd.Flags().StringVar(&g.ModelDir, "model-dir", "", "the model's directory on the read-only share")
	privateGuestCmd.Flags().StringVar(&g.Server, "server", "", "the model server program on the share")
	privateGuestCmd.RunE = func(cmd *cobra.Command, _ []string) error {
		g.Stdout = os.Stdout
		if code := g.Run(cmd.Context()); code != 0 {
			return &ExitError{Code: code}
		}
		return nil
	}
	Root.AddCommand(privateGuestCmd)
}
