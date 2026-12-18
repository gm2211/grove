package cli

import (
	"errors"
	"fmt"
	"io/fs"

	"github.com/spf13/cobra"

	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/fleet"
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

func init() { Root.AddCommand(preflightCmd) }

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
