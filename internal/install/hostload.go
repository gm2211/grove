package install

import (
	"context"
	"math"
	"strconv"
	"strings"

	"github.com/gm2211/grove/internal/fleet"
)

// hostLoadKeys are the sysctls HostLoad reads, in the order it reads them.
var hostLoadKeys = []string{"hw.ncpu", "vm.loadavg", "hw.memsize", "vm.swapusage", "kern.memorystatus_vm_pressure_level"}

// HostLoad is how loaded this Mac is, everything on it included, or nil off macOS or when any part
// can't be read. The worker's broker reports it, and the control plane holds back from an overloaded
// Mac (fleet.HostLoads).
func HostLoad(ctx context.Context, r Runner, opts Options) *fleet.HostLoad {
	if opts.goos() != "darwin" {
		return nil
	}
	out, _, err := r.Run(ctx, "/usr/sbin/sysctl", append([]string{"-n"}, hostLoadKeys...)...)
	if err != nil {
		return nil
	}
	return parseHostLoad(out)
}

func parseHostLoad(out string) *fleet.HostLoad {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != len(hostLoadKeys) {
		return nil
	}
	// sysctl writes decimals the locale's way.
	num := func(s string) (float64, bool) {
		f, err := strconv.ParseFloat(strings.ReplaceAll(s, ",", "."), 64)
		return f, err == nil && f >= 0 && !math.IsInf(f, 0) && !math.IsNaN(f)
	}
	cores, err := strconv.Atoi(strings.TrimSpace(lines[0]))
	if err != nil {
		return nil
	}
	avg := strings.Fields(strings.Trim(strings.TrimSpace(lines[1]), "{}")) // { 36.89 50.59 96.04 }
	if len(avg) != 3 {
		return nil
	}
	load5, ok := num(avg[1])
	if !ok {
		return nil
	}
	mem, err := strconv.ParseUint(strings.TrimSpace(lines[2]), 10, 64)
	if err != nil {
		return nil
	}
	swap, found := 0.0, false
	f := strings.Fields(lines[3]) // total = 52224.00M  used = 50920.50M  free = 1303.50M  (encrypted)
	for i := 0; i+2 < len(f); i++ {
		if f[i] == "used" && f[i+1] == "=" {
			swap, found = num(strings.TrimSuffix(f[i+2], "M"))
		}
	}
	level, err := strconv.Atoi(strings.TrimSpace(lines[4]))
	if !found || err != nil {
		return nil
	}
	l := fleet.HostLoad{Cores: cores, Load5: load5, MemoryMiB: mem >> 20, SwapMiB: uint64(swap), Pressure: level}
	if _, ok := fleet.ParseHostLoad(l.String()); !ok {
		return nil // nothing the control plane would accept
	}
	return &l
}
