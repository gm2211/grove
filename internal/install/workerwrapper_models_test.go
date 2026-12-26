package install

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/fleet"
)

// TestWorkerWrapper_AMacWithModelsOffersAPrivateVM runs the wrapper's own model folder lines: the label
// and the extra VM slot are there only while the folder holds something, and the folder's name is passed as one argument.
func TestWorkerWrapper_AMacWithModelsOffersAPrivateVM(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("no zsh")
	}
	script := workerWrapper(testWorkerOptions(t.TempDir()), "/usr/local/bin/orchard")
	if !strings.Contains(script, ` "${grove_model_args[@]}" --guest-agent-transport`) {
		t.Fatal("Orchard is not started with the model folder's label")
	}
	start := strings.Index(script, "grove_model_args=()")
	if start < 0 {
		t.Fatal("the wrapper does not look for the model folder")
	}
	lines, _, ok := strings.Cut(script[start:], "\nfi\n")
	if !ok || !strings.Contains(lines, fleet.PrivateModelsPath) {
		t.Fatalf("unexpected model folder lines:\n%s", lines)
	}
	empty, full := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(full, "Qwen3-4B-4bit"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ dir, want string }{
		"no folder":    {filepath.Join(empty, "missing"), ""},
		"empty folder": {empty, ""},
		"with a model": {full, "--labels private-models=true --resources org.cirruslabs.tart-vms=3"},
	} {
		run := "set -eu\n" + strings.ReplaceAll(lines, fleet.PrivateModelsPath, tc.dir) + "\nfi\nprint -r -- \"${grove_model_args[@]}\"\n"
		out, err := exec.Command(zsh, "-c", run).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", name, err, out)
		}
		if got := strings.TrimSpace(string(out)); got != tc.want {
			t.Errorf("%s: arguments %q, want %q", name, got, tc.want)
		}
	}
}
