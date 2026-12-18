package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// releaseFixture is a throwaway origin with one commit on main and a clone of it holding the real
// release.sh. check.sh and next-release-tag.sh are stubs: checkExit is what the checks return, and
// the tag script offers v9.9.9 until origin has it.
func releaseFixture(t *testing.T, checkExit string) (clone, origin string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	script, err := os.ReadFile("release.sh")
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	origin, clone = filepath.Join(base, "origin.git"), filepath.Join(base, "clone")
	files := map[string]string{
		"scripts/release.sh": string(script),
		"scripts/check.sh":   "#!/usr/bin/env bash\nexit " + checkExit + "\n",
		".github/scripts/next-release-tag.sh": "#!/usr/bin/env bash\n" +
			"git rev-parse -q --verify refs/tags/v9.9.9 >/dev/null || echo tag=v9.9.9\n",
	}
	for name, body := range files {
		path := filepath.Join(clone, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, base, "init", "-q", "--bare", "-b", "main", origin)
	gitIn(t, clone, "init", "-q", "-b", "main")
	gitIn(t, clone, "add", "-A")
	gitIn(t, clone, "commit", "-q", "-m", "one")
	gitIn(t, clone, "remote", "add", "origin", origin)
	gitIn(t, clone, "push", "-q", "origin", "main")
	return clone, origin
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid",
		"-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func runRelease(clone string, args ...string) (string, error) {
	cmd := exec.Command("/bin/bash", append([]string{filepath.Join(clone, "scripts", "release.sh")}, args...)...)
	cmd.Dir = clone
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// refs lists everything origin holds, so a test can say the release changed nothing but one tag.
func refs(t *testing.T, origin string) string {
	return gitIn(t, origin, "for-each-ref", "--format=%(refname) %(objectname)")
}

func TestRelease_PushesOnlyTheTagAndOnlyAfterTheChecksPass(t *testing.T) {
	clone, origin := releaseFixture(t, "0")
	before, sha := refs(t, origin), gitIn(t, origin, "rev-parse", "refs/heads/main")
	if out, err := runRelease(clone); err != nil {
		t.Fatalf("release.sh: %v\n%s", err, out)
	}
	if got, want := refs(t, origin), before+"\nrefs/tags/v9.9.9 "+sha; got != want {
		t.Fatalf("origin after the release:\n%s\nwant:\n%s", got, want)
	}
	// A second run finds the tag there and does nothing.
	if out, err := runRelease(clone); err != nil || refs(t, origin) != before+"\nrefs/tags/v9.9.9 "+sha {
		t.Fatalf("second run: %v\n%s", err, out)
	}
}

func TestRelease_FailedChecksPushNothing(t *testing.T) {
	clone, origin := releaseFixture(t, "1")
	before := refs(t, origin)
	if out, err := runRelease(clone); err == nil {
		t.Fatalf("release.sh succeeded although the checks failed\n%s", out)
	}
	if got := refs(t, origin); got != before {
		t.Fatalf("origin changed after failed checks:\n%s", got)
	}
}

func TestRelease_DryRunPushesNothing(t *testing.T) {
	clone, origin := releaseFixture(t, "0")
	before := refs(t, origin)
	out, err := runRelease(clone, "--dry-run")
	if err != nil || !strings.Contains(out, "would push v9.9.9") {
		t.Fatalf("dry run: %v\n%s", err, out)
	}
	if got := refs(t, origin); got != before {
		t.Fatalf("origin changed after a dry run:\n%s", got)
	}
}
