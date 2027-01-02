package cli

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestAllowedImagesFollowsTheFleetFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fleet.yaml")
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	allowed := allowedImages(path)
	if _, known := allowed("linux"); known {
		t.Fatal("a missing fleet.yaml answered with a list")
	}
	pool := "pools:\n  - name: linux\n    image: ghcr.io/acme/vm:1\n    perWorker: 1\n"
	write(pool + "    environments: {allow: [ghcr.io/acme/old]}\n")
	if got, known := allowed("linux"); !known || !slices.Equal(got, []string{"ghcr.io/acme/old"}) {
		t.Fatalf("got %v, %v", got, known)
	}
	write(pool + "    environments: {allow: [ghcr.io/acme/new]}\n")
	if got, _ := allowed("linux"); !slices.Equal(got, []string{"ghcr.io/acme/new"}) {
		t.Fatalf("after an edit: %v", got)
	}
	write("pools: [")
	if got, known := allowed("linux"); !known || !slices.Equal(got, []string{"ghcr.io/acme/new"}) {
		t.Fatalf("with a broken file: %v, %v, want the last list that loaded", got, known)
	}
	write(pool)
	if got, known := allowed("linux"); !known || len(got) != 0 {
		t.Fatalf("with the block removed: %v, %v, want nothing allowed", got, known)
	}
}
