package install

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// The shim clears only a leftover of the exact VM Orchard is about to clone, and passes everything
// else except offline-policy checks through untouched.
func TestGroveTartShim_ClearsALeftoverClone(t *testing.T) {
	home := t.TempDir()
	opts := testWorkerOptions(home)
	log := filepath.Join(home, "calls")
	const vm = "orchard-linux-mac.local-0-76b4f6d9-dbd7-4503-be9c-361ce71f6bcb-1"
	shim := filepath.Join(home, "tart")
	for path, body := range map[string]string{
		groveTartExecutable(opts): "#!/bin/sh\necho \"$*\" >> \"$CALLS\"\n",
		shim:                      groveTartShim(opts),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{vm, "mine", "orchard-mine"} {
		if err := os.MkdirAll(filepath.Join(home, ".tart", "vms", dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"leftover", []string{"clone", "img", vm}, "stop " + vm + "\ndelete " + vm + "\nclone img " + vm + "\n"},
		{"no leftover", []string{"clone", "img", "orchard-new-0"}, "clone img orchard-new-0\n"},
		{"someone's own VM", []string{"clone", "img", "mine"}, "clone img mine\n"},
		{"a path", []string{"clone", "img", "orchard-/../mine"}, "clone img orchard-/../mine\n"},
		{"similar name without UID", []string{"clone", "img", "orchard-mine"}, "clone img orchard-mine\n"},
		{"not a clone", []string{"get", vm}, "get " + vm + "\n"},
	} {
		_ = os.Remove(log)
		cmd := exec.Command("/bin/sh", append([]string{shim}, tc.args...)...)
		cmd.Env = []string{"HOME=" + home, "CALLS=" + log, "PATH=/usr/bin:/bin"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", tc.name, err, out)
		}
		if got, _ := os.ReadFile(log); string(got) != tc.want {
			t.Errorf("%s: tart calls\n%swant\n%s", tc.name, got, tc.want)
		}
	}
}
