package broker

import (
	"fmt"
	"strings"
	"testing"
)

// The broker records what a job reached beyond the base list, and refuses none of it.
func TestProxyRecordsOtherSites(t *testing.T) {
	sites := &Sites{}
	h := newHarness(t, func(h *harness) { h.proxy.Sites = sites })
	for range 2 {
		c, code := rawConnect(t, h.addr, "PUBLIC.test.:443")
		c.Close()
		if code != 200 {
			t.Fatalf("CONNECT = %d: recording must refuse nothing", code)
		}
	}
	c, _ := rawConnect(t, h.addr, "private.test:443") // refused anyway, so never reached
	c.Close()
	if got := strings.Join(sites.Others(), " "); got != "public.test" {
		t.Fatalf("recorded %q", got)
	}
}

func TestSites_NamesOnlyAndBounded(t *testing.T) {
	var s Sites
	for _, h := range []string{"github.com", "registry.npmjs.org", "bad_host/..", "", "localhost"} {
		if s.note(h) {
			t.Errorf("recorded %q", h)
		}
	}
	s.note("203.0.113.7")
	s.note("2001:db8::1")
	if got := strings.Join(s.Others(), " "); got != OtherSiteAddress {
		t.Fatalf("addresses recorded as %q", got)
	}
	for i := range 100 {
		s.note(fmt.Sprintf("h%d.example.com", i))
	}
	if got := len(s.Others()); got != maxOtherSites {
		t.Fatalf("%d sites recorded, want at most %d", got, maxOtherSites)
	}
	if (*Sites)(nil).note("example.com") {
		t.Fatal("a proxy without Sites recorded one")
	}
	if got := ParseSites("a.com, B.com,x y,ip-address,," + strings.Repeat("c.com,", 100)); len(got) != maxOtherSites || got[0] != "a.com" || got[1] != "ip-address" {
		t.Fatalf("parsed %d sites: %q", len(got), got)
	}
}
