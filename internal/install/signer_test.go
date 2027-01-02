package install

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/signer"
)

const signerAppsJSON = `{"version":1,"apps":[{"name":"demo-ios","platform":"ios","bundleId":"com.example.demo","teamId":"ABCDE12345",
"repo":"https://github.com/acme/demo","branch":"main","build":"bash archive.sh BUILD={build}","artifact":"Demo.xcarchive.tar.gz"}]}`

// signerRunner stands in for dscl, swiftc and launchd: bootstrap makes the daemon listen.
type signerRunner struct {
	*FakeRunner
	t    *testing.T
	sock net.Listener
}

func (r *signerRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	line := name + " " + strings.Join(args, " ")
	switch {
	case strings.Contains(line, "swiftc"):
		for i, a := range args {
			if a == "-o" {
				if err := os.WriteFile(args[i+1], []byte("seal tool"), 0o755); err != nil {
					r.t.Fatal(err)
				}
			}
		}
	case strings.Contains(line, "launchctl print"):
		return "", "", errors.New("not loaded")
	case strings.Contains(line, "launchctl bootstrap"):
		l, err := net.Listen("unix", SignerSocket())
		if err != nil {
			r.t.Fatal(err)
		}
		r.sock = l
		r.t.Cleanup(func() { l.Close() })
	}
	return r.FakeRunner.Run(ctx, name, args...)
}

type signerRig struct {
	r       *signerRunner
	user    *user.User
	opts    Options
	exe     string
	asked   int
	answer  bool
	daemons string
}

func newSignerRig(t *testing.T) *signerRig {
	t.Helper()
	helperEnv(t)
	home, err := os.MkdirTemp("", "gs") // a socket's path has to be short
	if err != nil {
		t.Fatal(err)
	}
	rig := &signerRig{
		r: &signerRunner{FakeRunner: NewFakeRunner(), t: t}, user: &user.User{Username: "argos", Uid: "4242"},
		opts: Options{GOOS: "darwin", Home: filepath.Join(home, "u"), ServerURL: "http://100.64.0.1:7447"}, answer: true,
		exe: filepath.Join(home, "grove"), daemons: filepath.Join(home, "d"),
	}
	oldChown := rootHelperChown
	rootHelperChown = func(string, int, int) error { return nil } // the tests may not be root
	oldHome, oldDaemons, oldUID, oldWritable, oldWait, oldXcode := signerHome, rootHelperDaemonsDir, signerUID, signerWritable, signerWait, signerXcode
	t.Cleanup(func() {
		signerHome, rootHelperDaemonsDir, signerUID, signerWritable, signerWait, signerXcode = oldHome, oldDaemons, oldUID, oldWritable, oldWait, oldXcode
		rootHelperChown = oldChown
		os.RemoveAll(home)
	})
	signerHome, rootHelperDaemonsDir, signerWait, signerXcode = filepath.Join(home, "s"), rig.daemons, time.Second, home
	signerUID = func(context.Context, Runner) (uint32, error) { return 450, nil }
	signerWritable = func(string, *user.User) string { return "" }
	for _, d := range []string{rig.daemons, rig.opts.ConfigDir()} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(rig.exe, []byte("grove"), 0o755); err != nil {
		t.Fatal(err)
	}
	return rig
}

func (s *signerRig) want(t *testing.T, list string) {
	t.Helper()
	if err := os.WriteFile(SignerWantedPath(s.opts), []byte(list), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (s *signerRig) fix() error {
	if s.r.sock != nil {
		s.r.sock.Close()
	}
	return fixSigner(context.Background(), s.r, s.user, s.opts, s.exe, func(string) (bool, error) { s.asked++; return s.answer, nil }, io.Discard)
}

func TestFixSigner_SetsItUpOnAnAdminsYes(t *testing.T) {
	s := newSignerRig(t)
	if err := s.fix(); err != nil || s.asked != 0 || len(s.r.Calls) != 0 {
		t.Fatalf("with nobody asking: %v, asked %d, ran %v", err, s.asked, s.r.Calls)
	}
	s.want(t, signerAppsJSON)
	if need, err := SignerNeedsRoot(s.opts); err != nil || !need {
		t.Fatalf("needs root = %v, %v", need, err)
	}
	if err := s.fix(); err != nil {
		t.Fatal(err)
	}
	cfg, err := installedSigner()
	if err != nil || s.asked != 1 || len(cfg.Clients) != 1 || cfg.Clients[0] != 4242 || cfg.Grove != s.opts.ServerURL || len(cfg.Apps.Apps) != 1 {
		t.Fatalf("config = %+v, %v, asked %d", cfg, err, s.asked)
	}
	if need, err := SignerNeedsRoot(s.opts); err != nil || need {
		t.Fatalf("still needs root: %v, %v", need, err)
	}
	plist, err := os.ReadFile(filepath.Join(s.daemons, SignerLabel+".plist"))
	if err != nil || !strings.Contains(string(plist), "<key>UserName</key>\n\t<string>"+SignerUser+"</string>") || !strings.Contains(string(plist), "SessionCreate") {
		t.Fatalf("plist (%v):\n%s", err, plist)
	}
	if fi, err := os.Stat(SignerStateDir()); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("state directory: %v, %v; only the signer may read it", fi, err)
	}
	for _, p := range []string{signerBin(), SignerSealTool(), SignerConfigPath()} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm()&0o022 != 0 {
			t.Fatalf("%s: %v, %v", p, fi, err)
		}
	}
	// Again with the same list: brought up to this grove, and nobody is asked.
	if err := os.WriteFile(s.exe, []byte("newer grove"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := s.fix(); err != nil || s.asked != 1 {
		t.Fatalf("second run: %v, asked %d", err, s.asked)
	}
	if b, _ := os.ReadFile(signerBin()); string(b) != "newer grove" {
		t.Fatalf("the signer's grove is %q", b)
	}
}

func TestFixSigner_ChangesNothingWithoutAYes(t *testing.T) {
	s := newSignerRig(t)
	s.want(t, signerAppsJSON)
	s.answer = false
	if err := s.fix(); err != nil || s.asked != 1 || len(s.r.Calls) != 0 {
		t.Fatalf("%v, asked %d, ran %v", err, s.asked, s.r.Calls)
	}
	if _, err := os.Stat(signerHome); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("something was installed on a no")
	}
	// A changed list is asked about again, and a no keeps the old one.
	s.answer = true
	if err := s.fix(); err != nil {
		t.Fatal(err)
	}
	s.want(t, strings.Replace(signerAppsJSON, "com.example.demo", "com.example.other", 1))
	s.answer = false
	if err := s.fix(); err != nil {
		t.Fatal(err)
	}
	if cfg, err := installedSigner(); err != nil || cfg.Apps.Apps[0].BundleID != "com.example.demo" {
		t.Fatalf("config = %+v, %v", cfg, err)
	}
}

func TestFixSigner_Refuses(t *testing.T) {
	s := newSignerRig(t)
	s.want(t, signerAppsJSON)
	signerWritable = func(p string, _ *user.User) string { return "it owns " + p }
	if err := s.fix(); err == nil || !strings.Contains(err.Error(), "can be changed by argos") {
		t.Fatalf("a program the worker user can change: %v", err)
	}
	signerWritable = func(string, *user.User) string { return "" }
	s.want(t, `{"version":1,"apps":[{"name":"x"}]}`)
	if err := s.fix(); err == nil {
		t.Fatal("a bad list was taken")
	}
	// Root follows no link the worker user made.
	if err := os.Remove(SignerWantedPath(s.opts)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", SignerWantedPath(s.opts)); err != nil {
		t.Fatal(err)
	}
	if err := s.fix(); err == nil {
		t.Fatal("a link was followed")
	}
	if _, err := os.Stat(SignerConfigPath()); err == nil {
		t.Fatal("something was installed")
	}
}

func TestLookupSignerUser(t *testing.T) {
	r := NewFakeRunner()
	read := "/usr/bin/dscl . -read /Users/_grovesigner UniqueID"
	r.Script(read, FakeResult{Stdout: "UniqueID: 498\n"})
	if id, err := lookupSignerUser(context.Background(), r); err != nil || id != 498 || len(r.Calls) != 1 {
		t.Fatalf("existing account: %d, %v, %v", id, err, r.Calls)
	}
	for _, bad := range []string{"0", "501"} {
		r.Script(read, FakeResult{Stdout: "UniqueID: " + bad + "\n"})
		if _, err := lookupSignerUser(context.Background(), r); err == nil {
			t.Errorf("uid %s was taken for a service account", bad)
		}
	}

	made := &newAccount{FakeRunner: NewFakeRunner(), read: read}
	made.Script("/usr/bin/dscl . -list /Users UniqueID", FakeResult{Stdout: "root 0\n_a  499\nargos 502\n"})
	made.Script("/usr/bin/dscl . -list /Groups PrimaryGroupID", FakeResult{Stdout: "_g  498\n"})
	id, err := lookupSignerUser(context.Background(), made)
	if err != nil || id != 497 {
		t.Fatalf("new account: %d, %v", id, err)
	}
	for _, want := range []string{"Password *", "UserShell /usr/bin/false", "IsHidden 1", "PrimaryGroupID 497"} {
		if !made.CalledWith("/usr/bin/dscl . -create /Users/_grovesigner " + want) {
			t.Errorf("the account was made without %q", want)
		}
	}
}

// newAccount answers the uid read only once the account was made.
type newAccount struct {
	*FakeRunner
	read string
}

func (r *newAccount) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	if name+" "+strings.Join(args, " ") == r.read {
		if !r.CalledWith("/usr/bin/dscl . -create /Users/_grovesigner UniqueID 497") {
			return "", "", errors.New("eDSRecordNotFound")
		}
		return "UniqueID: 497\n", "", nil
	}
	return r.FakeRunner.Run(ctx, name, args...)
}

func TestCheckSigner(t *testing.T) {
	s := newSignerRig(t)
	if _, shown := checkSigner(context.Background(), s.opts); shown {
		t.Fatal("a row on a Mac nobody asked for a signer on")
	}
	s.want(t, signerAppsJSON)
	if row, _ := checkSigner(context.Background(), s.opts); row.OK || row.Remediation != "grove doctor --fix" {
		t.Fatalf("not set up: %+v", row)
	}
	if err := s.fix(); err != nil {
		t.Fatal(err)
	}
	old := signerStatus
	t.Cleanup(func() { signerStatus = old })
	var st signer.Status
	var err error
	signerStatus = func(context.Context) (signer.Status, error) { return st, err }
	if row, _ := checkSigner(context.Background(), s.opts); !row.OK || !row.Warn {
		t.Fatalf("no key: %+v", row)
	}
	_ = json.Unmarshal([]byte(`{"hasKey":true}`), &st)
	if row, _ := checkSigner(context.Background(), s.opts); !row.OK || row.Warn {
		t.Fatalf("working: %+v", row)
	}
	err = errors.New("connection refused")
	if row, _ := checkSigner(context.Background(), s.opts); row.OK {
		t.Fatalf("down: %+v", row)
	}
}
