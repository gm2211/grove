package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/gm2211/grove/internal/tui"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gm2211/grove/internal/server"
	"github.com/spf13/cobra"
)

func init() {
	Root.AddCommand(workerCmd)
	workerCmd.AddCommand(workerLsCmd)
	workerCmd.AddCommand(workerPauseCmd)
	workerCmd.AddCommand(workerResumeCmd)
}

var workerCmd = &cobra.Command{
	Use:   "worker",
	Short: "Inspect and control Orchard workers.",
}

var workerLsCmd = &cobra.Command{
	Use:   "ls",
	Short: "List workers.",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, _, err := loadConfig()
		if err != nil {
			return err
		}
		p := tui.For(cmd.OutOrStdout())
		headers := []string{"NAME", "ARCH", "RUNTIME", "ONLINE", "PAUSED", "SNOOZED", "LAST SEEN", "GROVE"}
		opts := tui.TableOpts{StatusCols: []int{3, 7}}

		// The control plane's /fleet knows about snoozes; Orchard alone does not. A device with a
		// server URL goes through the API, and only falls back to Orchard (with a warning) when it
		// also has Orchard configured; otherwise the API's error is the answer.
		if cfg.Server.URL != "" {
			fl, ferr := fetchFleet(cmd.Context())
			if ferr == nil {
				return p.Table(headers, workerRows(fl.Workers, time.Now()), opts)
			}
			if cfg.Orchard.URL == "" {
				return fmt.Errorf("list workers through %s: %w", cfg.Server.URL, ferr)
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s: %v; asking Orchard directly (no snooze information)\n", cfg.Server.URL, ferr)
		}

		client, err := newOrchardClient(cfg)
		if err != nil {
			return err
		}
		workers, err := client.ListWorkers(cmd.Context())
		if err != nil {
			return err
		}
		sort.Slice(workers, func(i, j int) bool { return workers[i].Name < workers[j].Name })
		var rows [][]string
		for _, wk := range workers {
			lastSeen := "-"
			if !wk.LastSeen.IsZero() {
				lastSeen = time.Since(wk.LastSeen).Round(time.Second).String() + " ago"
			}
			rows = append(rows, []string{wk.Name, wk.Arch, string(wk.Runtime), strconv.FormatBool(!wk.Offline), strconv.FormatBool(wk.SchedulingPaused), "?", lastSeen, "?"})
		}
		return p.Table(headers, rows, opts)
	},
}

// fetchFleet reads GET /fleet with this device's server URL and token.
func fetchFleet(ctx context.Context) (*server.FleetResponse, error) {
	api, err := newAPIClient()
	if err != nil {
		return nil, err
	}
	return api.Fleet(ctx)
}

// workerRows renders /fleet's worker entries as `grove worker ls` rows.
func workerRows(workers []server.FleetEntry, now time.Time) [][]string {
	var rows [][]string
	for _, e := range workers {
		var raw struct {
			Runtime  string    `json:"runtime"`
			LastSeen time.Time `json:"lastSeen"`
		}
		if b, err := json.Marshal(e.Raw); err == nil {
			_ = json.Unmarshal(b, &raw)
		}
		lastSeen := "-"
		if !raw.LastSeen.IsZero() {
			lastSeen = now.Sub(raw.LastSeen).Round(time.Second).String() + " ago"
		}
		rows = append(rows, []string{e.Name, e.Arch, raw.Runtime, strconv.FormatBool(e.Online), strconv.FormatBool(e.Cordoned), snoozedColumn(e.SnoozedUntil), lastSeen, groveColumn(e.Grove)})
	}
	return rows
}

// groveColumn is a worker's grove version and, when there is one, what its update is doing.
func groveColumn(g *server.WorkerGrove) string {
	if g == nil || g.Version == "" {
		if g != nil && g.UpdateRequested {
			return "? (update asked)"
		}
		return "?"
	}
	out := g.Version
	var notes []string
	switch {
	case g.UpdateRequested && g.UpdateState == server.UpdateStateWaiting:
		notes = append(notes, "update waits for its jobs")
	case g.UpdateRequested:
		notes = append(notes, "update asked")
	case g.UpdateState == server.UpdateStateFailed:
		if g.UpdateError != "" {
			notes = append(notes, "update failed: "+g.UpdateError)
		} else {
			notes = append(notes, "update failed")
		}
	case g.UpdateState == server.UpdateStateRestart:
		notes = append(notes, "restarting onto the update")
	}
	if g.UpdateMode == server.UpdateModeHomebrew {
		notes = append(notes, "Homebrew")
	}
	if len(notes) > 0 {
		out += " (" + strings.Join(notes, "; ") + ")"
	}
	return out
}

func snoozedColumn(until *time.Time) string {
	if until == nil {
		return "-"
	}
	return "until " + until.Local().Format("15:04")
}

var workerPauseCmd = &cobra.Command{
	Use:   "pause <worker>",
	Short: "Pause a worker: no new work, and its VMs drain and are removed (grove worker resume brings it back).",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := pauseOrResume(cmd, args[0], true); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "paused %s\n", args[0])
		return nil
	},
}

var workerResumeCmd = &cobra.Command{
	Use:   "resume <worker>",
	Short: "Resume scheduling on a worker (a snooze is ended with `grove worker wake`).",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := pauseOrResume(cmd, args[0], false); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "resumed %s\n", args[0])
		return nil
	},
}

// pauseOrResume goes through the control plane's API when this device has a server URL and token,
// so the reason is recorded (a snooze ending later must not undo it). Otherwise it talks to
// Orchard directly and warns that the pause leaves no reason on record.
func pauseOrResume(cmd *cobra.Command, worker string, pause bool) error {
	if api, err := newAPIClient(); err == nil {
		if pause {
			return api.PauseWorker(cmd.Context(), worker)
		}
		return api.ResumeWorker(cmd.Context(), worker)
	}
	cfg, _, err := loadConfig()
	if err != nil {
		return err
	}
	client, err := newOrchardClient(cfg)
	if err != nil {
		return err
	}
	fmt.Fprintln(cmd.ErrOrStderr(), "warning: no server.url/server.token configured; talking to Orchard directly, so the control plane does not record why the worker is paused")
	if pause {
		return client.PauseWorker(cmd.Context(), worker)
	}
	return client.ResumeWorker(cmd.Context(), worker)
}
