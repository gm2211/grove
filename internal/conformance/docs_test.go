package conformance

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// Every image the README and docs/ show is a file in this repository, so none renders broken on
// GitHub.
func TestDocs_EveryLinkedImageExists(t *testing.T) {
	pages, err := filepath.Glob("../../docs/*.md")
	if err != nil {
		t.Fatal(err)
	}
	pages = append(pages, "../../README.md")
	image := regexp.MustCompile(`!\[[^\]]*\]\(([^)\s]+)\)|<img [^>]*src="([^"]+)"`)
	linked := 0
	for _, page := range pages {
		text, err := os.ReadFile(page)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range image.FindAllStringSubmatch(string(text), -1) {
			target := m[1] + m[2]
			if strings.Contains(target, "://") {
				continue
			}
			linked++
			path := filepath.Join(filepath.Dir(page), target)
			if _, err := os.Stat(path); err != nil {
				t.Errorf("%s shows %s, which does not exist", filepath.Base(page), target)
			}
		}
	}
	if linked == 0 {
		t.Fatal("no image links found; the pattern no longer matches the docs")
	}
}

// docs/screenshots holds only what ui/scripts/screenshots.mjs captures from the mock UI, so
// rerunning that script refreshes every screenshot and the walkthrough GIF, and none is a capture
// of real fleet data made by hand.
func TestDocs_ScreenshotsAreOnlyWhatTheCaptureScriptWrites(t *testing.T) {
	script, err := os.ReadFile("../../ui/scripts/screenshots.mjs")
	if err != nil {
		t.Fatal(err)
	}
	var written []string
	for _, m := range regexp.MustCompile(`shot\("([^"]+)"\)|"(walkthrough\.gif)"`).FindAllStringSubmatch(string(script), -1) {
		written = append(written, m[1]+m[2])
	}
	entries, err := os.ReadDir("../../docs/screenshots")
	if err != nil {
		t.Fatal(err)
	}
	var present []string
	for _, e := range entries {
		present = append(present, e.Name())
	}
	sort.Strings(written)
	sort.Strings(present)
	if strings.Join(written, " ") != strings.Join(present, " ") {
		t.Fatalf("docs/screenshots holds %v; screenshots.mjs writes %v", present, written)
	}
}

// Each diagram under docs/diagrams is an Excalidraw scene with its PNG and SVG renders beside it,
// so the README's "Editable Excalidraw source" link opens the drawing it shows.
func TestDocs_EveryDiagramHasItsSceneAndRenders(t *testing.T) {
	scenes, err := filepath.Glob("../../docs/diagrams/*.excalidraw")
	if err != nil {
		t.Fatal(err)
	}
	if len(scenes) == 0 {
		t.Fatal("no Excalidraw scenes under docs/diagrams")
	}
	names := map[string]bool{}
	for _, scene := range scenes {
		var parsed struct {
			Type     string            `json:"type"`
			Elements []json.RawMessage `json:"elements"`
		}
		text, err := os.ReadFile(scene)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(text, &parsed); err != nil || parsed.Type != "excalidraw" || len(parsed.Elements) == 0 {
			t.Errorf("%s is not a non-empty Excalidraw scene (err %v)", filepath.Base(scene), err)
		}
		stem := strings.TrimSuffix(scene, ".excalidraw")
		names[filepath.Base(stem)] = true
		for _, render := range []string{".png", ".svg"} {
			if _, err := os.Stat(stem + render); err != nil {
				t.Errorf("%s has no %s render", filepath.Base(scene), render)
			}
		}
	}
	renders, _ := filepath.Glob("../../docs/diagrams/*.png")
	for _, png := range renders {
		if !names[strings.TrimSuffix(filepath.Base(png), ".png")] {
			t.Errorf("%s has no Excalidraw scene", filepath.Base(png))
		}
	}
}
