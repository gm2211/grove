package fleet

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// relayStubs stand in for a Linux guest's uname, ip, curl and iptables; iptables calls are
// recorded in log, and curl answers marker.
func relayStubs(log, marker string, ruleThere bool) string {
	check := "return 1"
	if ruleThere {
		check = "return 0"
	}
	return "uname() { echo Linux; }\n" +
		"ip() { echo 'default via 192.168.64.1 dev enp0s1'; }\n" +
		"curl() { echo " + shQuote(marker) + "; }\n" +
		"iptables() { echo \"$*\" >>" + shQuote(log) + "; case \" $* \" in *' -C '*) " + check + " ;; esac; }\n"
}

func enrolWithRelay(t *testing.T, marker string, ruleThere bool) (string, string) {
	t.Helper()
	g := newGuestDirs(t)
	log := filepath.Join(t.TempDir(), "iptables")
	g.stubs = relayStubs(log, marker, ruleThere)
	cert, _ := (&fakeNodeCerts{}).IssueNode("linux-mac1-0", time.Now(), time.Hour)
	code, out := g.runEnrol(t, enrolPayload("0123abcd", "", "", cert))
	if code != 0 {
		t.Fatalf("enrolment exited %d:\n%s", code, out)
	}
	got, _ := os.ReadFile(log)
	return string(got), out
}

func TestEnrolRoutesNomadRPCThroughARelayingBroker(t *testing.T) {
	calls, _ := enrolWithRelay(t, "grove-nomad-relay/1", false)
	want := "-w -t nat -I OUTPUT 1 -p tcp ! -d 127.0.0.0/8 --dport 4647 -j DNAT --to-destination 192.168.64.1:3128"
	if !strings.Contains(calls, want) {
		t.Fatalf("iptables calls:\n%s\nwant one inserting %q", calls, want)
	}
}

func TestEnrolAddsTheRelayRuleOnce(t *testing.T) {
	calls, _ := enrolWithRelay(t, "grove-nomad-relay/1", true)
	if strings.Contains(calls, " -I ") {
		t.Fatalf("rule already there, yet enrolment inserted another:\n%s", calls)
	}
}

func TestEnrolLeavesNomadDirectWithoutARelay(t *testing.T) {
	for _, marker := range []string{"", "something else"} {
		if calls, _ := enrolWithRelay(t, marker, false); calls != "" {
			t.Fatalf("broker answered %q, yet enrolment touched iptables:\n%s", marker, calls)
		}
	}
}

func TestEnrolReportsWhatTheNomadClientLogged(t *testing.T) {
	g := newGuestDirs(t)
	g.stubs = "uname() { echo Linux; }\ncurl() { return 7; }\n" +
		"journalctl() { printf '%s\\n' '[INFO] client: started' " +
		shQuote(`[ERROR] client.rpc: error performing RPC to server: error="dial tcp 100.101.229.60:4647: i/o timeout"`) + "; }\n"
	cert, _ := (&fakeNodeCerts{}).IssueNode("linux-mac1-0", time.Now(), time.Hour)
	code, out := g.runEnrol(t, enrolPayload("0123abcd", "", "", cert))
	if code != 0 {
		t.Fatalf("enrolment exited %d:\n%s", code, out)
	}
	if got, want := nomadSaid(out), `[ERROR] client.rpc: error performing RPC to server: error="dial tcp 100.101.229.60:4647: i/o timeout"`; got != want {
		t.Fatalf("nomadSaid = %q, want %q\n%s", got, want, out)
	}
	if !confirmsEnrolment(out, "0123abcd") {
		t.Fatalf("enrolment not confirmed:\n%s", out)
	}
}

func TestNomadSaidKeepsOnlyPrintableText(t *testing.T) {
	out := "grove: nomad said first\ngrove: nomad said [WARN] x\x1b[31m" + strings.Repeat("y", 400) + "\ngrove: enrolled abc\n"
	got := nomadSaid(out)
	if strings.ContainsRune(got, 0x1b) || len(got) > maxNomadSaid || !strings.HasPrefix(got, "[WARN] x[31m") {
		t.Fatalf("nomadSaid = %q", got)
	}
	if nomadSaid("grove: enrolled abc\n") != "" {
		t.Fatal("no line, yet a report")
	}
}

func TestNotJoinedReasons(t *testing.T) {
	s := EnrolState{
		vms:     map[string]enrolled{"a": {nomadSaid: "[ERROR] dial tcp: i/o timeout"}, "b": {}},
		failed:  map[string]string{"c": "exec timed out"},
		Refused: map[string]string{"d": "its worker is not in Orchard"},
	}
	got := s.NotJoinedReasons()
	want := map[string]string{
		"a": "its Nomad client last logged: [ERROR] dial tcp: i/o timeout",
		"c": "enrolling it into Nomad failed: exec timed out",
		"d": "grove won't enrol it into Nomad: its worker is not in Orchard",
	}
	if len(got) != len(want) {
		t.Fatalf("reasons = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("reason[%s] = %q, want %q", k, got[k], v)
		}
	}
}
