package install

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The disk guard keeps what grove's own long-running processes leave on a host from growing
// without bound. `grove serve` and every worker's broker run it (DiskGuard.Run):
//
//   - Logs. launchd appends a daemon's stdout and stderr to a file forever and never rotates it,
//     so every *.log in grove's log directories that passes LogMax is cut back to its last LogKeep
//     bytes, in place (CapLogs). On Linux the units log to the journal, which journald bounds.
//   - Old binaries. Every self-update keeps the binary it replaced as grove.<version>.bak, and
//     grove releases often, so only the newest BackupKeep of them stay (PruneUpdateBackups).
//   - Tart's image cache. Tart only frees cache space when a pull needs it, so a worker Mac's
//     disk fills up with every image version it ever pulled before Tart lets one go, and a
//     running VM's disk then has nothing left to grow into. Cached images and IPSWs that no clone
//     touched in TartPruneDays are removed (`tart prune --entries caches --older-than`), through
//     the Grove Tart shim by absolute path. A running VM is a clone and never depends on the cache.
//
// Everything is best effort and only ever touches regular files this user owns.
const (
	DefaultLogMax        = 64 << 20
	DefaultLogKeep       = 8 << 20
	DefaultBackupKeep    = 2
	DefaultTartPruneDays = 7
	diskGuardInterval    = 30 * time.Minute
	tartPruneTimeout     = 10 * time.Minute
)

// DiskGuard is one process's disk housekeeping.
type DiskGuard struct {
	Runner Runner
	// LogDirs are scanned for *.log files to cap.
	LogDirs []string
	// Binaries are the grove executables whose <path>.<version>.bak siblings are pruned.
	Binaries []string
	// TartBin is the Grove Tart shim; "" (not a worker Mac) skips the cache prune.
	TartBin string

	LogMax, LogKeep int64
	BackupKeep      int
	TartPruneDays   int
}

// WorkerDiskGuard is the broker's guard on a worker Mac: this user's log directory, the daemons'
// log directory the root helper made for this user, this user's grove binaries and, when the
// Grove Tart shim is installed, Tart's cache.
func WorkerDiskGuard(r Runner, opts Options) *DiskGuard {
	g := ServeDiskGuard(r, opts)
	if u, err := user.Current(); err == nil && u.Username != "" {
		g.LogDirs = append(g.LogDirs, filepath.Join(rootHelperLogRoot, u.Username))
	}
	if shim := GroveTartPath(opts); userOwnedRegularFile(shim, os.Getuid()) {
		g.TartBin = shim
	}
	return g
}

// ServeDiskGuard is grove serve's guard: this user's log directory and grove binaries.
func ServeDiskGuard(r Runner, opts Options) *DiskGuard {
	bins := []string{UserGroveBin(opts)}
	if exe, err := os.Executable(); err == nil {
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			exe = real
		}
		if !slices.Contains(bins, exe) {
			bins = append(bins, exe)
		}
	}
	return &DiskGuard{Runner: r, LogDirs: []string{opts.LogDir()}, Binaries: bins}
}

func (g *DiskGuard) withDefaults() DiskGuard {
	c := *g
	if c.LogMax <= 0 {
		c.LogMax = DefaultLogMax
	}
	if c.LogKeep <= 0 || c.LogKeep >= c.LogMax {
		c.LogKeep = min(DefaultLogKeep, c.LogMax/2)
	}
	if c.BackupKeep <= 0 {
		c.BackupKeep = DefaultBackupKeep
	}
	if c.TartPruneDays <= 0 {
		c.TartPruneDays = DefaultTartPruneDays
	}
	return c
}

// Run runs Once now and then every 30 minutes until ctx ends.
func (g *DiskGuard) Run(ctx context.Context) {
	t := time.NewTicker(diskGuardInterval)
	defer t.Stop()
	for {
		g.Once(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Once does one round of housekeeping and logs what it freed.
func (g *DiskGuard) Once(ctx context.Context) {
	c := g.withDefaults()
	for _, dir := range c.LogDirs {
		for _, name := range CapLogs(dir, c.LogMax, c.LogKeep) {
			slog.Info("disk guard: trimmed a log", "file", name)
		}
	}
	for _, bin := range c.Binaries {
		for _, name := range PruneUpdateBackups(bin, c.BackupKeep) {
			slog.Info("disk guard: removed an old grove binary", "file", name)
		}
	}
	if c.TartBin != "" && c.Runner != nil {
		if err := PruneTartCache(ctx, c.Runner, c.TartBin, c.TartPruneDays); err != nil {
			slog.Warn("disk guard: tart cache prune failed", "err", err)
		}
	}
}

// trimMarker starts a log that CapLogs cut back.
const trimMarker = "--- grove trimmed this log to its last %d bytes at %s ---\n"

// CapLogs cuts every *.log directly in dir that is larger than max back to (about) its last keep
// bytes, starting at a line boundary, and returns the paths it trimmed. Only regular files this
// user owns are touched, never through a symlink. The file is rewritten in place (read the tail,
// truncate, append the tail), so a daemon that holds it open in append mode, as launchd's
// StandardOutPath does, carries on writing at its new end.
func CapLogs(dir string, max, keep int64) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var trimmed []string
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".log") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		ok, err := capLog(path, max, keep, time.Now())
		if err != nil {
			slog.Warn("disk guard: trimming a log failed", "file", path, "err", err)
			continue
		}
		if ok {
			trimmed = append(trimmed, path)
		}
	}
	return trimmed
}

func capLog(path string, max, keep int64, now time.Time) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !ok || int(st.Uid) != os.Getuid() {
		return false, nil
	}
	size := info.Size()
	if size <= max {
		return false, nil
	}
	tail := make([]byte, keep)
	n, err := f.ReadAt(tail, size-keep)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	tail = tail[:n]
	if i := bytes.IndexByte(tail, '\n'); i >= 0 && i < len(tail)-1 {
		tail = tail[i+1:]
	}
	if err := f.Truncate(0); err != nil {
		return false, err
	}
	head := fmt.Sprintf(trimMarker, len(tail), now.UTC().Format(time.RFC3339))
	if _, err := f.Write(append([]byte(head), tail...)); err != nil {
		return true, err
	}
	return true, nil
}

// PruneUpdateBackups removes all but the newest keep of exe's self-update backups
// (<exe>.<X.Y.Z>.bak, see SelfUpdate) and returns the paths it removed. Only regular files this
// user owns are removed; a name that isn't a release version is left alone.
func PruneUpdateBackups(exe string, keep int) []string {
	dir, base := filepath.Split(exe)
	entries, err := os.ReadDir(filepath.Clean(dir))
	if err != nil {
		return nil
	}
	type backup struct {
		path string
		v    [3]int
	}
	var found []backup
	for _, e := range entries {
		name := e.Name()
		v, ok := strings.CutPrefix(name, base+".")
		if !ok {
			continue
		}
		v, ok = strings.CutSuffix(v, ".bak")
		if !ok {
			continue
		}
		ver, ok := parseVersion(v)
		if !ok || strings.HasPrefix(v, "v") {
			continue
		}
		path := filepath.Join(dir, name)
		if !userOwnedRegularFile(path, os.Getuid()) {
			continue
		}
		found = append(found, backup{path: path, v: ver})
	}
	slices.SortFunc(found, func(a, b backup) int { return compareVersions(b.v, a.v) })
	var removed []string
	for _, b := range found[min(keep, len(found)):] {
		if err := os.Remove(b.path); err != nil {
			slog.Warn("disk guard: removing an old grove binary failed", "file", b.path, "err", err)
			continue
		}
		removed = append(removed, b.path)
	}
	return removed
}

func compareVersions(a, b [3]int) int {
	for i := range a {
		if a[i] != b[i] {
			return a[i] - b[i]
		}
	}
	return 0
}

// PruneTartCache removes Tart's cached OCI images and IPSWs that no clone opened in the last days
// days. It never touches a VM (--entries caches).
func PruneTartCache(ctx context.Context, r Runner, tartBin string, days int) error {
	ctx, cancel := context.WithTimeout(ctx, tartPruneTimeout)
	defer cancel()
	_, stderr, err := r.Run(ctx, tartBin, "prune", "--entries", "caches", "--older-than", strconv.Itoa(days))
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr))
	}
	return nil
}
