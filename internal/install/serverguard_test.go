package install

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// guardWorld is a guard with real files: an installed grove, and a kept one.
type guardWorld struct {
	t            *testing.T
	cfg, bin, sh string
}

// fakeGrove is a grove of that version whose `serve` runs body.
func fakeGrove(version, body string) string {
	return fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = --version ]; then echo grove version %s; exit; fi\nif [ \"$1\" = may-go-back-to ]; then exit 0; fi\n%s\n", version, body)
}

func newGuardWorld(t *testing.T) *guardWorld {
	dir := t.TempDir()
	w := &guardWorld{t: t, cfg: filepath.Join(dir, "cfg"), bin: filepath.Join(dir, "grove"), sh: filepath.Join(dir, "guard.sh")}
	w.write(w.sh, serverGuardScript)
	return w
}

func (w *guardWorld) write(path, text string) {
	w.t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
		w.t.Fatal(err)
	}
}

func (w *guardWorld) keep(version string) {
	w.t.Helper()
	if err := KeepLastGood(context.Background(), ExecRunner{}, ServerGuardDir(w.cfg), w.bin, version); err != nil {
		w.t.Fatal(err)
	}
}

func (w *guardWorld) run(env ...string) string {
	c := exec.Command("/bin/sh", w.sh, w.bin, ServerGuardDir(w.cfg))
	c.Env = append(os.Environ(), env...)
	out, _ := c.CombinedOutput()
	return string(out)
}

func (w *guardWorld) version() string {
	v, err := InstalledGroveVersion(context.Background(), ExecRunner{}, w.bin)
	if err != nil {
		w.t.Fatal(err)
	}
	return v
}

func TestServerGuard_GoesBackAfterThreeCrashes(t *testing.T) {
	w := newGuardWorld(t)
	w.write(w.bin, fakeGrove("0.2.8", "exit 0"))
	w.keep("0.2.8")
	w.write(w.bin, fakeGrove("0.2.9", "exit 1"))
	for i := 1; i <= 2; i++ {
		w.run()
		if got := w.version(); got != "0.2.9" {
			t.Fatalf("went back after %d crashes", i)
		}
	}
	if out := w.run(); !strings.Contains(out, "went back to 0.2.8") || w.version() != "0.2.8" {
		t.Fatalf("version %s after three crashes: %s", w.version(), out)
	}
	if got := RefusedVersion(ServerGuardDir(w.cfg)); got != "0.2.9" {
		t.Fatalf("refused = %q", got)
	}
}

// Ending to restart onto an update, or after a good while, is no crash.
func TestServerGuard_OnlyQuickCrashesInARowCount(t *testing.T) {
	for name, c := range map[string]struct{ body, env string }{
		"restart for an update": {"kill -TERM $$", "X=1"},
		"stayed up first":       {"exit 1", "GROVE_GUARD_UP_SECONDS=0"},
	} {
		w := newGuardWorld(t)
		w.write(w.bin, fakeGrove("0.2.8", "exit 0"))
		w.keep("0.2.8")
		w.write(w.bin, fakeGrove("0.2.9", "exit 1"))
		w.run()
		w.run()
		w.write(w.bin, fakeGrove("0.2.9", c.body))
		w.run(c.env)
		w.write(w.bin, fakeGrove("0.2.9", "exit 1"))
		w.run()
		w.run()
		if got := w.version(); got != "0.2.9" {
			t.Errorf("%s: went back to %s", name, got)
		}
	}
}

// Going back is one step to a copy this machine recorded: never a changed copy, never itself.
func TestServerGuard_UsesOnlyTheRecordedCopy(t *testing.T) {
	for name, spoil := range map[string]func(*guardWorld){
		"changed copy": func(w *guardWorld) {
			w.write(filepath.Join(ServerGuardDir(w.cfg), "last-good"), fakeGrove("0.2.7", "exit 0"))
		},
		"no copy":      func(w *guardWorld) { os.Remove(filepath.Join(ServerGuardDir(w.cfg), "last-good")) },
		"same version": func(w *guardWorld) { w.write(w.bin, fakeGrove("0.2.8", "exit 1")) },
	} {
		w := newGuardWorld(t)
		w.write(w.bin, fakeGrove("0.2.8", "exit 0"))
		w.keep("0.2.8")
		w.write(w.bin, fakeGrove("0.2.9", "exit 1"))
		spoil(w)
		before := w.version()
		for range 4 {
			w.run()
		}
		if got := w.version(); got != before || RefusedVersion(ServerGuardDir(w.cfg)) != "" {
			t.Errorf("%s: version %s, refused %q", name, got, RefusedVersion(ServerGuardDir(w.cfg)))
		}
	}
}

// A stop reaches grove, and the guard waits for it to finish.
func TestServerGuard_PassesAStopOn(t *testing.T) {
	w := newGuardWorld(t)
	done := filepath.Join(filepath.Dir(w.bin), "stopped")
	ready := filepath.Join(filepath.Dir(w.bin), "ready")
	w.write(w.bin, fakeGrove("0.2.9", fmt.Sprintf("trap 'sleep 0.3; touch %s; exit 0' TERM\ntouch %s\nwhile :; do sleep 0.05; done", done, ready)))
	script := fmt.Sprintf("/bin/sh %s %s %s & g=$!; while [ ! -e %s ]; do sleep 0.05; done; kill -TERM $g; wait $g", w.sh, w.bin, ServerGuardDir(w.cfg), ready)
	if out, err := exec.Command("/bin/sh", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if _, err := os.Stat(done); err != nil {
		t.Fatal("the guard ended before grove did")
	}
}

func TestKeepLastGood_LeavesOutABinaryThatChangedUnderneath(t *testing.T) {
	w := newGuardWorld(t)
	w.write(w.bin, fakeGrove("0.2.9", "exit 0"))
	if err := KeepLastGood(context.Background(), ExecRunner{}, ServerGuardDir(w.cfg), w.bin, "0.2.8"); err == nil {
		t.Fatal("kept a version that is not the one running")
	}
}

func TestGoBack_OneStepToTheRecordedCopy(t *testing.T) {
	w := newGuardWorld(t)
	dir := ServerGuardDir(w.cfg)
	back := func(version string) (string, error) {
		return GoBack(context.Background(), ExecRunner{}, dir, w.bin, version)
	}
	w.write(w.bin, fakeGrove("0.2.8", "exit 0"))
	if _, err := back("0.2.8"); !errors.Is(err, ErrNothingToGoBackTo) {
		t.Fatalf("nothing kept: %v", err)
	}
	w.keep("0.2.8")
	if _, err := back("0.2.8"); !errors.Is(err, ErrNothingToGoBackTo) || RefusedVersion(dir) != "" {
		t.Fatalf("a version that worked here was gone back from: %v", err)
	}
	w.write(w.bin, fakeGrove("0.2.9", "exit 0"))
	if old, err := back("0.2.9"); err != nil || old != "0.2.8" || w.version() != "0.2.8" || RefusedVersion(dir) != "0.2.9" {
		t.Fatalf("went back to %q (%v), runs %s, refused %q", old, err, w.version(), RefusedVersion(dir))
	}
	if _, err := back("0.2.8"); !errors.Is(err, ErrNothingToGoBackTo) {
		t.Fatalf("a second step back: %v", err)
	}
	w.write(w.bin, fakeGrove("0.2.10", "exit 0"))
	w.write(filepath.Join(dir, "last-good"), fakeGrove("0.2.7", "exit 0"))
	if _, err := back("0.2.10"); err == nil || w.version() != "0.2.10" {
		t.Fatalf("used a changed copy: %v", err)
	}
}

func TestGoingBack_StopsAtTheOldestSafeVersion(t *testing.T) {
	for v, below := range map[string]bool{"1.4.9": true, "1.5.0": false, "1.10.0": false, "v1.5.1": false, "": true, "dev": true} {
		if got := belowFloor(v, "1.5.0"); got != below {
			t.Errorf("%q below 1.5.0 = %t", v, got)
		}
	}
	const unsafe = "0.1.100"
	w := newGuardWorld(t)
	dir := ServerGuardDir(w.cfg)
	w.write(w.bin, fakeGrove(unsafe, "exit 0"))
	w.keep(unsafe)
	w.write(w.bin, strings.Replace(fakeGrove("0.2.0", "exit 1"), "then exit 0", "then exit 3", 1))
	if _, err := GoBack(context.Background(), ExecRunner{}, dir, w.bin, "0.2.0"); err == nil || !strings.Contains(err.Error(), OldestSafe) {
		t.Fatalf("a worker went below the floor: %v", err)
	}
	var out string
	for range 4 {
		out += w.run()
	}
	if w.version() != "0.2.0" || RefusedVersion(dir) != "" || !strings.Contains(out, "not going back") {
		t.Fatalf("the control plane went below the floor: runs %s\n%s", w.version(), out)
	}
}
