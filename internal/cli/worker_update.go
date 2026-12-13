package cli

import (
	"errors"
	"fmt"
	"github.com/gm2211/grove/internal/tui"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/gm2211/grove/internal/install"
	"github.com/gm2211/grove/internal/server"
)

var workerUpdateAll bool

var workerUpdateCmd = &cobra.Command{
	Use:   "update [<worker>...] | --all",
	Short: "Update grove on workers from the control plane, with no SSH",
	Long: `Asks each named worker (or, with --all, every worker and the control plane itself) to update
grove now. The worker's credential broker picks the request up on its next poll (every 30 seconds),
looks up the latest release on GitHub itself, and installs it only when it is newer and its
checksum and build provenance verify, exactly as its hourly self-update does. It waits until no
job is running on that Mac, then restarts. The control plane never chooses the version or sends
code: the most a request does is make a worker update sooner.

It prints one line per Mac: the grove it runs now and what happens next. ` + "`grove worker ls`" + `
shows progress. A worker whose grove came from Homebrew, which its user can't upgrade, installs its
own verified copy in ~/.local/bin instead and switches its worker to it.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if workerUpdateAll == (len(args) > 0) {
			return errors.New("name the workers to update, or pass --all")
		}
		api, err := newAPIClient()
		if err != nil {
			return err
		}
		ctx := cmd.Context()
		refused := map[string]string{}
		controlPlane := false
		var names []string
		if workerUpdateAll {
			resp, err := api.UpdateFleet(ctx)
			if err != nil {
				return err
			}
			for _, w := range resp.Workers {
				names = append(names, w.Worker)
				if !w.Requested {
					refused[w.Worker] = w.Note
				}
			}
			controlPlane = resp.ControlPlane
		} else {
			for _, name := range args {
				names = append(names, name)
				if _, err := api.UpdateWorker(ctx, name); err != nil {
					refused[name] = err.Error()
				}
			}
		}
		fl, err := api.Fleet(ctx)
		if err != nil {
			fl = &server.FleetResponse{}
		}
		latest, err := install.LatestGroveRelease(ctx, install.ExecRunner{})
		latest = strings.TrimPrefix(latest, "v")
		if err != nil {
			latest = ""
		}
		rows := updateRows(names, fl, latest, refused, controlPlane)
		writeUpdateRows(cmd.OutOrStdout(), rows, latest)
		if len(refused) > 0 && !workerUpdateAll {
			return errors.New("some workers were not asked")
		}
		return nil
	},
}

func init() {
	workerUpdateCmd.Flags().BoolVar(&workerUpdateAll, "all", false, "every worker, and the control plane itself")
	workerCmd.AddCommand(workerUpdateCmd)
}

// workerReportGrace is how long after the control plane starts a worker may go unreported before
// "?" means it runs a grove too old to report: two broker polls.
const workerReportGrace = time.Minute

type updateRow struct {
	Name, Now, Next string
	Todo            string // a step for the operator, or ""
}

// updateRows says, per Mac, what grove it runs and what the request will do. latest is the newest
// release ("" when it couldn't be looked up).
func updateRows(names []string, fl *server.FleetResponse, latest string, refused map[string]string, controlPlane bool) []updateRow {
	byName := map[string]server.FleetEntry{}
	for _, w := range fl.Workers {
		byName[w.Name] = w
	}
	sort.Strings(names)
	var rows []updateRow
	for _, name := range names {
		e, known := byName[name]
		g := e.Grove
		row := updateRow{Name: name, Now: "?"}
		if g != nil && g.Version != "" {
			row.Now = g.Version
		}
		switch {
		case refused[name] != "":
			row.Next = "not asked: " + refused[name]
		case known && !e.Online && row.Now == "?":
			row.Next = "offline; it can't be reached until it is back"
			row.Todo = "if it runs a grove older than 0.1.76, run `brew upgrade grove` on it once (or `grove update`)"
		case row.Now == "?" && !fl.ServingSince.IsZero() && time.Since(fl.ServingSince) < workerReportGrace:
			// The control plane restarted moments ago and knows no worker's grove until its
			// broker's next poll; the request is queued and picked up then.
			row.Next = "asked; it hasn't reported its grove since the control plane restarted, and picks the request up on its next poll"
		case row.Now == "?":
			row.Next = "runs a grove older than 0.1.76, which can't take update requests"
			row.Todo = "run `brew upgrade grove` on it once (or `grove update`); after that it updates from here"
		case !e.Online:
			row.Next = "offline; updates when it is back"
		case g.UpdateState == server.UpdateStateFailed && g.UpdateError != "":
			row.Next = "last update failed: " + g.UpdateError
		case latest != "" && !install.NewerVersion(latest, row.Now):
			row.Next = "up to date"
		case g.UpdateMode == server.UpdateModeHomebrew:
			row.Next = fmt.Sprintf("installs its own copy of %s (Homebrew's isn't its to upgrade), once no job runs", orNewest(latest))
		default:
			row.Next = fmt.Sprintf("updates to %s once no job runs there, then restarts", orNewest(latest))
		}
		rows = append(rows, row)
	}
	if controlPlane {
		row := updateRow{Name: "control plane", Now: fl.ControlPlane.Version}
		switch {
		case row.Now == "":
			row.Now, row.Next = "?", "asked"
		case latest != "" && !install.NewerVersion(latest, row.Now):
			row.Next = "up to date"
		default:
			row.Next = fmt.Sprintf("updates to %s once no job is pending or running, then restarts", orNewest(latest))
		}
		rows = append(rows, row)
	}
	return rows
}

func orNewest(latest string) string {
	if latest == "" {
		return "the latest release"
	}
	return latest
}

func writeUpdateRows(out io.Writer, rows []updateRow, latest string) {
	p := tui.For(out)
	if latest != "" {
		p.Println(p.Heading("Latest grove:") + " " + latest + "\n")
	}
	table := make([][]string, 0, len(rows))
	for _, r := range rows {
		table = append(table, []string{r.Name, r.Now, r.Next})
	}
	_ = p.Table([]string{"MAC", "NOW", "NEXT"}, table, tui.TableOpts{StatusCols: []int{1, 2}})
	var todo []string
	for _, r := range rows {
		if r.Todo != "" {
			todo = append(todo, "  "+r.Name+": "+codeSpans(p, r.Todo))
		}
	}
	if len(todo) > 0 {
		p.Println("\n" + p.Color(tui.ToneWait, "Needs you:") + "\n" + strings.Join(todo, "\n"))
	}
	p.Println("\n" + p.Muted("Progress:") + " " + codeSpans(p, "`grove worker ls`."))
}

// codeSpans styles each `command` in s as code on a terminal (keeping the backticks off it).
func codeSpans(p tui.Printer, s string) string {
	if !p.Styled {
		return s
	}
	parts := strings.Split(s, "`")
	for i := 1; i < len(parts); i += 2 {
		parts[i] = p.Code(parts[i])
	}
	return strings.Join(parts, "")
}
