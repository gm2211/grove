package sandbox

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A value no quoting shortcut survives: spaces, both quotes, command substitutions, a backslash
// and a newline.
const nastySecret = "sp ace 'single' \"double\" $(echo sealed-marker) `echo sealed-tick` \\ end\nsecond line"

// secretsPayload is the version 2 dispatch payload of a job with one named secret.
func secretsPayload(t *testing.T, kind, token, script string) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"NASTY": nastySecret})
	if err != nil {
		t.Fatal(err)
	}
	return []byte("grove-payload/2\n" + token + "\n" + base64.StdEncoding.EncodeToString(raw) + "\n" + script)
}

// Caller-provided environment values still round-trip literally through env.sh.
func TestRun_EnvironmentQuoting(t *testing.T) {
	h := newHarness(t)
	req := shellRequest()
	req.Env["NASTY"] = nastySecret
	req.Script = "echo hi\n"
	if code := h.runner.Run(context.Background(), req); code != 0 {
		t.Fatalf("Run = %d", code)
	}
	if h.vm.pushed["grove/script.sh"] != "echo hi\n" {
		t.Errorf("script.sh = %q, want the script without the payload's frame", h.vm.pushed["grove/script.sh"])
	}

	// env.sh, sourced by a real bash, yields the value byte for byte and runs nothing in it.
	dir := t.TempDir()
	envSH := filepath.Join(dir, "env.sh")
	if err := os.WriteFile(envSH, []byte(h.vm.pushed["grove/env.sh"]), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("/bin/bash", "-c", `. "$1"; printf '%s' "$NASTY"; printf '|%s' "$FOO"`, "bash", envSH).Output()
	if err != nil {
		t.Fatalf("source env.sh: %v", err)
	}
	if string(out) != nastySecret+"|it's" {
		t.Fatalf("the job's environment = %q, want the secret intact beside the caller's env", out)
	}

	for _, c := range h.vm.commands {
		if strings.Contains(c, "sealed-marker") || strings.Contains(c, "second line") {
			t.Errorf("a command sent to the VM carries the secret: %s", c)
		}
	}
	for name, text := range map[string]string{"stdout": h.stdout.String(), "stderr": h.stderrString()} {
		if strings.Contains(text, "sealed-marker") {
			t.Errorf("the runner's %s carries the secret: %s", name, text)
		}
	}
}

func TestRunMacOS_EnvironmentQuoting(t *testing.T) {
	h := newMacHarness(t)
	req := macRequest("printf 'got=[%s]' \"$NASTY\"\n")
	req.Env = map[string]string{"NASTY": nastySecret}
	if code := h.runner.Run(context.Background(), req); code != 0 {
		t.Fatalf("Run = %d; stderr:\n%s", code, h.stderr.String())
	}
	if got := h.stdout.String(); got != "got=["+nastySecret+"]" {
		t.Fatalf("stdout = %q, want the secret intact in the job's environment", got)
	}
	for _, c := range h.vm.commands {
		if strings.Contains(c, "sealed-marker") || strings.Contains(c, "second line") {
			t.Errorf("a command sent to the VM carries the secret: %s", c)
		}
	}
	if strings.Contains(h.stderr.String(), "sealed-marker") {
		t.Errorf("the runner's stderr carries the secret: %s", h.stderr.String())
	}
}

func TestApplyPayload(t *testing.T) {
	for _, kind := range []string{KindBuild, KindAgent, KindShell} {
		req := Request{Kind: kind, Env: map[string]string{"CI": "1"}}
		if err := req.ApplyPayload(secretsPayload(t, kind, "", "make\n")); err == nil ||
			req.Script != "" || req.CloneToken != "" || len(req.Env) != 1 || req.Env["CI"] != "1" {
			t.Fatalf("%s accepted a legacy secret payload or modified the request", kind)
		}
	}
	req := Request{Kind: KindBuild}
	if err := req.ApplyPayload([]byte("grove-payload/1\nfixture-only\nmake\n")); err != nil || req.CloneToken != "fixture-only" || req.Script != "make\n" {
		t.Fatal("clone-only payload rejected")
	}
	req = Request{Kind: KindShell}
	if err := req.ApplyPayload([]byte("echo plain\n")); err != nil || req.Script != "echo plain\n" || len(req.Env) != 0 {
		t.Fatalf("plain shell payload: script %q env %v err %v", req.Script, req.Env, err)
	}

	req = Request{Kind: KindShell}
	if err := req.ApplyPayload([]byte("grove-payload/2\n\n%%%\necho hi\n")); err == nil {
		t.Fatal("ApplyPayload accepted a secrets line it can't read")
	}
	if req.Script != "" {
		t.Fatalf("a refused payload left a script behind: %q", req.Script)
	}
}
