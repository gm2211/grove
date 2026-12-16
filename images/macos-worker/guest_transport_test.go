package macosworker

import (
	"encoding/xml"
	"os"
	"strings"
	"testing"
)

func TestGuestTransportIsRPCOnly(t *testing.T) {
	data, err := os.ReadFile("files/tart-guest-agent.plist")
	if err != nil {
		t.Fatal(err)
	}
	var plist struct {
		Dict struct {
			Arrays []struct {
				Strings []string `xml:"string"`
			} `xml:"array"`
		} `xml:"dict"`
	}
	if err := xml.Unmarshal(data, &plist); err != nil {
		t.Fatal(err)
	}
	if len(plist.Dict.Arrays) != 1 {
		t.Fatal("expected only program argument array")
	}
	args := plist.Dict.Arrays[0].Strings
	if len(args) != 2 || args[0] != "/opt/homebrew/bin/tart-guest-agent" || args[1] != "--run-rpc" {
		t.Fatalf("unexpected transport arguments: %q", args)
	}
	root, err := os.ReadFile("files/tart-guest-daemon.plist")
	if err != nil || !strings.Contains(string(root), "<string>--run-daemon</string>") || strings.Contains(string(root), "--run-rpc") || strings.Contains(string(root), "--run-agent") {
		t.Fatal("root daemon must not serve RPC or clipboard")
	}
	packer, err := os.ReadFile("macos-worker.pkr.hcl")
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{"tart-guest-agent --help | grep -q -- --run-rpc", "/tmp/tart-guest-agent.plist /Library/LaunchAgents/org.cirruslabs.tart-guest-agent.plist"} {
		if !strings.Contains(string(packer), required) {
			t.Fatalf("missing transport safeguard: %s", required)
		}
	}
}
