package install

import (
	"testing"

	"github.com/gm2211/grove/internal/fleet"
)

func TestParseHostLoad_ReadsSysctl(t *testing.T) {
	want := fleet.HostLoad{Cores: 10, Load5: 50.59, MemoryMiB: 32768, SwapMiB: 50920, Pressure: 2}
	for name, out := range map[string]string{
		"dots":   "10\n{ 36.89 50.59 96.04 }\n34359738368\ntotal = 52224.00M  used = 50920.50M  free = 1303.50M  (encrypted)\n2\n",
		"commas": "10\n{ 36,89 50,59 96,04 }\n34359738368\ntotal = 52224,00M  used = 50920,50M  free = 1303,50M  (encrypted)\n2\n",
	} {
		if got := parseHostLoad(out); got == nil || *got != want {
			t.Errorf("%s: %+v, want %+v", name, got, want)
		}
	}
	for name, out := range map[string]string{
		"empty":          "",
		"a missing line": "10\n{ 36.89 50.59 96.04 }\n34359738368\n2\n",
		"no swap used":   "10\n{ 36.89 50.59 96.04 }\n34359738368\ntotal = 1.00M\n2\n",
		"odd pressure":   "10\n{ 36.89 50.59 96.04 }\n34359738368\ntotal = 1.00M  used = 1.00M  free = 0.00M\n9\n",
		"not a load":     "10\n{ nan nan nan }\n34359738368\ntotal = 1.00M  used = 1.00M  free = 0.00M\n1\n",
	} {
		if got := parseHostLoad(out); got != nil {
			t.Errorf("%s: %+v, want nothing reported", name, got)
		}
	}
}
