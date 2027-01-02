package install

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/config"
)

// storageWorker is a worker with a fake tart that says which home it was given.
func storageWorker(t *testing.T, dir string) Options {
	t.Helper()
	opts := testWorkerOptions(t.TempDir())
	t.Setenv("GROVE_CONFIG", filepath.Join(opts.ConfigDir(), "config.yaml"))
	if err := config.Save(configFilePath(opts), &config.Config{Worker: config.WorkerConfig{VMStorage: dir}}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(groveTartExecutable(opts)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(groveTartExecutable(opts), []byte("#!/bin/sh\necho \"home=${TART_HOME:-} $*\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return opts
}

func runShim(t *testing.T, opts Options, args ...string) (string, int) {
	t.Helper()
	if err := writeGroveTartShim(opts); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(groveTartShimPath(opts), args...)
	cmd.Env = []string{"HOME=" + opts.homeDir(), "PATH=/usr/bin:/bin"}
	out, err := cmd.Output()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return string(out), cmd.ProcessState.ExitCode()
}

func TestVMStorage_ShimHandsTartTheChosenFolder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "it's a drive")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, code := runShim(t, storageWorker(t, dir), "list"); code != 0 || out != "home="+dir+" list\n" {
		t.Errorf("chosen folder: %q, exit %d", out, code)
	}
	if out, code := runShim(t, storageWorker(t, ""), "list"); code != 0 || out != "home= list\n" {
		t.Errorf("default folder: %q, exit %d", out, code)
	}
}

// Without its drive a worker runs no tart at all, makes no folder, and says why.
func TestVMStorage_MissingDriveIsRefusedNeverReplaced(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "gone", "vms")
	opts := storageWorker(t, dir)
	for _, args := range [][]string{{vmStorageCheckArg}, {"clone", "img", "orchard-a-0"}, {"list"}} {
		if out, code := runShim(t, opts, args...); code != 78 || out != "" {
			t.Errorf("%v: %q, exit %d, want nothing and 78", args, out, code)
		}
	}
	if _, err := os.Stat(filepath.Dir(dir)); !os.IsNotExist(err) {
		t.Errorf("the missing folder was made: %v", err)
	}
	if got := VMStorageState(opts); got != "missing" {
		t.Errorf("state = %q", got)
	}
	if c := checkVMStorage(opts); c == nil || c.OK || !strings.Contains(c.Detail, "missing") {
		t.Errorf("doctor = %+v", c)
	}
}

func TestVMStorage_TheStartCheckSaysWhetherTheWorkerCanWrite(t *testing.T) {
	dir := t.TempDir()
	opts := storageWorker(t, dir)
	if out, code := runShim(t, opts, vmStorageCheckArg); code != 0 || out != "" || VMStorageState(opts) != "ok" {
		t.Errorf("writable: %q, exit %d, state %q", out, code, VMStorageState(opts))
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("the check left %v behind", left)
	}
	if c := checkVMStorage(opts); c == nil || !c.OK {
		t.Errorf("doctor = %+v", c)
	}
	if err := os.WriteFile(vmStorageStatePath(opts), []byte("denied\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c := checkVMStorage(opts); c == nil || c.OK {
		t.Errorf("doctor after a refusal = %+v", c)
	}
	if os.Getuid() == 0 {
		return // root writes anywhere
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	if _, code := runShim(t, opts, vmStorageCheckArg); code != 78 || VMStorageState(opts) != "denied" {
		t.Errorf("read-only: exit %d, state %q", code, VMStorageState(opts))
	}
}

// The wrapper stops for the shim's 78 only: an older shim hands the word to tart, which fails
// another way, and that must not keep a Mac from working.
func TestVMStorage_WrapperStopsOnlyWithoutTheFolder(t *testing.T) {
	w := workerWrapper(testWorkerOptions(t.TempDir()), "/bin/orchard")
	start := strings.Index(w, "grove_storage=0\n")
	end := strings.Index(w, "|| exit 78\n")
	if start < 0 || end < start {
		t.Fatalf("the wrapper never asks about the folder:\n%s", w)
	}
	for exit, want := range map[string]int{"0": 0, "64": 0, "78": 78} {
		bin := t.TempDir()
		if err := os.WriteFile(filepath.Join(bin, "tart"), []byte("#!/bin/sh\nexit "+exit+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/bin/sh", "-eu", "-c", "grove_tart_bin="+shQuote(bin)+"\n"+w[start:end]+"|| exit 78\nexit 0")
		_ = cmd.Run()
		if got := cmd.ProcessState.ExitCode(); got != want {
			t.Errorf("tart exits %s: wrapper exits %d, want %d", exit, got, want)
		}
	}
}

func TestVMStorage_BadConfigNeverMeansTheDefaultPlace(t *testing.T) {
	for _, dir := range []string{"relative/path", "/", "/a/../b", "/a\nb"} {
		opts := storageWorker(t, dir)
		if _, err := VMStorage(opts); err == nil {
			t.Errorf("%q accepted", dir)
		}
		if err := writeGroveTartShim(opts); err == nil {
			t.Errorf("%q: a shim was written", dir)
		}
	}
}

func TestPrepareVMStorage_NeedsAnAPFSFolderOfThisUser(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "vms")
	runner := func(format string) *FakeRunner {
		r := NewFakeRunner()
		r.Script("/bin/df -P "+dir, FakeResult{Stdout: "Filesystem 512-blocks Used Available Capacity Mounted on\n/dev/disk9s1 1 1 1 1% /Volumes/Fast Drive\n"})
		r.Script("/usr/sbin/diskutil info /dev/disk9s1", FakeResult{Stdout: "   File System Personality:   x\n   Type (Bundle):             " + format + "\n"})
		return r
	}
	ctx := context.Background()
	if got, err := PrepareVMStorage(ctx, runner("apfs"), dir); err != nil || got != dir {
		t.Errorf("apfs: %q, %v", got, err)
	}
	if _, err := PrepareVMStorage(ctx, runner("exfat"), dir); err == nil || !strings.Contains(err.Error(), "APFS") {
		t.Errorf("exfat: %v", err)
	}
	if _, err := PrepareVMStorage(ctx, runner("apfs"), filepath.Join(root, "unplugged", "vms")); err == nil {
		t.Error("a folder on a drive that isn't there was accepted")
	}
	if err := os.Symlink(root, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareVMStorage(ctx, runner("apfs"), filepath.Join(root, "link")); err == nil {
		t.Error("a symlink was accepted")
	}
}
