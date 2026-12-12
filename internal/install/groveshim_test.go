package install

import (
	"bytes"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func shimEnv(t *testing.T) (dir string, me *user.User) {
	t.Helper()
	dir = t.TempDir()
	old, oldOK := groveShimPath, rootHelperOwnerOK
	t.Cleanup(func() { groveShimPath, rootHelperOwnerOK = old, oldOK })
	groveShimPath = filepath.Join(dir, "bin", "grove")
	uid := os.Getuid()
	rootHelperOwnerOK = func(st *syscall.Stat_t) bool { return int(st.Uid) == uid }
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	return dir, me
}

// The worker account runs its own grove directly; everyone else, root included, only as the
// worker account, through sudo -u, never as themselves.
func TestGroveShim_RunsTheWorkersGroveOnlyAsTheWorker(t *testing.T) {
	_, me := shimEnv(t)
	s := renderGroveShim(me, "/opt/homebrew/bin/grove")
	for _, want := range []string{
		groveShimMarker,
		"u=" + shQuote(me.Username) + "\n",
		"g=" + shQuote(filepath.Join(me.HomeDir, ".local", "bin", "grove")) + "\n",
		`[ -x "$g" ] || g='/opt/homebrew/bin/grove'`,
		`exec /usr/bin/sudo -u "$u" -H -- "$g" "$@"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("shim lacks %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "sudo -u root") || strings.Contains(s, "sudo -- ") || strings.Count(s, "exec ") != 2 {
		t.Errorf("shim may run the worker's grove as someone else:\n%s", s)
	}
	if strings.Contains(renderGroveShim(me, groveShimPath), "|| g=") {
		t.Error("shim falls back to itself")
	}
}

// Run for real as the worker account: the shim execs the worker's grove with the arguments intact.
func TestGroveShim_ExecsTheWorkersGrove(t *testing.T) {
	dir, me := shimEnv(t)
	fake := filepath.Join(dir, "fake-grove")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nprintf '%s|' \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	u := *me
	u.HomeDir = filepath.Join(dir, "home") // no own copy there: the fallback runs
	shim := filepath.Join(dir, "shim")
	if err := os.WriteFile(shim, []byte(renderGroveShim(&u, fake)), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(shim, "doctor", "--fix", "a b").CombinedOutput()
	if err != nil || string(out) != "doctor|--fix|a b|" {
		t.Fatalf("shim ran %q, %v", out, err)
	}
	u.HomeDir = filepath.Join(dir, "nowhere")
	if err := os.WriteFile(shim, []byte(renderGroveShim(&u, "")), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(shim).CombinedOutput(); err == nil || !strings.Contains(string(out), "has no grove") {
		t.Fatalf("no grove: %q, %v", out, err)
	}
}

func TestInstallGroveShim(t *testing.T) {
	_, me := shimEnv(t)
	var out bytes.Buffer
	if err := installGroveShim(me, "", &out); err != nil {
		t.Fatal(err)
	}
	if !GroveShimServes(me.Username) || GroveShimServes(me.Username+"x") {
		t.Fatalf("serves: %s", out.String())
	}
	fi, _ := os.Stat(groveShimPath)
	if fi.Mode().Perm() != 0o755 {
		t.Fatalf("mode %v", fi.Mode())
	}
	// Re-running with another fallback updates grove's own shim.
	if err := installGroveShim(me, "/opt/homebrew/bin/grove", &out); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(groveShimPath); !strings.Contains(string(b), "/opt/homebrew/bin/grove") {
		t.Fatal("own shim not updated")
	}
	// Someone else's grove at that path is left alone.
	_ = os.WriteFile(groveShimPath, []byte("brew's grove"), 0o755)
	out.Reset()
	if err := installGroveShim(me, "", &out); err != nil || !strings.Contains(out.String(), "Leaving") {
		t.Fatalf("%v %s", err, out.String())
	}
	if b, _ := os.ReadFile(groveShimPath); string(b) != "brew's grove" {
		t.Fatal("replaced another grove")
	}
}

func TestInstallGroveShim_RefusesADirectoryOthersCanChange(t *testing.T) {
	_, me := shimEnv(t)
	dir := filepath.Dir(groveShimPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	rootHelperOwnerOK = func(*syscall.Stat_t) bool { return false }
	var out bytes.Buffer
	if err := installGroveShim(me, "", &out); err != nil || !strings.Contains(out.String(), "only root can change") {
		t.Fatalf("%v %s", err, out.String())
	}
	if _, err := os.Stat(groveShimPath); err == nil {
		t.Fatal("wrote into a directory root doesn't control")
	}
}
