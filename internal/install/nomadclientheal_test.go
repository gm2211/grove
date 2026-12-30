package install

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// sandboxClientHealFixture is a control plane whose client config an older grove rendered: today's,
// without the garbage collection settings.
func sandboxClientHealFixture(t *testing.T) (opts Options, cfgDir, path, old, want string) {
	t.Helper()
	controllerHealPoll, controllerHealDeadline = time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { controllerHealPoll, controllerHealDeadline = 5*time.Second, 2*time.Minute })
	cfgDir = t.TempDir()
	want, err := RenderNomadSandboxClientConfig(NomadSandboxClientConfigSpec{
		DataDir: nomadSandboxDataDir(cfgDir), Server: "100.64.0.5:4647",
		TLS: NomadTLSFiles{CA: "/tls/ca.pem", Cert: "/tls/node.pem", Key: "/tls/node-key.pem"},
	})
	if err != nil {
		t.Fatal(err)
	}
	old = strings.Replace(want, nomadSandboxClientGC, "", 1)
	if old == want {
		t.Fatal("the rendered config lacks the settings")
	}
	path = nomadSandboxClientConfPath(cfgDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	return Options{GOOS: "darwin", Home: t.TempDir()}, cfgDir, path, old, want
}

func healthyNow(context.Context) error { return nil }

// An older config becomes the one an install would render, and the client restarts where it runs:
// in user/<uid> on an account with no screen session. The next look changes nothing.
func TestHealNomadSandboxClient_KeepsFinishedJobsLogs(t *testing.T) {
	opts, cfgDir, path, _, want := sandboxClientHealFixture(t)
	target := fmt.Sprintf("%d/com.grove.nomad-sandbox-client", os.Getuid())
	r := NewFakeRunner()
	r.Script("launchctl print gui/"+target, FakeResult{Err: errors.New("Could not find service")})
	for i, changed := range []bool{true, false} {
		got, err := HealNomadSandboxClient(context.Background(), r, opts, cfgDir, healthyNow)
		if err != nil || got != changed {
			t.Fatalf("look %d: changed = %v, %v; want %v", i+1, got, err, changed)
		}
	}
	if data, _ := os.ReadFile(path); string(data) != want {
		t.Fatalf("config =\n%s\nwant what an install renders:\n%s", data, want)
	}
	n := 0
	for _, c := range r.Calls {
		if strings.HasPrefix(c.String(), "launchctl kickstart") {
			n++
		}
	}
	if n != 1 || !r.CalledWith("launchctl kickstart -k user/"+target) {
		t.Fatalf("want one restart in user/<uid>: %+v", r.Calls)
	}
}

func TestHealNomadSandboxClient_PutsTheOldConfigBack(t *testing.T) {
	opts, cfgDir, path, old, _ := sandboxClientHealFixture(t)
	r := NewFakeRunner()
	changed, err := HealNomadSandboxClient(context.Background(), r, opts, cfgDir, func(context.Context) error { return errors.New("connection refused") })
	if err == nil || changed {
		t.Fatalf("changed = %v, err = %v; want the old config back", changed, err)
	}
	if data, _ := os.ReadFile(path); string(data) != old {
		t.Fatalf("config was not put back:\n%s", data)
	}
}

// A config grove didn't render, and a client that isn't loaded, are left alone.
func TestHealNomadSandboxClient_LeavesOthersAlone(t *testing.T) {
	opts, cfgDir, path, old, _ := sandboxClientHealFixture(t)
	down := NewFakeRunner()
	for _, kind := range []string{"gui", "user"} {
		down.Script(fmt.Sprintf("launchctl print %s/%d/com.grove.nomad-sandbox-client", kind, os.Getuid()), FakeResult{Err: errors.New("Could not find service")})
	}
	if changed, err := HealNomadSandboxClient(context.Background(), down, opts, cfgDir, healthyNow); changed || err != nil {
		t.Fatalf("not loaded: changed = %v, %v", changed, err)
	}
	own := strings.Replace(old, "# Managed by grove install.", "# Mine.", 1)
	if err := os.WriteFile(path, []byte(own), 0o600); err != nil {
		t.Fatal(err)
	}
	r := NewFakeRunner()
	if changed, err := HealNomadSandboxClient(context.Background(), r, opts, cfgDir, healthyNow); changed || err != nil || len(r.Calls) != 0 {
		t.Fatalf("operator's own file: changed = %v, %v, calls %v", changed, err, r.Calls)
	}
	if data, _ := os.ReadFile(path); string(data) != own {
		t.Fatal("rewrote a file grove did not render")
	}
}
