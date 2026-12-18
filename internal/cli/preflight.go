package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/spf13/cobra"

	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/install"
)

// preflightCmd is what an older grove runs on a downloaded newer one before switching to it
// (install.Preflight), so its name and its exit status are a contract between versions. Whatever
// would stop this version from starting on a machine belongs here. It only reads.
var preflightCmd = &cobra.Command{
	Use:    "preflight",
	Short:  "Check that this grove can run with this machine's settings, changing nothing",
	Hidden: true,
	Args:   cobra.NoArgs,
	RunE: func(*cobra.Command, []string) error {
		cfg, _, err := config.Load()
		if err != nil {
			return fmt.Errorf("load config: %w", err)
		}
		return preflight(cfg)
	},
}

// mayGoBackCmd is what the control plane's guard (install/serverguard.sh) asks the version it is
// about to leave; like preflight, a contract between versions.
var mayGoBackCmd = &cobra.Command{
	Use:    "may-go-back-to <version>",
	Short:  "Exit 3 when that version is older than the oldest this grove allows going back to",
	Hidden: true,
	Args:   cobra.ExactArgs(1),
	Run: func(_ *cobra.Command, args []string) {
		if install.BelowOldestSafe(args[0]) {
			os.Exit(3)
		}
	},
}

func init() { Root.AddCommand(preflightCmd, mayGoBackCmd) }

func preflight(cfg *config.Config) error {
	if cfg.Fleet == "" {
		return nil
	}
	// A machine whose config names a fleet file it doesn't have is not the one that serves it.
	if _, err := fleet.Load(cfg.Fleet); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("invalid fleet: %w", err)
	}
	return nil
}
