package install

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// otherUsersMac is a Mac whose worker LaunchDaemon runs as argos, seen from the admin account.
func otherUsersMac(t *testing.T) Options {
	t.Helper()
	t.Setenv("GROVE_CONFIG", "")
	ld := t.TempDir()
	plist := `<plist><dict><key>Label</key><string>com.grove.orchard-worker</string><key>UserName</key><string>argos</string></dict></plist>`
	if err := os.WriteFile(filepath.Join(ld, orchardWorkerLabel+".plist"), []byte(plist), 0o644); err != nil {
		t.Fatal(err)
	}
	return Options{User: "admin", Home: t.TempDir(), LaunchDaemons: ld, GOOS: "darwin", LookPath: alwaysFailLookPath, Exists: alwaysFalseExists}
}

// An admin account on a Mac whose worker runs as another account has no worker of its own: doctor
// must not check (and --fix must not "repair") that worker as the admin's.
func TestAnotherAccountsWorkerIsNotThisAccounts(t *testing.T) {
	opts := otherUsersMac(t)
	if got := OtherUsersWorker(opts); got != "argos" {
		t.Fatalf("OtherUsersWorker = %q, want argos", got)
	}
	if workerInstalled(opts) {
		t.Fatal("argos's LaunchDaemon counted as the admin's worker")
	}
	mine := opts
	mine.User = "argos"
	if OtherUsersWorker(mine) != "" || !workerInstalled(mine) {
		t.Fatal("argos's own worker not recognised as argos's")
	}
}

func TestDoctorOffersToRepairAnotherAccountsWorker(t *testing.T) {
	opts := otherUsersMac(t)
	r := NewFakeRunner()
	r.Script("/bin/ps -axo user=,command=", FakeResult{Stdout: "argos /bin/zsh\n"})
	c := checkOtherUsersWorker(context.Background(), r, opts)
	if c == nil || c.OK || strings.Join(c.Run, " ") != "setup --user argos" {
		t.Fatalf("check = %+v; want a failure doctor fixes with `grove setup --user argos`", c)
	}
	results := RunDoctor(context.Background(), r, opts, nil)
	for _, res := range results {
		if res.Name == "config" && !res.OK {
			t.Errorf("config row fails for an admin with no grove of its own: %+v", res)
		}
		if res.Name == "worker-daemon" || res.Name == "broker" || res.Name == "headless-tart" {
			t.Errorf("checked argos's worker as the admin's: %+v", res)
		}
	}
}

// `grove install --role worker` from that admin account names the worker's account instead of
// asking for a controller and token.
func TestInstallFromAdminNamesTheWorkersAccount(t *testing.T) {
	opts := otherUsersMac(t)
	opts.Role = RoleWorker
	_, err := BuildPlan(NewFakeRunner(), opts, &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), "runs as argos") {
		t.Fatalf("err = %v", err)
	}
}
