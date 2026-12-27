package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// autoreleaseFixture is a clone whose origin/main is at a commit tagged v0.1.5, running the real
// .github/scripts/next-release-tag.sh. Without GH_TOKEN the script never asks GitHub about
// provenance, so only the commits decide.
func autoreleaseFixture(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	script, err := os.ReadFile("../.github/scripts/next-release-tag.sh")
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	origin, clone := filepath.Join(base, "origin.git"), filepath.Join(base, "clone")
	writeFile(t, clone, ".github/scripts/next-release-tag.sh", string(script))
	writeFile(t, clone, "internal/x.go", "package internal\n")
	writeFile(t, clone, "docs/README.md", "one\n")
	gitIn(t, base, "init", "-q", "--bare", "-b", "main", origin)
	gitIn(t, clone, "init", "-q", "-b", "main")
	gitIn(t, clone, "add", "-A")
	gitIn(t, clone, "commit", "-q", "-m", "one")
	gitIn(t, clone, "tag", "v0.1.5")
	gitIn(t, clone, "remote", "add", "origin", origin)
	gitIn(t, clone, "push", "-q", "origin", "main", "v0.1.5")
	return clone
}

func writeFile(t *testing.T, dir, name, body string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// commitAndPush commits one changed file and moves origin/main to it, returning the new commit.
func commitAndPush(t *testing.T, clone, name, body string) string {
	t.Helper()
	writeFile(t, clone, name, body)
	gitIn(t, clone, "add", "-A")
	gitIn(t, clone, "commit", "-q", "-m", "change "+name)
	gitIn(t, clone, "push", "-q", "origin", "main")
	gitIn(t, clone, "fetch", "-q", "origin")
	return gitIn(t, clone, "rev-parse", "HEAD")
}

func nextReleaseTag(t *testing.T, clone, sha string) string {
	t.Helper()
	cmd := exec.Command("/bin/bash", filepath.Join(clone, ".github", "scripts", "next-release-tag.sh"), sha)
	cmd.Dir = clone
	cmd.Env = append(os.Environ(), "GH_TOKEN=", "GITHUB_REPOSITORY=")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("next-release-tag.sh %s: %v", sha, err)
	}
	return strings.TrimSpace(string(out))
}

func TestAutorelease_ShippedChangeAtMainsTipRaisesThePatch(t *testing.T) {
	clone := autoreleaseFixture(t)
	sha := commitAndPush(t, clone, "internal/x.go", "package internal\n\nconst X = 1\n")
	if got := nextReleaseTag(t, clone, sha); got != "tag=v0.1.6" {
		t.Fatalf("got %q, want tag=v0.1.6", got)
	}
}

func TestAutorelease_DocsOnlyChangeCutsNoRelease(t *testing.T) {
	clone := autoreleaseFixture(t)
	sha := commitAndPush(t, clone, "docs/README.md", "two\n")
	if got := nextReleaseTag(t, clone, sha); got != "tag=" {
		t.Fatalf("got %q, want tag= for a docs-only change", got)
	}
}

func TestAutorelease_CommitBehindMainsTipCutsNoRelease(t *testing.T) {
	clone := autoreleaseFixture(t)
	old := commitAndPush(t, clone, "internal/x.go", "package internal\n\nconst X = 1\n")
	commitAndPush(t, clone, "internal/x.go", "package internal\n\nconst X = 2\n")
	if got := nextReleaseTag(t, clone, old); got != "tag=" {
		t.Fatalf("got %q, want tag= for a commit that is no longer main's tip", got)
	}
}
