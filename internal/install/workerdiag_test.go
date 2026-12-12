package install

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
)

func TestDiagnoseWorkerDaemonSaysWhy(t *testing.T) {
	r := NewFakeRunner()
	r.Script("/usr/bin/sudo -n /bin/launchctl print system/"+orchardWorkerLabel, FakeResult{Stdout: "system/com.grove.orchard-worker = {\n\tstate = spawn scheduled\n\truns = 41\n\tlast exit code = 78: EX_CONFIG\n}\n"})
	r.Script("/usr/bin/sudo -n /usr/bin/tail -n 15 /Users/server/Library/Logs/grove/orchard-worker.err.log", FakeResult{Stdout: "grove: headless Tart missing\n"})
	var out bytes.Buffer
	DiagnoseWorkerDaemon(context.Background(), r, "server", "/Users/server", &out)
	for _, want := range []string{"state spawn scheduled, started 41 times, last exit code 78: EX_CONFIG", "headless Tart missing"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	for _, c := range r.Calls {
		if c.String() != "" && (strings.Contains(c.String(), "kickstart") || strings.Contains(c.String(), "bootout")) {
			t.Errorf("diagnosis changed something: %s", c)
		}
	}
}

func TestWaitWorkerRunning(t *testing.T) {
	r := NewFakeRunner()
	r.Script("/bin/ps -axo user=,command=", FakeResult{Stdout: "server /Users/server/Applications/Grove Orchard.app/Contents/MacOS/orchard worker run --name m\n"})
	if !WaitWorkerRunning(context.Background(), r, "server", 0, time.Millisecond) {
		t.Fatal("running worker not seen")
	}
	if WaitWorkerRunning(context.Background(), r, "argos", 0, time.Millisecond) {
		t.Fatal("another account's worker counted")
	}
}

// The unlock function logs what security printed when it fails; that text must have the password
// taken out first, in its raw and its escaped form, before anything prints it.
func TestUnlockScriptRedactsThePasswordBeforeLogging(t *testing.T) {
	s := workerWrapperUnlockScript("/x/login-keychain", "/x/keychain-unlock.fifo")
	redact := strings.Index(s, `out=${out//"$grove_pw_raw"/[password]}`)
	redactEsc := strings.Index(s, `out=${out//"$grove_pw"/[password]}`)
	logged := strings.Index(s, `could not unlock the login keychain (macOS VMs need it): ${out}`)
	if redact < 0 || redactEsc < 0 || logged < 0 || redact > logged || redactEsc > logged {
		t.Fatalf("redaction missing or after the log line:\n%s", s)
	}
	if strings.Contains(s, "security unlock-keychain -p") {
		t.Fatal("the password would be on security's argv")
	}
}
