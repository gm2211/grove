package install

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewerVersion(t *testing.T) {
	for _, c := range []struct {
		candidate, current string
		want               bool
	}{
		{"v0.1.44", "0.1.43", true},
		{"0.2.0", "v0.1.99", true},
		{"v0.1.43", "0.1.43", false},
		{"v0.1.42", "0.1.43", false},
		{"v0.1.44", "dev", false},
		{"v0.1.44", "0.1.43-next", false},
		{"latest", "0.1.43", false},
	} {
		if got := NewerVersion(c.candidate, c.current); got != c.want {
			t.Errorf("NewerVersion(%q, %q) = %t, want %t", c.candidate, c.current, got, c.want)
		}
	}
}

func TestSelfUpdatable_RefusesHomebrew(t *testing.T) {
	for _, exe := range []string{
		"/opt/homebrew/Cellar/grove/0.1.43/bin/grove",
		"/usr/local/Cellar/grove/0.1.43/bin/grove",
		"/home/linuxbrew/.linuxbrew/Cellar/grove/0.1.43/bin/grove",
	} {
		err := SelfUpdatable(exe)
		if !errors.Is(err, ErrHomebrew) || !strings.Contains(err.Error(), "brew upgrade") {
			t.Errorf("SelfUpdatable(%s) = %v, want Homebrew's", exe, err)
		}
	}
}

// Security review L4: Homebrew is recognised by where it installs, not by a word in the path. A
// user named homebrew, or a directory called Cellar that holds no formula, owns its own grove.
func TestSelfUpdatable_APathThatOnlyMentionsHomebrewIsNotHomebrews(t *testing.T) {
	for _, dir := range []string{"homebrew", "linuxbrew", "Cellar", filepath.Join("homebrew", "bin")} {
		bin := filepath.Join(t.TempDir(), dir)
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		exe := filepath.Join(bin, "grove")
		if err := os.WriteFile(exe, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
		if InHomebrewCellar(exe) {
			t.Errorf("%s taken for a Homebrew formula's file", exe)
		}
		if err := SelfUpdatable(exe); err != nil {
			t.Errorf("SelfUpdatable(%s) = %v, want nil: this user owns it", exe, err)
		}
	}
}

// updateRunner plays curl, shasum, tar and the grove binaries of a self-update.
type updateRunner struct {
	Runner   // the methods a self-update never calls
	t        *testing.T
	sum      string // what the hash tool prints for the archive
	newVer   string // what the downloaded grove reports
	calls    []string
	exe      string
	replaced bool
	refuses  string // why the downloaded grove fails its preflight, or ""
}

func (u *updateRunner) Run(_ context.Context, name string, args ...string) (string, string, error) {
	u.calls = append(u.calls, name+" "+strings.Join(args, " "))
	switch {
	case name == "curl" && strings.HasSuffix(args[len(args)-1], "/checksums.txt"):
		return strings.Repeat("a", 64) + "  grove_darwin_arm64.tar.gz\n" + strings.Repeat("b", 64) + "  orchard_darwin_arm64.tar.gz\n", "", nil
	case name == "curl":
		return "", "", nil
	case name == "shasum" || name == "sha256sum":
		return u.sum + "  x\n", "", nil
	case name == "tar":
		dir := args[3]
		return "", "", os.WriteFile(filepath.Join(dir, "grove"), []byte("new"), 0o755)
	case name == "mv":
		u.replaced = true
		return "", "", os.Rename(args[1], args[2])
	case args[0] == "preflight":
		if u.refuses != "" {
			return "", u.refuses, errors.New("exit status 1")
		}
		return "", "", nil
	case name == u.exe:
		return "grove version 0.1.43\n", "", nil
	case strings.HasSuffix(name, "/grove"):
		return "grove version " + u.newVer + "\n", "", nil
	}
	return "", "", nil
}

func newUpdateRunner(t *testing.T) (*updateRunner, Options) {
	home := t.TempDir()
	exe := filepath.Join(home, "bin", "grove")
	if err := os.MkdirAll(filepath.Dir(exe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	return &updateRunner{t: t, sum: strings.Repeat("a", 64), newVer: "0.1.44", exe: exe},
		Options{Home: home, GOOS: "darwin", GOARCH: "arm64", GroveVersion: "0.1.43", provenanceVerify: provenanceFromMain}
}

func TestSelfUpdate_InstallsAVerifiedRelease(t *testing.T) {
	r, opts := newUpdateRunner(t)
	if err := SelfUpdate(context.Background(), r, opts, r.exe, "v0.1.44", io.Discard); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(r.exe); string(got) != "new" {
		t.Fatalf("binary not replaced: %q", got)
	}
	joined := strings.Join(r.calls, "\n")
	for _, want := range []string{
		"https://github.com/gm2211/grove/releases/download/v0.1.44/checksums.txt",
		"https://github.com/gm2211/grove/releases/download/v0.1.44/grove_darwin_arm64.tar.gz",
		"cp -pf " + r.exe + " " + r.exe + ".0.1.43.bak",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in\n%s", want, joined)
		}
	}
}

func TestSelfUpdate_RefusesABadChecksum(t *testing.T) {
	r, opts := newUpdateRunner(t)
	r.sum = strings.Repeat("c", 64)
	err := SelfUpdate(context.Background(), r, opts, r.exe, "v0.1.44", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") || r.replaced {
		t.Fatalf("err = %v, replaced = %t", err, r.replaced)
	}
	if got, _ := os.ReadFile(r.exe); string(got) != "old" {
		t.Fatalf("binary touched: %q", got)
	}
}

func TestSelfUpdate_RefusesABinaryOfAnotherVersion(t *testing.T) {
	r, opts := newUpdateRunner(t)
	r.newVer = "0.1.40"
	err := SelfUpdate(context.Background(), r, opts, r.exe, "v0.1.44", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "reports version") || r.replaced {
		t.Fatalf("err = %v, replaced = %t", err, r.replaced)
	}
}

// On 2026-12-16 a release that refused the fleet's fleet.yaml replaced one that ran it.
func TestSelfUpdate_KeepsTheOldGroveWhenTheNewOneRefusesTheSettings(t *testing.T) {
	r, opts := newUpdateRunner(t)
	r.refuses = `grove: invalid fleet: pool "linux": a sealed pool can't be elastic`
	err := SelfUpdate(context.Background(), r, opts, r.exe, "v0.1.44", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "can't be elastic") || r.replaced {
		t.Fatalf("err = %v, replaced = %t", err, r.replaced)
	}
	if got, _ := os.ReadFile(r.exe); string(got) != "old" {
		t.Fatalf("binary touched: %q", got)
	}
}

func TestUnattendedPath_PutsHomebrewFirstAndKeepsTheRest(t *testing.T) {
	got := UnattendedPath("/usr/bin:/bin:/opt/homebrew/bin", "/Users/argos")
	want := "/opt/homebrew/bin:/usr/local/bin:/home/linuxbrew/.linuxbrew/bin:/Users/argos/.local/bin:/usr/bin:/bin"
	if got != want {
		t.Fatalf("got %s\nwant %s", got, want)
	}
}

// Once this user has its own grove (what a requested update installs over a Homebrew grove it
// can't upgrade), the worker's daemons and agents are rendered to run it, not Homebrew's.
func TestGroveExecutablePrefersThisUsersOwnCopy(t *testing.T) {
	home := t.TempDir()
	opts := Options{Home: home, LookPath: func(string) (string, error) { return "/opt/homebrew/bin/grove", nil }}
	if got := groveExecutable(opts); got != "/opt/homebrew/bin/grove" {
		t.Fatalf("no own copy: %s", got)
	}
	dest, err := HomebrewTakeoverTarget(opts)
	if err != nil || dest != filepath.Join(home, ".local", "bin", "grove") {
		t.Fatalf("takeover target = %q, %v", dest, err)
	}
	if err := os.Symlink("/opt/homebrew/bin/grove", dest); err != nil {
		t.Fatal(err)
	}
	if got := groveExecutable(opts); got != "/opt/homebrew/bin/grove" {
		t.Fatalf("a symlink counted as this user's own copy: %s", got)
	}
	if _, err := HomebrewTakeoverTarget(opts); err == nil {
		t.Fatal("a symlink at the destination was accepted")
	}
	os.Remove(dest)
	if err := os.WriteFile(dest, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := groveExecutable(opts); got != dest {
		t.Fatalf("own copy not preferred: %s", got)
	}
}
