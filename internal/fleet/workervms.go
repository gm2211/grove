package fleet

import (
	"sort"
	"strings"
	"time"

	"github.com/gm2211/grove/internal/nomad"
	"github.com/gm2211/grove/internal/orchard"
)

// WorkerVM is one VM of a worker as the control plane hands that worker's own broker poll: where
// Orchard has it and whether a ready Nomad node of its name exists. Names, times and Orchard's
// status text, never a credential. `grove worker verify` and `grove doctor --fix` on that Mac read
// it to wait until every VM is a Nomad node.
type WorkerVM struct {
	Name          string    `json:"name"`
	Pool          string    `json:"pool,omitempty"`
	Status        string    `json:"status"`
	StatusMessage string    `json:"statusMessage,omitempty"`
	StartedAt     time.Time `json:"startedAt,omitempty"`
	// NodeReady is whether Nomad lists a ready node named like the VM (the rule Problems uses).
	NodeReady bool `json:"nodeReady"`
}

// workerVMMessageMax caps StatusMessage.
const workerVMMessageMax = 200

// WorkerVMsByWorker groups vms by the worker they run on, by VM name, with whether each has a
// ready Nomad node (the same rule as Problems).
func WorkerVMsByWorker(vms []orchard.VM, nodes []nomad.Node, now time.Time) map[string][]WorkerVM {
	ready := map[string]bool{}
	for _, n := range nodes {
		if n.Status == "ready" {
			ready[n.Name] = true
		}
	}
	out := map[string][]WorkerVM{}
	for _, vm := range vms {
		pool, host := PoolAndHost(vm)
		worker := vm.Worker
		if worker == "" {
			worker = host
		}
		if worker == "" {
			continue
		}
		out[worker] = append(out[worker], WorkerVM{
			Name:          vm.Name,
			Pool:          pool,
			Status:        printableASCII(vm.Status, 32),
			StatusMessage: printableASCII(vm.StatusMessage, workerVMMessageMax),
			StartedAt:     vm.StartedAt,
			NodeReady:     ready[vm.Name],
		})
	}
	for _, l := range out {
		sort.Slice(l, func(i, j int) bool { return l[i].Name < l[j].Name })
	}
	return out
}

// printableASCII keeps the printable ASCII of s (other runes become spaces), at most max bytes.
func printableASCII(s string, max int) string {
	var b strings.Builder
	for _, r := range s {
		if b.Len() >= max {
			break
		}
		if r < 0x20 || r > 0x7e {
			r = ' '
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}
