//go:build unix

package sandbox

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/privatejob"
)

// A fake guest helper: one frame, then words it must not get out, on both streams.
const fakeFrame = "gpj1:QUJDREVGR0hJSktMTU5PUA"

const fakeGuest = `#!/bin/sh
echo "args: $*" >&2
echo ` + fakeFrame + `
echo "my salary is 98765"
printf 'unterminated words'
`

func privateRequest(t *testing.T) (Request, []byte) {
	t.Helper()
	ticket, _ := privatejob.NewTicket()
	key, _ := privatejob.NewKey()
	input, err := privatejob.Seal(key, ticket, privatejob.In, 0, true, []byte(`{"messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	return Request{
		Kind: KindShell, Pool: "macos", OS: OSDarwin, AllocID: "alloc1", Image: "ghcr.io/gm2211/grove-runner:latest",
		Private: &PrivateRun{Ticket: ticket, Model: "qwen3-14b", Server: "venv/bin/mlx_lm.server",
			Key: append([]byte(nil), key...), Input: input, GuestBinary: []byte(fakeGuest)},
	}, key
}

func privateHarness(t *testing.T) *macHarness {
	h := newMacHarness(t)
	for name, body := range map[string]string{
		"hdiutil":   "#!/bin/sh\n[ \"$1\" = attach ] && echo '/dev/disk9   \t'\nexit 0\n",
		"newfs_hfs": "#!/bin/sh\nexit 0\n",
		"mount":     "#!/bin/sh\necho \"$*\" >> \"$GROVE_TEST_SUDO_LOG.mount\"\nexit 0\n",
		"umount":    "#!/bin/sh\necho \"umount $*\" >> \"$GROVE_TEST_SUDO_LOG.mount\"\nexit 0\n",
		"chown":     "#!/bin/sh\nexit 0\n",
	} {
		if err := os.WriteFile(filepath.Join(h.vm.bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

// TestRunPrivate_OnlyFramesLeaveAndNothingTouchesTheDisk: a private job's files live on its RAM
// disk, only frame lines reach the job's output, the key is zeroed after the push, and the VM is
// unmounted and deleted.
func TestRunPrivate_OnlyFramesLeaveAndNothingTouchesTheDisk(t *testing.T) {
	h := privateHarness(t)
	req, key := privateRequest(t)
	code := h.runner.Run(context.Background(), req)
	if code != 0 {
		t.Fatalf("Run = %d; stderr:\n%s", code, h.stderr.String())
	}
	if got := h.stdout.String(); got != fakeFrame+"\n" {
		t.Fatalf("stdout = %q, want only the frame", got)
	}
	errs := h.stderr.String()
	for _, leak := range []string{"98765", "unterminated", "args:"} {
		if strings.Contains(errs, leak) {
			t.Fatalf("stderr carries the job's own output %q:\n%s", leak, errs)
		}
	}
	if !strings.Contains(errs, "dropped 3 line(s)") {
		t.Errorf("stderr = %q, want the dropped lines counted", errs)
	}
	for _, b := range req.Private.Key {
		if b != 0 {
			t.Fatal("the runner kept the key after the push")
		}
	}

	pushed := h.vm.pushed
	if pushed["grove/key"] != base64.RawURLEncoding.EncodeToString(key)+"\n" || pushed["grove/input"] != req.Private.Input+"\n" {
		t.Fatal("the bundle lacks the key or the input")
	}
	if pushed["grove/grove"] != fakeGuest || pushed["grove/env.sh"] != "" {
		t.Fatal("the bundle lacks the guest helper, or has an environment")
	}
	script := pushed["grove/script.sh"]
	for _, want := range []string{"exec ../grove/grove private-guest", "--ticket " + req.Private.Ticket,
		"'/Volumes/My Shared Files/grove-models/qwen3-14b'", "'/Volumes/My Shared Files/grove-models/venv/bin/mlx_lm.server'"} {
		if !strings.Contains(script, want) {
			t.Errorf("script.sh lacks %q:\n%s", want, script)
		}
	}
	if run := pushed["grove/run.sh"]; !strings.Contains(run, `export HOME="$grove_run/tmp"`) {
		t.Errorf("run.sh keeps HOME off the RAM disk:\n%s", run)
	}

	for _, c := range h.vm.commands {
		if strings.Contains(c, "/private/var/grove-job") || strings.Contains(c, "/private/var/grove-sandbox/alloc1") {
			t.Errorf("a private job touched the VM's disk: %s", c)
		}
		if bytes.Contains([]byte(c), []byte(base64.RawURLEncoding.EncodeToString(key))) || strings.Contains(c, req.Private.Input) {
			t.Errorf("the key or input is on a command line: %s", c)
		}
	}
	if !h.vm.ran("hdiutil attach -nomount ram://") {
		t.Error("no RAM disk was made")
	}
	mounts, _ := os.ReadFile(filepath.Join(h.vm.bin, "sudo.log.mount"))
	if !strings.Contains(string(mounts), "-t hfs -o nobrowse,nodev,nosuid /dev/disk9") || !strings.Contains(string(mounts), "umount -f") {
		t.Errorf("mounts: %s", mounts)
	}
	if !h.vm.endedJobUser() {
		t.Error("the job user's launchd domain was left: its agents would hold up the VM's deletion")
	}
	if !h.orchard.wasDeleted("macos-mac1-0") {
		t.Error("the private job's VM was not deleted")
	}
}

func TestValidatePrivate_RefusesAnythingButAPrivateJob(t *testing.T) {
	cases := map[string]func(*Request){
		"linux":     func(r *Request) { r.OS = OSLinux },
		"build":     func(r *Request) { r.Kind = KindBuild },
		"script":    func(r *Request) { r.Script = "cat" },
		"env":       func(r *Request) { r.Env = map[string]string{"A": "b"} },
		"repo":      func(r *Request) { r.Repo = "https://github.com/gm2211/grove" },
		"retry":     func(r *Request) { r.RetryLost = true },
		"ticket":    func(r *Request) { r.Private.Ticket = "x" },
		"key":       func(r *Request) { r.Private.Key = nil },
		"input":     func(r *Request) { r.Private.Input = "words" },
		"model":     func(r *Request) { r.Private.Model = "../x" },
		"server":    func(r *Request) { r.Private.Server = "../../bin/sh" },
		"server2":   func(r *Request) { r.Private.Server = "a/./b" },
		"quote":     func(r *Request) { r.Private.Server = "a'b" },
		"no binary": func(r *Request) { r.Private.GuestBinary = nil },
	}
	for name, mutate := range cases {
		req, _ := privateRequest(t)
		mutate(&req)
		if err := req.validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	req, _ := privateRequest(t)
	if err := req.validate(); err != nil {
		t.Fatal(err)
	}
}
