package conformance

import (
	"os"
	"regexp"
	"testing"
)

// The Homebrew formula in this repository is what `brew install gm2211/grove/grove` runs. GoReleaser
// rewrites it on every release; this pins what it may say: every download is a release archive of
// this repository, for the formula's own version, with its SHA-256 beside it.
func TestFormula_EveryDownloadIsAPinnedReleaseOfItsVersion(t *testing.T) {
	text, err := os.ReadFile("../../Formula/grove.rb")
	if err != nil {
		t.Fatal(err)
	}
	version := regexp.MustCompile(`(?m)^\s*version "(\d+\.\d+\.\d+)"$`).FindSubmatch(text)
	if version == nil {
		t.Fatal("no version line")
	}
	prefix := "https://github.com/gm2211/grove/releases/download/v" + string(version[1]) + "/grove_"
	archive := regexp.MustCompile(`^(darwin|linux)_(amd64|arm64)\.tar\.gz$`)
	pinned := regexp.MustCompile(`(?m)^\s*url "([^"]*)"\n\s*sha256 "[0-9a-f]{64}"$`).FindAllSubmatch(text, -1)
	urls := regexp.MustCompile(`(?m)^\s*url\b`).FindAll(text, -1)
	if len(urls) == 0 || len(pinned) != len(urls) {
		t.Fatalf("%d url lines, %d followed by a sha256", len(urls), len(pinned))
	}
	seen := map[string]bool{}
	for _, m := range pinned {
		u := string(m[1])
		if len(u) <= len(prefix) || u[:len(prefix)] != prefix || !archive.MatchString(u[len(prefix):]) {
			t.Errorf("url %q is not a v%s release archive of gm2211/grove", u, version[1])
		}
		if seen[u] {
			t.Errorf("url %q appears twice", u)
		}
		seen[u] = true
	}
}
