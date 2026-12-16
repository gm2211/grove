package cli

import (
	"testing"

	"github.com/gm2211/grove/internal/cloudnode"
	"github.com/gm2211/grove/internal/install"
)

func TestCloudNodeAliases_PlainIPv4Only(t *testing.T) {
	got, err := cloudNodeAliases([]string{"100.101.229.60:4647"})
	if err != nil || len(got) != 1 || got[0].String() != "100.101.229.60" {
		t.Fatalf("aliases = %v, %v", got, err)
	}
	for _, bad := range []string{"127.0.0.1:4647", "0.0.0.0:4647", "[fd7a::1]:4647", "169.254.169.254:4647", "224.0.0.1:4647", "host:4647", "255.255.255.255:4647"} {
		if _, err := cloudNodeAliases([]string{bad}); err == nil {
			t.Errorf("%s: accepted as a loopback alias", bad)
		}
	}
}

// The node's forced command, the control plane's request and sudoers all name the same command.
func TestCloudNodeApplyCommandAgrees(t *testing.T) {
	if cloudnode.ApplyCommand != install.CloudNodeApplyCommand {
		t.Fatalf("cloudnode.ApplyCommand %q != install.CloudNodeApplyCommand %q", cloudnode.ApplyCommand, install.CloudNodeApplyCommand)
	}
	if cloudnode.User != install.CloudNodeUser {
		t.Fatalf("cloudnode.User %q != install.CloudNodeUser %q", cloudnode.User, install.CloudNodeUser)
	}
}
