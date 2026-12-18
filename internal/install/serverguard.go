package install

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"io"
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

// RefusedVersion is the release the guard went back from, or "".
func RefusedVersion(cfgDir string) string {
	b, err := os.ReadFile(filepath.Join(ServerGuardDir(cfgDir), "refused"))
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.TrimSpace(string(b)), "v")
}

// KeepLastGood records the grove at exe as the one to go back to. The caller has been running as
// version long enough to know it stays up; a binary that changed underneath it meanwhile is not the
// one it knows, and is left out.
func KeepLastGood(ctx context.Context, r Runner, cfgDir, exe, version string) error {
	if on, err := InstalledGroveVersion(ctx, r, exe); err != nil || on != strings.TrimPrefix(version, "v") {
		return fmt.Errorf("the grove on disk is not the running %s", version)
	}
	dir := ServerGuardDir(cfgDir)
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
