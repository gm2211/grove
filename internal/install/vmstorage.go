package install

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"

	"github.com/gm2211/grove/internal/config"
)

// Where a worker Mac keeps its VMs and their images: ~/.tart, or the folder `grove worker storage`
// recorded as worker.vmStorage in config.yaml, such as one on an external drive. Everything that
// runs the worker's Tart goes through the Grove Tart shim, so the shim alone carries the folder
// (TART_HOME).
//
// A chosen folder that is missing (the drive is unplugged, or not mounted yet after a reboot) or
// that can't be written is refused, never created and never replaced by ~/.tart: VMs would quietly
// fill the disk they were moved off. The wrapper asks the shim at every start and exits, so the Mac
// takes no work, and launchd's next try finds the drive once it is back.

// vmStorageCheckArg is the shim's own subcommand for that question; tart has none of that name.
const vmStorageCheckArg = "grove-storage"

// vmStorageStateName is the file that check leaves its answer in: "ok", "missing" or "denied".
// `grove doctor` reads it, because macOS can let a terminal use a removable drive and refuse a
// daemon, so doctor's own look proves nothing.
const vmStorageStateName = "vm-storage-state"

func vmStorageStatePath(opts Options) string {
	return filepath.Join(opts.ConfigDir(), vmStorageStateName)
}

// VMStorage is the folder chosen for this Mac's VMs, "" for the default. A config.yaml that can't
// be read, or that names something that is not a plain absolute path, is an error.
func VMStorage(opts Options) (string, error) {
	path := configFilePath(opts)
	cfg, err := config.LoadFrom(path)
	if errors.Is(err, config.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read %s to learn where this Mac keeps its VMs: %w", path, err)
	}
	dir := cfg.Worker.VMStorage
	if dir == "" {
		return "", nil
	}
	if err := validVMStoragePath(dir); err != nil {
		return "", fmt.Errorf("worker.vmStorage in %s: %w", path, err)
	}
	return dir, nil
}

func validVMStoragePath(dir string) error {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
		return fmt.Errorf("%q is not a plain absolute folder path", dir)
	}
	if strings.ContainsFunc(dir, unicode.IsControl) {
		return fmt.Errorf("%q has a control character in it", dir)
	}
	return nil
}

// TartHome is the folder Tart uses on this worker.
func TartHome(opts Options) string {
	if dir, err := VMStorage(opts); err == nil && dir != "" {
		return dir
	}
	return defaultTartHome(opts)
}

func defaultTartHome(opts Options) string { return filepath.Join(opts.homeDir(), ".tart") }

// vmStorageShim is the shim's part: refuse without the chosen folder, hand it to tart, and answer
// the wrapper's check.
func vmStorageShim(opts Options) string {
	dir, err := VMStorage(opts)
	if err != nil {
		dir = "" // writeGroveTartShim refuses to write this text
	}
	return fmt.Sprintf(`grove_vms=%s
grove_state=%s
if [ -n "$grove_vms" ]; then
  if [ ! -d "$grove_vms" ]; then
    [ "${1:-}" != %[3]s ] || printf 'missing\n' 2>/dev/null >"$grove_state" || true
    echo "grove: the folder for this Mac's VMs, $grove_vms, is missing; connect its drive" >&2
    exit 78
  fi
  TART_HOME=$grove_vms
  export TART_HOME
fi
if [ "${1:-}" = %[3]s ]; then
  if [ -n "$grove_vms" ]; then
    grove_probe="$grove_vms/.grove-write-test.$$"
    if ! (: >"$grove_probe") 2>/dev/null; then
      printf 'denied\n' 2>/dev/null >"$grove_state" || true
      echo "grove: can't write to the folder for this Mac's VMs, $grove_vms" >&2
      exit 78
    fi
    rm -f "$grove_probe"
  fi
  printf 'ok\n' 2>/dev/null >"$grove_state" || true
  exit 0
fi
`, shQuote(dir), shQuote(vmStorageStatePath(opts)), vmStorageCheckArg)
}

// checkVMStorage is the doctor's row for a chosen folder; nil when VMs are in the default place.
func checkVMStorage(opts Options) *CheckResult {
	const name = "vm-storage"
	dir, err := VMStorage(opts)
	if err != nil {
		return &CheckResult{Name: name, Detail: err.Error(), Person: true,
			Remediation: "`grove worker storage <folder>`, or `grove worker storage default`"}
	}
	if dir == "" {
		return nil
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return &CheckResult{Name: name, Detail: dir + " is missing, so this Mac takes no work", Person: true,
			Remediation: "connect the drive; the worker starts by itself. To stop using it: `grove worker storage default`"}
	}
	if b, _ := os.ReadFile(vmStorageStatePath(opts)); strings.TrimSpace(string(b)) == "denied" {
		return &CheckResult{Name: name, Detail: "the worker can't write to " + dir + ", so this Mac takes no work", Person: true,
			Remediation: "check the folder's owner; if this account can write there itself, macOS is refusing the background worker: " +
				"allow it under System Settings > Privacy & Security > Full Disk Access"}
	}
	return &CheckResult{Name: name, OK: true, Detail: "VMs are kept in " + dir}
}

// PrepareVMStorage checks that dir can hold this Mac's VMs, making the folder itself but never one
// above it, and returns the path to record. APFS is required: Tart clones an image for every VM,
// which APFS does without copying, while another format would write out the whole disk each time.
func PrepareVMStorage(ctx context.Context, r Runner, dir string) (string, error) {
	dir = filepath.Clean(dir)
	if err := validVMStoragePath(dir); err != nil {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(dir))
	if err != nil {
		return "", fmt.Errorf("the folder above %s: %w (is the drive connected?)", dir, err)
	}
	dir = filepath.Join(parent, filepath.Base(dir))
	if err := validVMStoragePath(dir); err != nil {
		return "", err
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok || int(st.Uid) != os.Getuid() {
		return "", fmt.Errorf("%s is not a folder this user owns; name a new folder on that drive, e.g. %s", dir, filepath.Join(dir, "grove-vms"))
	}
	f, err := os.CreateTemp(dir, ".grove-write-test.")
	if err != nil {
		return "", err
	}
	f.Close()
	if err := os.Remove(f.Name()); err != nil {
		return "", err
	}
	stdout, _, err := r.Run(ctx, "/bin/df", "-P", dir)
	if err != nil {
		return "", fmt.Errorf("find the volume %s is on: %w", dir, err)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	device, _, _ := strings.Cut(lines[len(lines)-1], " ")
	stdout, _, err = r.Run(ctx, "/usr/sbin/diskutil", "info", device)
	if err != nil {
		return "", fmt.Errorf("read the format of %s (%s): %w", dir, device, err)
	}
	if !diskIsAPFS(stdout) {
		return "", fmt.Errorf("%s is not on an APFS volume; erase the drive as APFS in Disk Utility first (that deletes what is on it)", dir)
	}
	return dir, nil
}

func diskIsAPFS(info string) bool {
	for line := range strings.Lines(info) {
		if k, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(k) == "Type (Bundle)" {
			return strings.TrimSpace(v) == "apfs"
		}
	}
	return false
}

// LocalVMs lists the VMs of the worker's Tart: how many run, and those that are nobody's job VM
// (any name Orchard didn't give), which stay behind when the folder changes.
func LocalVMs(ctx context.Context, r Runner, opts Options) (running int, own []string, err error) {
	stdout, stderr, err := r.Run(ctx, groveTartShimPath(opts), "list", "--source", "local", "--format", "json")
	if err != nil {
		return 0, nil, fmt.Errorf("list this Mac's VMs: %w %s", err, strings.TrimSpace(stderr))
	}
	var vms []tartVM
	if err := json.Unmarshal([]byte(stdout), &vms); err != nil {
		return 0, nil, fmt.Errorf("parse tart list output: %w", err)
	}
	for _, vm := range vms {
		if vm.Running {
			running++
		}
		if !strings.HasPrefix(vm.Name, "orchard-") {
			own = append(own, vm.Name)
		}
	}
	return running, own, nil
}

// SetVMStorage records dir ("" for the default), rewrites the shim for it and restarts the worker.
// The caller has made sure no VM runs. When the shim can't be written the old setting is put back.
func SetVMStorage(ctx context.Context, r Runner, opts Options, dir string) error {
	path := configFilePath(opts)
	cfg, err := config.LoadFrom(path)
	if errors.Is(err, config.ErrNotFound) {
		cfg = &config.Config{}
	} else if err != nil {
		return err
	}
	old := cfg.Worker.VMStorage
	cfg.Worker.VMStorage = dir
	if err := config.Save(path, cfg); err != nil {
		return err
	}
	if err := writeGroveTartShim(opts); err != nil {
		cfg.Worker.VMStorage = old
		return errors.Join(err, config.Save(path, cfg))
	}
	_ = os.Remove(vmStorageStatePath(opts)) // the restarted worker writes a fresh answer
	restartDaemon(ctx, r, orchardWorkerLabel)
	return nil
}

// VMStorageState is the worker's own answer at its last start, "" before it has given one.
func VMStorageState(opts Options) string {
	b, _ := os.ReadFile(vmStorageStatePath(opts))
	return strings.TrimSpace(string(b))
}

// ClearVMStorageCache deletes the cached images in home, a folder the worker no longer uses. They
// are pulled again into the new one. A VM is never deleted.
func ClearVMStorageCache(ctx context.Context, r Runner, opts Options, home string) error {
	_, stderr, err := r.Run(ctx, "/usr/bin/env", "TART_HOME="+home, groveTartExecutable(opts), "prune", "--entries", "caches", "--older-than", "0")
	if err != nil {
		return fmt.Errorf("%w %s", err, strings.TrimSpace(stderr))
	}
	return nil
}
