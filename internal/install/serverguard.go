package install

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// The control plane runs under a guard (serverguard.sh), which launchd or systemd starts in place
// of `grove serve`. When grove crashes three times in a row right after starting, the guard puts
// back the last grove that stayed up here: one step, only from this machine's own copy, and only
// when that copy still has the digest recorded for it. On 2026-12-16 a new version could not start
// and launchd restarted it for almost three hours.

//go:embed serverguard.sh
var serverGuardScript string

func serverGuardPath(cfgDir string) string { return filepath.Join(cfgDir, "server-guard.sh") }

// ServerGuardDir holds what the guard keeps: the last good grove, its digest, and the version that
// was refused.
func ServerGuardDir(cfgDir string) string { return filepath.Join(cfgDir, "server-guard") }

// WorkerGuardDir holds the same for this machine's worker (GoBack). Apart from the control plane's:
// on a machine that is both, each has proven its own version.
func WorkerGuardDir(cfgDir string) string { return filepath.Join(cfgDir, "worker-guard") }

// RefusedVersion is the release that was gone back from, as kept in guard directory dir, or "".
func RefusedVersion(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, "refused"))
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.TrimSpace(string(b)), "v")
}

// OldestSafe is the oldest grove a machine may go back to from this one. It is part of the release,
// so it is covered by the release's build provenance, and no control plane can change it. Raise it
// in the release that fixes a hole, to the first version without the hole; never lower it. The
// first is the release after v0.1.107, whose jobs could not run at all.
const OldestSafe = "0.1.108"

// BelowOldestSafe says whether version is older than OldestSafe, or no version at all.
func BelowOldestSafe(version string) bool { return belowFloor(version, OldestSafe) }

func belowFloor(version, floor string) bool {
	_, ok := parseVersion(version)
	return !ok || NewerVersion(floor, version)
}

// ErrNothingToGoBackTo is GoBack's answer when dir keeps no older grove.
var ErrNothingToGoBackTo = errors.New("no earlier grove that worked is kept here")

// GoBack puts the last good grove kept in dir in place of exe, which runs version, and records
// version as refused first, so the updater never brings it back. One step, only to a copy this
// machine made and whose digest still matches, and never to the same or a newer version: a version
// that ever worked here is itself the one kept.
func GoBack(ctx context.Context, r Runner, dir, exe, version string) (string, error) {
	good := filepath.Join(dir, "last-good")
	b, err := os.ReadFile(good)
	if errors.Is(err, fs.ErrNotExist) {
		return "", ErrNothingToGoBackTo
	} else if err != nil {
		return "", err
	}
	want, err := os.ReadFile(good + ".sha256")
	if sum := sha256.Sum256(b); err != nil || hex.EncodeToString(sum[:]) != strings.TrimSpace(string(want)) {
		return "", errors.New("the kept grove is not the one that was recorded; not using it")
	}
	old, err := InstalledGroveVersion(ctx, r, good)
	if err != nil {
		return "", err
	}
	if !NewerVersion(version, old) {
		return "", ErrNothingToGoBackTo
	}
	if BelowOldestSafe(old) {
		return "", fmt.Errorf("the kept grove %s is older than %s, the oldest this one allows; staying on %s", old, OldestSafe, version)
	}
	if err := os.WriteFile(filepath.Join(dir, "refused"), []byte(strings.TrimPrefix(version, "v")+"\n"), 0o600); err != nil {
		return "", err
	}
	staged := exe + ".goback"
	defer os.Remove(staged)
	if err := os.WriteFile(staged, b, 0o755); err != nil {
		return "", err
	}
	return old, os.Rename(staged, exe)
}

// KeepLastGood records the grove at exe in guard directory dir as the one to go back to. The caller has been running as
// version long enough to know it stays up; a binary that changed underneath it meanwhile is not the
// one it knows, and is left out.
func KeepLastGood(ctx context.Context, r Runner, dir, exe, version string) error {
	if on, err := InstalledGroveVersion(ctx, r, exe); err != nil || on != strings.TrimPrefix(version, "v") {
		return fmt.Errorf("the grove on disk is not the running %s", version)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	src, err := os.Open(exe)
	if err != nil {
		return err
	}
	defer src.Close()
	tmp, err := os.CreateTemp(dir, ".last-good-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(tmp, h), src)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o700); err != nil {
		return err
	}
	// Between these two the digest doesn't match, and the guard then uses neither.
	if err := os.Rename(tmp.Name(), filepath.Join(dir, "last-good")); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "last-good.sha256"), []byte(hex.EncodeToString(h.Sum(nil))+"\n"), 0o600)
}
