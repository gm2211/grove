package cli

import (
	"errors"
	"sort"

	"github.com/spf13/cobra"

	"github.com/gm2211/grove/internal/server"
	"github.com/gm2211/grove/internal/tui"
)

var workerTailscaleAll bool

var workerTailscaleCmd = &cobra.Command{
	Use:   "update-tailscale [<worker>...] | --all",
	Short: "Update Tailscale on workers' Macs from the control plane, with no SSH",
	Long: `Asks each named worker's Mac (or, with --all, every worker's and the control plane's) to update
Tailscale now. The worker's broker picks the request up on its next poll, waits until no job runs
there, and hands it to the Mac's root helper, which finds the latest release itself:

  standalone app   Tailscale's own pkg from pkgs.tailscale.com, installed only when Apple's pkgutil
                   says Tailscale Inc. signed it and Apple notarized it (what the app's own updater
                   and the tailscale-app cask install)
  Homebrew         brew upgrade tailscale as the Homebrew prefix's owner, then a restart of its
                   tailscaled; back to the old version if the new one doesn't start
  App Store        not possible: only the App Store updates it

The control plane never chooses the version or sends code. tailscaled restarts, so the Mac drops
off the tailnet for a moment and comes back by itself; the update runs on the Mac, so that strands
nothing. A Mac whose root helper is older than this feature needs ` + "`grove doctor --fix`" + ` once.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if workerTailscaleAll == (len(args) > 0) {
			return errors.New("name the workers whose Tailscale to update, or pass --all")
		}
		api, err := newAPIClient()
		if err != nil {
			return err
		}
		ctx := cmd.Context()
		var rows []server.TailscaleUpdateResponse
		cpNote := ""
		failed := false
		if workerTailscaleAll {
			resp, err := api.UpdateFleetTailscale(ctx)
			if err != nil {
				return err
			}
			rows = resp.Workers
			switch {
			case resp.ControlPlane:
				cpNote = "asked"
			default:
				cpNote = resp.ControlPlaneNote
			}
		} else {
			for _, name := range args {
				one, err := api.UpdateWorkerTailscale(ctx, name)
				if err != nil {
					rows = append(rows, server.TailscaleUpdateResponse{Worker: name, Note: err.Error()})
					failed = true
					continue
				}
				rows = append(rows, *one)
			}
		}
		sort.Slice(rows, func(i, j int) bool { return rows[i].Worker < rows[j].Worker })
		p := tui.For(cmd.OutOrStdout())
		table := make([][]string, 0, len(rows)+1)
		for _, r := range rows {
			table = append(table, []string{r.Worker, orQ(r.Version), orQ(r.Latest), r.Note})
		}
		if cpNote != "" {
			table = append(table, []string{"control plane", "", "", cpNote})
		}
		_ = p.Table([]string{"MAC", "NOW", "LATEST", "NEXT"}, table, tui.TableOpts{StatusCols: []int{3}})
		p.Println("\n" + p.Muted("Progress:") + " " + codeSpans(p, "`grove fleet` or the Map."))
		if failed {
			return errors.New("some workers were not asked")
		}
		return nil
	},
}

func orQ(s string) string {
	if s == "" {
		return "?"
	}
	return s
}

func init() {
	workerTailscaleCmd.Flags().BoolVar(&workerTailscaleAll, "all", false, "every worker, and the control plane")
	workerCmd.AddCommand(workerTailscaleCmd)
}
