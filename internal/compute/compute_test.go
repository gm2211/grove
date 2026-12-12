package compute

import (
	"strings"
	"testing"
)

func TestFromLabels(t *testing.T) {
	g, ok := FromLabels(map[string]string{
		LabelBackend: "metal", LabelModel: "apple-m5-max", LabelMemory: "131072", LabelCores: "40",
	})
	if !ok || g.Backend != BackendMetal || g.Vendor != "apple" || !g.Unified || g.MemoryMiB != 131072 || g.Cores != 40 || g.Model != "apple-m5-max" || g.Count != 1 {
		t.Fatalf("got %+v ok=%v", g, ok)
	}
	for name, labels := range map[string]map[string]string{
		"none":        {},
		"bad backend": {LabelBackend: "rocm", LabelMemory: "1"},
		"no memory":   {LabelBackend: "metal"},
		"bad memory":  {LabelBackend: "metal", LabelMemory: "lots"},
		"zero memory": {LabelBackend: "metal", LabelMemory: "0"},
		"neg memory":  {LabelBackend: "cuda", LabelMemory: "-5"},
		"backend any": {LabelBackend: "any", LabelMemory: "1024"},
	} {
		if _, ok := FromLabels(labels); ok {
			t.Errorf("%s: FromLabels accepted %v", name, labels)
		}
	}
	// A malformed optional label is dropped, the GPU kept.
	g, ok = FromLabels(map[string]string{LabelBackend: "cuda", LabelMemory: "16303", LabelModel: "Bad Model!", LabelCompute: "x"})
	if !ok || g.Model != "" || g.ComputeCapability != "" || g.Unified {
		t.Fatalf("got %+v", g)
	}
}

func TestSlug(t *testing.T) {
	for in, want := range map[string]string{
		"Apple M5 Max":            "apple-m5-max",
		"NVIDIA GeForce RTX 5080": "nvidia-geforce-rtx-5080",
		"  --Weird__ Name (TM) ":  "weird-name-tm",
		"":                        "",
	} {
		if got := Slug(in); got != want {
			t.Errorf("Slug(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRequestValidate(t *testing.T) {
	for _, ok := range []Request{{}, {Backend: "cuda", MinMemoryGiB: 12, Prefer: "fast"}, {Backend: "any", Prefer: "big"}} {
		if err := ok.Validate(); err != nil {
			t.Errorf("%+v: %v", ok, err)
		}
	}
	for _, bad := range []Request{{Backend: "rocm"}, {MinMemoryGiB: -1}, {MinMemoryGiB: 1e9}, {Prefer: "cheap"}} {
		if err := bad.Validate(); err == nil {
			t.Errorf("%+v: accepted", bad)
		}
	}
}

var (
	rtx = Offer{Worker: "g-windows", Pool: "cuda", GPU: GPU{Backend: BackendCUDA, MemoryMiB: 16303}, UsableMemoryMiB: 16303, Online: true}
	m5  = Offer{Worker: "m5", Pool: "metal", GPU: GPU{Backend: BackendMetal, Unified: true, MemoryMiB: 131072}, UsableMemoryMiB: UnifiedUsable(98304, 131072), Online: true}
)

func TestRank(t *testing.T) {
	offers := []Offer{m5, rtx}
	for _, tc := range []struct {
		name string
		req  Request
		want []string
	}{
		{"cuda 12", Request{Backend: "cuda", MinMemoryGiB: 12}, []string{"g-windows"}},
		{"any fast 8", Request{MinMemoryGiB: 8}, []string{"g-windows", "m5"}},
		{"any big 8", Request{MinMemoryGiB: 8, Prefer: "big"}, []string{"m5", "g-windows"}},
		{"any 64", Request{MinMemoryGiB: 64}, []string{"m5"}},
		{"cuda 24", Request{Backend: "cuda", MinMemoryGiB: 24}, nil},
		{"metal 200", Request{Backend: "metal", MinMemoryGiB: 200}, nil},
	} {
		var got []string
		for _, o := range Rank(offers, tc.req) {
			got = append(got, o.Worker)
		}
		if strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
	// An available offer beats a better offline one.
	off := rtx
	off.Online = false
	if got := Rank([]Offer{off, m5}, Request{}); got[0].Worker != "m5" {
		t.Errorf("offline first: %+v", got)
	}
}

func TestUnifiedUsable(t *testing.T) {
	if got := UnifiedUsable(98304, 131072); got != 73728 {
		t.Errorf("got %d", got)
	}
	if got := UnifiedUsable(262144, 131072); got != 98304 {
		t.Errorf("capped by host: got %d", got)
	}
}

func TestWhyNone(t *testing.T) {
	why := WhyNone([]Offer{m5, rtx}, Request{Backend: "cuda", MinMemoryGiB: 24})
	if !strings.Contains(why, "largest cuda GPU is 15.9 GiB (g-windows in pool cuda)") {
		t.Errorf("got %q", why)
	}
	if why := WhyNone(nil, Request{}); !strings.Contains(why, "no worker") {
		t.Errorf("got %q", why)
	}
	if why := WhyNone([]Offer{m5}, Request{Backend: "cuda"}); !strings.Contains(why, "cuda GPU") {
		t.Errorf("got %q", why)
	}
}
