//go:build unix

package sandbox

import (
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/conformance"
)

// TestSpec_OfflineFirewall feeds textual firewall listings to the production
// parser and the corresponding rule classes to Lean. No kernel rules are loaded.
func TestSpec_OfflineFirewall(t *testing.T) {
	bin := conformance.LeanBinary(t)
	for _, os := range []string{OSLinux, OSDarwin} {
		t.Run(os, func(t *testing.T) {
			tool := "iptables"
			rules := map[string]string{
				"related": "-A GROVE-EGRESS -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN",
				"docker":  "-A GROVE-EGRESS -o docker0 -j DROP",
				"bridge":  "-A GROVE-EGRESS -o br-+ -j DROP",
				"drop":    "-A GROVE-EGRESS -j DROP",
				"other":   "-A GROVE-EGRESS -j RETURN",
			}
			if os == OSDarwin {
				tool = "pf"
				rules = map[string]string{
					"tcp":   "block return out quick proto tcp all user = 7462",
					"udp":   "block return out quick proto udp all user = 7462",
					"both":  "block return out quick proto { tcp, udp } from any to any user _grovejob",
					"off":   "block drop out quick on ! lo0 all",
					"other": "pass out quick all",
				}
			}
			var queries, want []string
			accepted := 0
			// Every list of 0..5 rules, including duplicates, under all four
			// combinations of required hooks. One suffix rule can follow DROP.
			for mask := 0; mask < 4; mask++ {
				first, second := mask&1 != 0, mask&2 != 0
				var listing string
				if os == OSDarwin {
					prefix, _, _ := strings.Cut(fakeMacReady, "PFRULES\n")
					listing = prefix + "PFRULES\n"
					if !first {
						listing = strings.Replace(listing, "Status: Enabled", "Status: Disabled", 1)
					}
					if !second {
						listing = strings.Replace(listing, "\nanchor \"com.apple/*\" all\n", "\n", 1)
					}
				} else {
					prefix, _, _ := strings.Cut(fakeLinuxReady, "\nEGRESS\n")
					listing = prefix + "\nEGRESS\n"
					if !first {
						listing = strings.Replace(listing, "-A FORWARD -j DOCKER-USER", "-A FORWARD -j RETURN", 1)
					}
					if !second {
						listing = strings.Replace(listing, "-A DOCKER-USER -j GROVE-EGRESS", "-A DOCKER-USER -j RETURN", 1)
					}
				}
				var visit func(string, string, int)
				visit = func(query, text string, depth int) {
					queries = append(queries, query)
					answer := "refused"
					if readyOutput(os, text) {
						answer = "ok"
						accepted++
					}
					want = append(want, answer)
					if depth == 5 {
						return
					}
					for tag, line := range rules {
						visit(query+"\t"+tag, text+line+"\n", depth+1)
					}
				}
				visit(tool+"\t"+conformance.Bit(first)+"\t"+conformance.Bit(second), listing, 0)
			}
			if accepted == 0 || accepted == len(queries) {
				t.Fatal("need both positive and negative readiness decisions")
			}
			bin.Compare(t, queries, want)
		})
	}
}
