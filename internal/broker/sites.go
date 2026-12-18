package broker

import (
	"net/netip"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// The sites a job may reach, once jobs are held to a list. The broker is where that can be enforced:
// it runs on the worker Mac, outside the job's VM. Nothing is refused yet. First the broker records
// which other sites jobs use (Sites), so the list, and what a job must declare beyond it, comes from
// what jobs really do: v0.1.107 cut jobs off from everything at once, and none of Argos's ran.

// baseSites is what every job may reach without declaring it: the broker's own upstreams
// (InjectHosts), where git and releases are served, and the public package registries. Fixed in
// code, exact names only.
var baseSites = map[string]bool{
	"codeload.github.com": true, "objects.githubusercontent.com": true, "raw.githubusercontent.com": true,
	"release-assets.githubusercontent.com": true, "pkg-containers.githubusercontent.com": true,
	"registry.npmjs.org": true,
	"pypi.org":           true, "files.pythonhosted.org": true,
	"crates.io": true, "index.crates.io": true, "static.crates.io": true, "static.rust-lang.org": true,
	"nodejs.org": true, "proxy.golang.org": true, "sum.golang.org": true,
}

func baseSite(host string) bool { return baseSites[host] || isInjectHost(host) }

// OtherSiteAddress stands for every site a job asked for by address instead of by name.
const OtherSiteAddress = "ip-address"

// maxOtherSites bounds what a job can make the broker remember and report.
const maxOtherSites = 40

// Sites records the sites outside baseSites that jobs reached through this broker, since it started.
// Names only: no path, no job, no count.
type Sites struct {
	mu   sync.Mutex
	seen map[string]bool
}

// note records host when no job would reach it under the base list, and says whether it is new.
func (s *Sites) note(host string) bool {
	if s == nil || baseSite(host) {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		host = OtherSiteAddress
	} else if !ValidSite(host) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.seen[host] || len(s.seen) >= maxOtherSites {
		return false
	}
	if s.seen == nil {
		s.seen = map[string]bool{}
	}
	s.seen[host] = true
	return true
}

// Others lists what was recorded, sorted.
func (s *Sites) Others() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.seen))
	for h := range s.seen {
		out = append(out, h)
	}
	sort.Strings(out)
	return out
}

var sitePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

// ValidSite reports whether v is a plain lower-case DNS name, or OtherSiteAddress.
func ValidSite(v string) bool {
	return v == OtherSiteAddress || (len(v) <= 253 && sitePattern.MatchString(v))
}

// ParseSites reads a comma-separated list of sites that a worker reported, keeping only valid ones
// and no more than a broker records.
func ParseSites(v string) []string {
	var out []string
	for _, h := range strings.Split(v, ",") {
		if h = strings.TrimSpace(h); ValidSite(h) && len(out) < maxOtherSites {
			out = append(out, h)
		}
	}
	return out
}
