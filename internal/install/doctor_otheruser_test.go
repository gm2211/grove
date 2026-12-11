package install

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// doctorWorkerCheck runs RunDoctor as an account with no worker of its own on a Mac whose
// LaunchDaemons dir holds the VM firewall (firewall=true) and returns the "worker" check, if any.
func doctorWorkerCheck(t *testing.T, firewall bool, ps string) (*CheckResult, *FakeRunner) {
	t.Helper()
	daemons := t.TempDir()
	if firewall {
		if err := os.WriteFile(filepath.Join(daemons, hostFirewallLabel+".plist"), []byte("<plist/>"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	r := NewFakeRunner()
	r.Script("/bin/ps -axo user=,command=", FakeResult{Stdout: ps})
	opts := Options{Home: t.TempDir(), GOOS: "darwin", LaunchDaemons: daemons, LookPath: alwaysFailLookPath, Exists: alwaysFalseExists}
	for _, res := range RunDoctor(context.Background(), r, opts, nil) {
		if res.Name == "worker" {
			res := res
			return &res, r
		}
	}
	return nil, r
}

// The MacBook M5 case: the operator's doctor was all green while the rootless worker (as argos)
// had not run since a reboot.
func TestDoctorFailsOnWorkerMacWithNoWorkerRunning(t *testing.T) {
	ps := "gmecocci /Applications/Claude.app/Contents/MacOS/Claude\nroot /usr/sbin/cfprefsd daemon\n"
	c, _ := doctorWorkerCheck(t, true, ps)
	if c == nil || c.OK {
		t.Fatalf("worker check = %+v, want a failure", c)
	}
	if !strings.Contains(c.Detail, "logged in") || !strings.Contains(c.Remediation, "grove doctor --fix") || strings.Contains(c.Remediation, "setup --user") {
		t.Fatalf("worker check does not say why or what to do: %+v", c)
	}
	if strings.Contains(strings.ToLower(c.Remediation+c.Detail), "auto-login") || strings.Contains(strings.ToLower(c.Remediation+c.Detail), "password") {
		t.Fatalf("worker check steers to storing a login: %+v", c)
	}
}

func TestDoctorNamesTheWorkerUserWhenItRuns(t *testing.T) {
	ps := "argos /Users/argos/.config/grove/Grove Orchard Worker.app/Contents/MacOS/orchard worker run --name g-macbook-m5.local --labels x https://c\n"
	c, _ := doctorWorkerCheck(t, true, ps)
	if c == nil || !c.OK || !strings.Contains(c.Detail, "argos") {
		t.Fatalf("worker check = %+v, want OK naming argos", c)
	}
}

func TestDoctorNoWorkerCheckOffWorkerMacs(t *testing.T) {
	c, r := doctorWorkerCheck(t, false, "")
	if c != nil {
		t.Fatalf("worker check on a Mac with no VM firewall: %+v", c)
	}
	if r.CalledWith("/bin/ps -axo user=,command=") {
		t.Fatal("ps ran on a Mac that is not a worker")
	}
}

func TestOrchardWorkerUsers(t *testing.T) {
	ps := strings.Join([]string{
		"argos /x/Grove Orchard Worker.app/Contents/MacOS/orchard worker run --name a",
		"argos /x/Grove Orchard Worker.app/Contents/MacOS/orchard worker run --name a",
		"bob /opt/homebrew/bin/orchard worker run --name b",
		"carol grep orchard worker run",
		"dave /opt/homebrew/bin/orchard controller run",
	}, "\n")
	if got, want := orchardWorkerUsers(ps), []string{"argos", "bob"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("orchardWorkerUsers = %v, want %v", got, want)
	}
}
