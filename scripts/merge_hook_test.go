package scripts

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The Claude Code hook that leaves merging to Argos (CLAUDE.md, "Merging").
func TestMergeHook_RefusesOnlyDirectMerges(t *testing.T) {
	hook := func(command string) int {
		t.Helper()
		var call bytes.Buffer
		enc := json.NewEncoder(&call)
		enc.SetEscapeHTML(false) // as Claude Code writes it: && stays &&
		if err := enc.Encode(map[string]any{"tool_name": "Bash", "tool_input": map[string]string{"command": command}}); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/bin/sh", "../.claude/hooks/merge-through-argos.sh")
		cmd.Stdin = &call
		out, err := cmd.CombinedOutput()
		if code := cmd.ProcessState.ExitCode(); code == 2 {
			if !strings.Contains(string(out), "argos-merge") {
				t.Errorf("%q was refused without saying how to ask for the merge: %s", command, out)
			}
			return code
		}
		if err != nil {
			t.Fatalf("%q: %v\n%s", command, err, out)
		}
		return 0
	}
	for _, command := range []string{
		"gh pr merge 12 --squash",
		"cd docs && gh pr merge 12",
		"GH_TOKEN=x gh pr merge 12",
		"gh api -X PUT repos/o/r/pulls/12/merge",
		"git push origin main",
		"git push origin HEAD:main",
		"git -C docs push origin HEAD:refs/heads/main",
	} {
		if hook(command) != 2 {
			t.Errorf("%q was let through", command)
		}
	}
	for _, command := range []string{
		"gh pr view 12",
		"git push -u origin feature/main-menu",
		"git push origin v1.2.3",
		"git merge origin/main",
		"git fetch origin main",
		"gh api -X POST repos/o/r/issues/12/labels -f 'labels[]=argos-merge'",
		`grep -rn "gh pr merge" docs`,
	} {
		if hook(command) != 0 {
			t.Errorf("%q was refused", command)
		}
	}
	settings, err := os.ReadFile("../.claude/settings.json")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(settings), "merge-through-argos.sh") {
		t.Error(".claude/settings.json does not run the hook")
	}
}

// Every formal check runs in the one script a merge waits for, and none of them can be skipped.
func TestCheck_RunsEveryFormalCheckAndSkipsNone(t *testing.T) {
	body, err := os.ReadFile("check.sh")
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	for _, step := range []string{
		`step "pinned tools" tools`,
		`step "go test" go test ./...`,
		`step "proofs, models and linked tests" spec/check.sh`,
		`step "ui lint and tests" ui_tests`,
		`step "specify gate" gate`,
	} {
		if !strings.Contains(text, "\n"+step) {
			t.Errorf("check.sh does not run: %s", step)
		}
	}
	if strings.Contains(text, "skipped") {
		t.Error("check.sh can skip a check")
	}
	proofs, err := os.ReadFile("../spec/check.sh")
	if err != nil {
		t.Fatal(err)
	}
	queries, _ := filepath.Glob("../spec/codeql/*.ql")
	models, _ := filepath.Glob("../spec/quint/*.qnt")
	if len(queries) == 0 || len(models) == 0 {
		t.Fatal("no CodeQL queries or Quint models found")
	}
	for _, file := range append(queries, models...) {
		name := strings.TrimSuffix(filepath.Base(file), ".ql")
		if !strings.Contains(string(proofs), name) {
			t.Errorf("spec/check.sh does not run %s", file)
		}
	}
	if !strings.Contains(string(proofs), "go build -buildvcs=false") {
		t.Error("CodeQL's build stamps a version, which fails on a Mac without Rosetta")
	}
	ci, err := os.ReadFile("../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	for _, pin := range []string{
		"936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88",
		"64518dc413c8e7b5733fee2489e830a899bb1e3f28c8873b5869d5cc90164c5c",
		"ruff==0.17.2",
	} {
		if !strings.Contains(text, pin) || !strings.Contains(string(ci), pin) {
			t.Errorf("check.sh and ci.yml do not both pin %s", pin)
		}
	}
}
