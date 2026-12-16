package sandbox

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

// Run the actual claim script against private temporary files and a fake sync.
// Independent shell processes represent competing runners and a restarted runner.
func TestClaimAtomicAndPersistent(t *testing.T) {
	dir := t.TempDir()
	marker, draining := filepath.Join(dir, "spent"), filepath.Join(dir, "draining")
	script := "sync() { return 0; }; " + claimScript(marker, draining)
	codes := make(chan int, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); codes <- claimExit(t, script) }()
	}
	wg.Wait()
	close(codes)
	got := map[int]int{}
	for code := range codes {
		got[code]++
	}
	if got[0] != 1 || got[macUsedExit] != 1 {
		t.Fatalf("claim results = %v", got)
	}
	if code := claimExit(t, script); code != macUsedExit {
		t.Fatalf("new runner reused spent VM: %d", code)
	}
	st, err := os.Stat(marker)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0700 {
		t.Fatalf("claim mode = %o", st.Mode().Perm())
	}
}

func claimExit(t *testing.T, script string) int {
	t.Helper()
	err := exec.Command("/bin/sh", "-c", script).Run()
	if err == nil {
		return 0
	}
	var e *exec.ExitError
	if errors.As(err, &e) {
		return e.ExitCode()
	}
	t.Errorf("claim shell: %v", err)
	return -1
}

func TestClaimSyncFailureStaysSpent(t *testing.T) {
	dir := t.TempDir()
	marker, draining := filepath.Join(dir, "spent"), filepath.Join(dir, "draining")
	if code := claimExit(t, "sync() { return 1; }; "+claimScript(marker, draining)); code == 0 {
		t.Fatal("accepted failed durability barrier")
	}
	if code := claimExit(t, "sync() { return 0; }; "+claimScript(marker, draining)); code != macUsedExit {
		t.Fatalf("failed claim reused: %d", code)
	}
}

func TestJobRefusesReplacementIdentity(t *testing.T) {
	h := newHarness(t)
	h.runner.defaults()
	vm := h.orchard.vms[0]
	// Select the sealed VM, then replace it under its original name.
	for _, candidate := range h.orchard.vms {
		if candidate.Name == "linux-mac1-1" {
			vm = candidate
			break
		}
	}
	j := h.runner.newJob(shellRequest(), vm.Name)
	j.uid = vm.UID
	for i := range h.orchard.vms {
		if h.orchard.vms[i].Name == vm.Name {
			h.orchard.vms[i].UID = "replacement"
		}
	}
	if _, err := j.exec(context.Background(), commandTimeout, "unused", nil, nil, nil); !errors.Is(err, errLost) {
		t.Fatalf("exec = %v", err)
	}
	oldAttempts := macDeleteAttempts
	macDeleteAttempts = 1
	t.Cleanup(func() { macDeleteAttempts = oldAttempts })
	deleteVM(j)
	if len(h.orchard.deleted) != 0 || len(h.vm.commands) != 0 {
		t.Fatal("replacement VM was touched")
	}
}

func TestRunLinuxDiscardsSpentVM(t *testing.T) {
	h := newHarness(t)
	old := newFakeVM()
	old.spent = true // persistent state left by a runner that never reached cleanup
	vm := sealedVM("linux-mac0-0")
	h.orchard.vms = append(h.orchard.vms, vm)
	h.orchard.docker[vm.Name] = old
	if code := h.runner.Run(context.Background(), shellRequest()); code != 0 {
		t.Fatalf("Run = %d", code)
	}
	if !h.orchard.wasDeleted(vm.Name) || old.created || len(old.pushed) != 0 {
		t.Fatal("spent VM was reused or not discarded")
	}
	if !h.orchard.wasDeleted("linux-mac1-1") {
		t.Fatal("completed Linux VM not deleted")
	}
}

func TestSlotsClaimSurvivesReleaseAndRestart(t *testing.T) {
	dir := t.TempDir()
	s := Slots{Dir: dir}
	claimed, err := s.claim("uid-one")
	if err != nil || !claimed {
		t.Fatalf("initial claim = %v, %v", claimed, err)
	}
	restarted := Slots{Dir: dir}
	claimed, err = restarted.claim("uid-one")
	if err != nil || claimed {
		t.Fatalf("restarted claim = %v, %v", claimed, err)
	}
	claimed, err = restarted.claim("uid-replacement")
	if err != nil || !claimed {
		t.Fatalf("replacement claim = %v, %v", claimed, err)
	}
}

func TestRunLinuxDiscardsControllerClaimAfterRunnerLoss(t *testing.T) {
	h := newHarness(t)
	old := newFakeVM() // guest has no marker: the previous runner died before setup
	vm := sealedVM("linux-mac0-0")
	h.orchard.vms = append(h.orchard.vms, vm)
	h.orchard.docker[vm.Name] = old
	if claimed, err := h.runner.Slots.claim(vm.UID); !claimed || err != nil {
		t.Fatalf("claim = %v, %v", claimed, err)
	}
	if code := h.runner.Run(context.Background(), shellRequest()); code != 0 {
		t.Fatalf("Run = %d", code)
	}
	if !h.orchard.wasDeleted(vm.Name) || len(old.commands) != 0 {
		t.Fatal("controller-spent VM was reused or not discarded")
	}
}
