package linuxworker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/dispatch"
)

func TestPreloadedRunnerMatchesDispatch(t *testing.T) {
	data, err := os.ReadFile("scripts/preload-runner.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "runner='"+dispatch.DefaultRunnerImage+"'") {
		t.Fatal("baked runner must match dispatch.DefaultRunnerImage")
	}
	packer, err := os.ReadFile("linux-worker.pkr.hcl")
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{"scripts/preload-runner.sh", "sudo sh /tmp/grove-preload-runner.sh"} {
		if !strings.Contains(string(packer), required) {
			t.Fatalf("image build does not preload runner: %s", required)
		}
	}
}

func TestPreloadRunnerFailsClosedAndCleansConfig(t *testing.T) {
	for _, mode := range []string{"success", "pull-failed", "wrong-digest", "inspect-failed"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			fake := `#!/bin/sh
set -eu
[ "$1" = --config ]
config=$2
[ -d "$config" ]
case "$(uname -s)" in
  Darwin) mode=$(stat -f %Lp "$config") ;;
  *) mode=$(stat -c %a "$config") ;;
esac
[ "$mode" = 700 ]
[ -z "$(ls -A "$config")" ]
printf '%s\n' "$config" > "$TEST_CONFIG_PATH"
shift 2
if [ "$1" = pull ]; then
 [ "$TEST_MODE" != pull-failed ] || exit 1
 exit 0
fi
[ "$1" = image ] && [ "$2" = inspect ]
[ "$TEST_MODE" != wrong-digest ] || { echo 'wrong@sha256:abc'; exit 0; }
printf '%s\n' "$3"
[ "$TEST_MODE" != inspect-failed ] || exit 1
`
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(fake), 0700); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("sh", "scripts/preload-runner.sh")
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "TEST_MODE="+mode, "TEST_CONFIG_PATH="+filepath.Join(dir, "config-path"))
			out, err := cmd.CombinedOutput()
			if (err == nil) != (mode == "success") {
				t.Fatalf("unexpected preload result: %v %s", err, out)
			}
			used, err := os.ReadFile(filepath.Join(dir, "config-path"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(strings.TrimSpace(string(used))); !os.IsNotExist(err) {
				t.Fatal("temporary Docker config was not cleaned")
			}
		})
	}
}
