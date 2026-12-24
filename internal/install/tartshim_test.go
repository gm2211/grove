package install

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The shim clears only a leftover of the exact VM Orchard is about to clone, and passes everything
// else through untouched.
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
	for _, dir := range []string{vm, "mine"} {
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
		{"not a clone", []string{"run", "--no-graphics", vm}, "run --no-graphics " + vm + "\n"},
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

// The shim asks for the image login again before a pull or a clone from a registry, hands it to
// that one tart in its environment only, and otherwise leaves tart's environment alone.
func TestGroveTartShim_FetchesTheImageLoginForAPull(t *testing.T) {
	const image = "ghcr.io/gm2211/grove-macos-worker@sha256:abc"
	const answers = "printf 'cp-user\\ncp $token*\\\\n\\n'\n"
	const fresh, inherited = `cp-user|cp $token*\n`, "env-user|env-token"
	for _, tc := range []struct {
		name    string
		grove   string // the body of the fake `grove broker pull-login`
		args    []string
		asks    bool
		want    string // the login tart got
		source  string // registry-source afterwards
		noGrove bool
	}{
		{name: "remote clone", grove: answers, args: []string{"clone", image, "orchard-new-0"}, asks: true, want: fresh, source: "control-plane"},
		{name: "remote clone with a flag first", grove: answers, args: []string{"clone", "--insecure", image, "vm"}, asks: true, want: fresh, source: "control-plane"},
		{name: "pull", grove: answers, args: []string{"pull", image}, asks: true, want: fresh, source: "control-plane"},
		{name: "local clone", grove: answers, args: []string{"clone", "base", "orchard-new-0"}, want: inherited, source: "none"},
		{name: "list", grove: answers, args: []string{"list", "--format", "json"}, want: inherited, source: "none"},
		{name: "ip", grove: answers, args: []string{"ip", "vm"}, want: inherited, source: "none"},
		{name: "run", grove: answers, args: []string{"run", "--dir=a:/tmp/x", "vm"}, want: inherited, source: "none"},
		{name: "no answer", grove: "echo nothing >&2\nexit 1\n", args: []string{"pull", image}, asks: true, want: inherited, source: "none"},
		{name: "half an answer", grove: "printf 'only-user\\n'\n", args: []string{"pull", image}, asks: true, want: inherited, source: "none"},
		{name: "no grove", args: []string{"pull", image}, noGrove: true, want: inherited, source: "none"},
	} {
		for _, sh := range []string{"/bin/sh", "/bin/dash"} {
			if _, err := os.Stat(sh); err != nil {
				continue
			}
			t.Run(tc.name+" "+filepath.Base(sh), func(t *testing.T) {
				home := t.TempDir()
				opts := testWorkerOptions(home)
				calls, asked, env := filepath.Join(home, "calls"), filepath.Join(home, "asked"), filepath.Join(home, "env")
				shim := groveTartShimPath(opts)
				files := map[string]string{
					groveTartExecutable(opts): "#!/bin/sh\necho \"$*\" >> \"$CALLS\"\nprintf '%s|%s' \"$TART_REGISTRY_USERNAME\" \"$TART_REGISTRY_PASSWORD\" > \"$ENVSEEN\"\n",
					shim:                      groveTartShim(opts),
					registrySourcePath(opts):  "none\n",
				}
				if !tc.noGrove {
					files[filepath.Join(home, ".local", "bin", "grove")] = "#!/bin/sh\necho \"$*\" >> \"$ASKED\"\n" + tc.grove
				}
				for path, body := range files {
					if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				cmd := exec.Command(sh, append([]string{shim}, tc.args...)...)
				cmd.Env = []string{"HOME=" + home, "CALLS=" + calls, "ASKED=" + asked, "ENVSEEN=" + env,
					"PATH=/usr/bin:/bin", "TART_REGISTRY_USERNAME=env-user", "TART_REGISTRY_PASSWORD=env-token"}
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
				if len(out) != 0 {
					t.Errorf("shim printed %q", out)
				}
				got := func(path string) string { b, _ := os.ReadFile(path); return string(b) }
				wantAsked := ""
				if tc.asks {
					wantAsked = "broker pull-login\n"
				}
				if got(asked) != wantAsked {
					t.Errorf("grove calls %q, want %q", got(asked), wantAsked)
				}
				if got(env) != tc.want {
					t.Errorf("tart got login %q, want %q", got(env), tc.want)
				}
				// The arguments are exactly the caller's: the login is in none of them.
				if want := strings.Join(tc.args, " ") + "\n"; got(calls) != want {
					t.Errorf("tart calls %q, want %q", got(calls), want)
				}
				if s := strings.TrimSpace(got(registrySourcePath(opts))); s != tc.source {
					t.Errorf("registry-source %q, want %q", s, tc.source)
				}
			})
		}
	}
}

// The login goes through the shell's own variables: a here-document would put it in a temporary
// file under /bin/sh, and set -x would log it.
func TestGroveTartShim_KeepsTheLoginOffDisk(t *testing.T) {
	script := groveTartShim(testWorkerOptions(t.TempDir()))
	for _, banned := range []string{"<<", "set -x", "mktemp", "--password"} {
		if strings.Contains(script, banned) {
			t.Errorf("shim contains %q:\n%s", banned, script)
		}
	}
}
