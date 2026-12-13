package cli

import (
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/gm2211/grove/internal/compute"
	"github.com/gm2211/grove/internal/tui"
)

func init() {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "compute",
		Short: "List the fleet's GPUs: where a job asking for a GPU can run.",
		Long: `List the fleet's GPUs: one row per GPU pool per worker with that GPU.

USABLE is what a job's --gpu-memory is checked against: a card's VRAM, or on Apple silicon the
GPU's share of the pool VM's memory. Ask for one with:

  grove dispatch --gpu metal --gpu-memory 48 -- python train.py
  grove dispatch --gpu any --gpu-prefer big -- ./infer.sh`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := newAPIClient()
			if err != nil {
				return err
			}
			resp, err := client.Compute(cmd.Context())
			if err != nil {
				return fmt.Errorf("compute: %w", err)
			}
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(resp)
			}
			p := tui.For(cmd.OutOrStdout())
			if len(resp.Offers) == 0 {
				p.Println("No GPU in the fleet yet: a GPU pool needs fleet.yaml `gpu:` and a worker that advertises one (docs/GPU.md).")
				return nil
			}
			busy := map[string]string{}
			for _, pl := range resp.Pools {
				busy[pl.Name] = fmt.Sprintf("%d running, %d waiting", pl.Running, pl.Pending)
			}
			var rows [][]string
			for _, o := range resp.Offers {
				rows = append(rows, []string{o.Worker, o.Pool, string(o.GPU.Backend), modelOf(o.GPU), memoryOf(o.GPU), compute.GiB(o.UsableMemoryMiB), stateOf(o), busy[o.Pool]})
			}
			return p.Table([]string{"WORKER", "POOL", "BACKEND", "GPU", "MEMORY", "USABLE", "STATE", "POOL JOBS"}, rows, tui.TableOpts{StatusCols: []int{6}})
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the API's JSON")
	Root.AddCommand(cmd)
}

func modelOf(g compute.GPU) string {
	m := g.Model
	if m == "" {
		m = g.Vendor
	}
	if g.Cores > 0 {
		m += " (" + strconv.Itoa(g.Cores) + " cores)"
	}
	if g.ComputeCapability != "" {
		m += " sm " + g.ComputeCapability
	}
	if g.Count > 1 {
		m = strconv.Itoa(g.Count) + "× " + m
	}
	return m
}

func memoryOf(g compute.GPU) string {
	if g.Unified {
		return compute.GiB(g.MemoryMiB) + " unified"
	}
	return compute.GiB(g.MemoryMiB)
}

func stateOf(o compute.Offer) string {
	switch {
	case !o.Online:
		return "offline"
	case o.Paused:
		return "paused"
	}
	return "online"
}

// gpuRequest builds JobRequest.GPU from the --gpu flags, or nil when none was given.
func gpuRequest(backend string, memoryGiB float64, prefer string) (*compute.Request, error) {
	if backend == "" && memoryGiB == 0 && prefer == "" {
		return nil, nil
	}
	r := &compute.Request{Backend: compute.Backend(backend), MinMemoryGiB: memoryGiB, Prefer: compute.Prefer(prefer)}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return r, nil
}
