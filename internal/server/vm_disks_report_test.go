package server

import (
	"net/http"
	"reflect"
	"testing"
)

// A worker's broker reports how much disk its VMs hold (fleet.VMDisks), as names and numbers only,
// and the control plane reads them strictly: a pair it can't read is left out, never guessed at.
func TestGroveReportCarriesVMDisks(t *testing.T) {
	h := http.Header{}
	GroveReport{Version: "0.1.124", VMDisks: map[string]int{"macos-mac1-0": 85, "linux-mac1-0": 12}}.SetHeaders(h)
	if got := h.Get(GroveVMDisksHeader); got != "linux-mac1-0=12,macos-mac1-0=85" {
		t.Fatalf("header = %q", got)
	}
	rep, ok := ParseGroveReport(h)
	if !ok || !reflect.DeepEqual(rep.VMDisks, map[string]int{"macos-mac1-0": 85, "linux-mac1-0": 12}) {
		t.Fatalf("parsed %v", rep.VMDisks)
	}
	for v, want := range map[string]map[string]int{
		"":                         nil,
		"a=1,b=x,c=-1,=4,d e=5,f=": {"a": 1},
		"ok=7,ok2=99999999999":     {"ok": 7},
		"x=3;rm -rf=1":             nil,
	} {
		if got := ParseVMDisks(v); !reflect.DeepEqual(got, want) {
			t.Errorf("ParseVMDisks(%q) = %v, want %v", v, got, want)
		}
	}
}
