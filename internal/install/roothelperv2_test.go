package install

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// v2Env is helperEnv plus the paths version 2 writes: a LaunchDaemons directory, root's log
// directory, the user's home, and a chown that records instead of needing root.
type v2Env struct {
	uid     uint32
	r       *pfRunner
	daemons string
	logs    string
	home    string
	chowns  []string
}

func newV2Env(t *testing.T) *v2Env {
	t.Helper()
	uid, r := helperEnv(t)
	e := &v2Env{uid: uid, r: r, daemons: t.TempDir(), logs: filepath.Join(t.TempDir(), "grove"), home: t.TempDir()}
	oldLogs, oldDaemons, oldChown, oldHome := rootHelperLogRoot, rootHelperDaemonsDir, rootHelperChown, rootHelperUserHome
	t.Cleanup(func() {
		rootHelperLogRoot, rootHelperDaemonsDir, rootHelperChown, rootHelperUserHome = oldLogs, oldDaemons, oldChown, oldHome
	})
	rootHelperLogRoot, rootHelperDaemonsDir = e.logs, e.daemons
	rootHelperChown = func(path string, uid, gid int) error {
		e.chowns = append(e.chowns, fmt.Sprintf("%s %d:%d", path, uid, gid))
		return nil
	}
	rootHelperUserHome = func(RootHelperConfig) (string, error) { return e.home, nil }
	return e
}

func (e *v2Env) daemon(label string) RootHelperDaemonV2 {
	switch label {
	case orchardWorkerLabel:
		return RootHelperDaemonV2{Label: label, Program: e.home + "/.config/grove/orchard-worker.sh", WorkingDir: e.home}
	default:
		return RootHelperDaemonV2{Label: label, Program: "/opt/homebrew/bin/grove", Args: []string{"broker", "--server", "https://cp.tailnet.ts.net:6120"}, WorkingDir: e.home}
	}
}

func v2Body(t *testing.T, req RootHelperRequest) string {
	t.Helper()
	req.Version = rootHelperVersionV2
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (e *v2Env) launchctl() []string {
	var out []string
	for _, c := range e.r.Calls {
		// com.grove.pf-vm is the older firewall daemon, which every pass looks for on the real disk.
		if c.Name == "/bin/launchctl" && !strings.Contains(c.String(), "pf-vm") {
			out = append(out, c.String())
		}
	}
	return out
}

func TestHelperV2InstallsBothDaemons(t *testing.T) {
	e := newV2Env(t)
	writeRequest(t, e.uid, v2Body(t, RootHelperRequest{Daemons: []RootHelperDaemonV2{e.daemon(orchardWorkerLabel), e.daemon(brokerLabel)}}))
	st := applyStatus(t, e.r)
	if !containsInt(st.Accepts, 1) || !containsInt(st.Accepts, 2) {
		t.Fatalf("accepts %v", st.Accepts)
	}
	if st.V2 == nil || !st.V2.Done || st.V2.Error != "" || len(st.V2.Daemons) != 2 {
		t.Fatalf("status %+v", st.V2)
	}
	for _, label := range []string{orchardWorkerLabel, brokerLabel} {
		path := filepath.Join(e.daemons, label+".plist")
		plist := mustRead(t, path)
		name := helperDaemonNames[label]
		for _, want := range []string{
			"<key>Label</key>\n\t<string>" + label + "</string>",
			"<key>UserName</key>\n\t<string>argos</string>",
			"<key>SessionCreate</key>",
			"<key>KeepAlive</key>\n\t<true/>",
			"<key>RunAtLoad</key>\n\t<true/>",
			"<string>" + filepath.Join(e.logs, "argos", name+".log") + "</string>",
			"<string>" + filepath.Join(e.logs, "argos", name+".err.log") + "</string>",
		} {
			if !strings.Contains(plist, want) {
				t.Errorf("%s plist lacks %q:\n%s", label, want, plist)
			}
		}
		for _, banned := range []string{"GroupName", "InitGroups", "<key>UID</key>", "<string>root</string>", "UserName</key>\n\t<string>root"} {
			if strings.Contains(plist, banned) {
				t.Errorf("%s plist has %q", label, banned)
			}
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o644 {
			t.Errorf("%s mode %v %v", path, info, err)
		}
		// Logs exist, created by the helper, handed to the user.
		for _, l := range []string{name + ".log", name + ".err.log"} {
			if _, err := os.Stat(filepath.Join(e.logs, "argos", l)); err != nil {
				t.Errorf("log %s: %v", l, err)
			}
		}
	}
	if !strings.Contains(mustRead(t, filepath.Join(e.daemons, orchardWorkerLabel+".plist")), orchardWorkerBundleID) {
		t.Error("the worker's fixed bundle identifier is missing")
	}
	var handed int
	for _, c := range e.chowns {
		if strings.HasSuffix(c, fmt.Sprintf(" %d:-1", e.uid)) {
			handed++
		}
	}
	if handed != 4 {
		t.Errorf("log files handed to the user: %d (%v)", handed, e.chowns)
	}

	// launchctl, in order, for each daemon: gui bootout, system bootout, bootstrap, then a print.
	calls := e.launchctl()
	for _, label := range []string{orchardWorkerLabel, brokerLabel} {
		path := filepath.Join(e.daemons, label+".plist")
		want := []string{
			fmt.Sprintf("/bin/launchctl bootout gui/%d/%s", e.uid, label),
			"/bin/launchctl bootout system/" + label,
			"/bin/launchctl bootstrap system " + path,
		}
		last := -1
		for _, w := range want {
			found := -1
			for i := last + 1; i < len(calls); i++ {
				if calls[i] == w {
					found = i
					break
				}
			}
			if found < 0 {
				t.Fatalf("missing or out of order %q in %v", w, calls)
			}
			last = found
		}
	}
	t.Logf("sample plist the helper renders (broker):\n%s", mustRead(t, filepath.Join(e.daemons, brokerLabel+".plist")))

	// The next pass (the helper repeats the last request every five minutes) restarts nothing.
	before := len(e.launchctl())
	st = applyStatus(t, e.r)
	if st.V2 == nil || !st.V2.Done {
		t.Fatalf("second pass %+v", st.V2)
	}
	for _, c := range e.launchctl()[before:] {
		if strings.Contains(c, "bootout") || strings.Contains(c, "bootstrap") {
			t.Errorf("second pass touched launchd: %s", c)
		}
	}
}

func TestHelperV2ReplacesAChangedPlist(t *testing.T) {
	e := newV2Env(t)
	d := e.daemon(brokerLabel)
	writeRequest(t, e.uid, v2Body(t, RootHelperRequest{Daemons: []RootHelperDaemonV2{d}}))
	applyStatus(t, e.r)
	d.Args = append(d.Args, "--other")
	writeRequest(t, e.uid, v2Body(t, RootHelperRequest{Daemons: []RootHelperDaemonV2{d}}))
	before := len(e.launchctl())
	st := applyStatus(t, e.r)
	if !st.V2.Done || !strings.Contains(mustRead(t, filepath.Join(e.daemons, brokerLabel+".plist")), "--other") {
		t.Fatalf("not replaced: %+v", st.V2)
	}
	if !containsString(e.launchctl()[before:], "/bin/launchctl bootstrap system "+filepath.Join(e.daemons, brokerLabel+".plist")) {
		t.Errorf("not reloaded: %v", e.launchctl()[before:])
	}
}

func containsString(xs []string, v string) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

// What the request holds is escaped into the plist; it can't add a key.
func TestHelperV2EscapesRequestText(t *testing.T) {
	e := newV2Env(t)
	d := e.daemon(brokerLabel)
	d.Args = []string{"x</string><key>GroupName</key><string>wheel", "a&b"}
	d.Env = map[string]string{"FOO": `</string><key>UserName</key><string>root`}
	writeRequest(t, e.uid, v2Body(t, RootHelperRequest{Daemons: []RootHelperDaemonV2{d}}))
	st := applyStatus(t, e.r)
	if !st.V2.Done {
		t.Fatalf("%+v", st.V2)
	}
	plist := mustRead(t, filepath.Join(e.daemons, brokerLabel+".plist"))
	if strings.Contains(plist, "<key>GroupName") || strings.Contains(plist, "<string>root") || strings.Count(plist, "<key>UserName</key>") != 1 {
		t.Fatalf("request text became markup:\n%s", plist)
	}
	if !strings.Contains(plist, "&lt;/string&gt;") || !strings.Contains(plist, "a&amp;b") {
		t.Fatalf("not escaped:\n%s", plist)
	}
}

func TestHelperV2RefusesBadRequests(t *testing.T) {
	yes, no := true, false
	raw := func(format string, a ...any) string { return fmt.Sprintf(format, a...) }
	cases := map[string]func(e *v2Env) string{
		"label outside the allowlist": func(e *v2Env) string {
			d := e.daemon(brokerLabel)
			d.Label = "com.grove.root-helper"
			return v2Body(t, RootHelperRequest{Daemons: []RootHelperDaemonV2{d}})
		},
		"another label": func(e *v2Env) string {
			d := e.daemon(brokerLabel)
			d.Label = "com.apple.something"
			return v2Body(t, RootHelperRequest{Daemons: []RootHelperDaemonV2{d}})
		},
		"retire outside the allowlist": func(e *v2Env) string {
			return v2Body(t, RootHelperRequest{Retire: []string{"com.grove.pf-vm"}})
		},
		"UserName field": func(e *v2Env) string {
			return raw(`{"version":2,"daemons":[{"label":%q,"program":"/bin/x","userName":"root"}]}`, brokerLabel)
		},
		"GroupName field": func(e *v2Env) string {
			return raw(`{"version":2,"daemons":[{"label":%q,"program":"/bin/x","groupName":"wheel"}]}`, brokerLabel)
		},
		"plist text": func(e *v2Env) string {
			return raw(`{"version":2,"plist":"<plist/>"}`)
		},
		"log path": func(e *v2Env) string {
			return raw(`{"version":2,"daemons":[{"label":%q,"program":"/bin/x","standardOutPath":"/etc/x"}]}`, brokerLabel)
		},
		"unknown top-level field": func(e *v2Env) string {
			return raw(`{"version":2,"keepAwake":true,"pmset":["-a","sleep","0"]}`)
		},
		"relative program": func(e *v2Env) string {
			d := e.daemon(brokerLabel)
			d.Program = "bin/grove"
			return v2Body(t, RootHelperRequest{Daemons: []RootHelperDaemonV2{d}})
		},
		"NUL in args": func(e *v2Env) string {
			d := e.daemon(brokerLabel)
			d.Args = []string{"a\x00b"}
			return v2Body(t, RootHelperRequest{Daemons: []RootHelperDaemonV2{d}})
		},
		"newline in program": func(e *v2Env) string {
			d := e.daemon(brokerLabel)
			d.Program = "/bin/x\ny"
			return v2Body(t, RootHelperRequest{Daemons: []RootHelperDaemonV2{d}})
		},
		"DYLD env": func(e *v2Env) string {
			d := e.daemon(brokerLabel)
			d.Env = map[string]string{"DYLD_INSERT_LIBRARIES": "/tmp/x.dylib"}
			return v2Body(t, RootHelperRequest{Daemons: []RootHelperDaemonV2{d}})
		},
		"LD env": func(e *v2Env) string {
			d := e.daemon(brokerLabel)
			d.Env = map[string]string{"LD_PRELOAD": "/tmp/x.so"}
			return v2Body(t, RootHelperRequest{Daemons: []RootHelperDaemonV2{d}})
		},
		"lowercase env key": func(e *v2Env) string {
			d := e.daemon(brokerLabel)
			d.Env = map[string]string{"path": "/x"}
			return v2Body(t, RootHelperRequest{Daemons: []RootHelperDaemonV2{d}})
		},
		"working dir outside the home": func(e *v2Env) string {
			d := e.daemon(brokerLabel)
			d.WorkingDir = "/etc"
			return v2Body(t, RootHelperRequest{Daemons: []RootHelperDaemonV2{d}})
		},
		"working dir that climbs out of the home": func(e *v2Env) string {
			d := e.daemon(brokerLabel)
			d.WorkingDir = e.home + "/../../etc"
			return v2Body(t, RootHelperRequest{Daemons: []RootHelperDaemonV2{d}})
		},
		"working dir that only shares a prefix": func(e *v2Env) string {
			d := e.daemon(brokerLabel)
			d.WorkingDir = e.home + "2"
			return v2Body(t, RootHelperRequest{Daemons: []RootHelperDaemonV2{d}})
		},
		"too many args": func(e *v2Env) string {
			d := e.daemon(brokerLabel)
			d.Args = make([]string, rootHelperMaxArgs+1)
			return v2Body(t, RootHelperRequest{Daemons: []RootHelperDaemonV2{d}})
		},
		"the same label twice": func(e *v2Env) string {
			return v2Body(t, RootHelperRequest{Daemons: []RootHelperDaemonV2{e.daemon(brokerLabel), e.daemon(brokerLabel)}})
		},
		"install and retire the same label": func(e *v2Env) string {
			return v2Body(t, RootHelperRequest{Daemons: []RootHelperDaemonV2{e.daemon(brokerLabel)}, Retire: []string{brokerLabel}})
		},
		"keepAwake false": func(e *v2Env) string { return v2Body(t, RootHelperRequest{KeepAwake: &no}) },
		"keepAwake not a bool": func(e *v2Env) string {
			return `{"version":2,"keepAwake":"yes"}`
		},
		"firewall in a version 2 request": func(e *v2Env) string {
			return v2Body(t, RootHelperRequest{Firewall: &RootHelperFirewallV1{Rules: newRules}, KeepAwake: &yes})
		},
		"daemons in a version 1 request": func(e *v2Env) string {
			b, _ := json.Marshal(RootHelperRequest{Version: 1, Daemons: []RootHelperDaemonV2{e.daemon(brokerLabel)}})
			return string(b)
		},
		"version 3": func(e *v2Env) string {
			return raw(`{"version":3,"keepAwake":true}`)
		},
		"nothing asked": func(e *v2Env) string { return `{"version":2}` },
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			e := newV2Env(t)
			_ = os.WriteFile(rootHelperLastGood(), []byte(oldRules), 0o600)
			writeRequest(t, e.uid, body(e))
			st := applyStatus(t, e.r)
			failed := st.Error != "" || (st.V2 != nil && !st.V2.Done && st.V2.Error != "")
			if !failed {
				t.Fatalf("accepted: %+v", st)
			}
			if st.V2 != nil && len(st.V2.Daemons) > 0 {
				t.Fatalf("did something: %+v", st.V2)
			}
			for _, c := range e.launchctl() {
				if strings.Contains(c, "bootstrap") {
					t.Errorf("loaded a job for a refused request: %s", c)
				}
			}
			for _, c := range e.r.Calls {
				if c.Name == "/usr/bin/pmset" && len(c.Args) > 1 {
					t.Errorf("ran pmset for a refused request: %s", c)
				}
			}
			if entries, _ := os.ReadDir(e.daemons); len(entries) != 0 {
				t.Errorf("wrote %d files into LaunchDaemons", len(entries))
			}
			if _, err := os.Stat(e.logs); err == nil {
				t.Error("made log files for a refused request")
			}
			// The firewall stays as it was.
			if !st.Loaded || st.RulesSHA256 != sha256Hex(oldRules) {
				t.Errorf("firewall disturbed: %+v", st)
			}
			// Errors never echo what was asked for.
			for _, secret := range []string{"x.dylib", "/tmp/x.so", "wheel", "/etc/x", "com.apple.something"} {
				if strings.Contains(st.Error, secret) || (st.V2 != nil && strings.Contains(st.V2.Error, secret)) {
					t.Errorf("status echoes %q: %+v", secret, st)
				}
			}
		})
	}
}

func TestHelperV2RefusesARequestNotTheUsers(t *testing.T) {
	t.Run("symlink", func(t *testing.T) {
		e := newV2Env(t)
		target := filepath.Join(t.TempDir(), "r.json")
		_ = os.WriteFile(target, []byte(v2Body(t, RootHelperRequest{Daemons: []RootHelperDaemonV2{e.daemon(brokerLabel)}})), 0o600)
		if err := os.Symlink(target, rootHelperRequest()); err != nil {
			t.Fatal(err)
		}
		st := applyStatus(t, e.r)
		if st.Error == "" || st.V2 != nil {
			t.Fatalf("status %+v", st)
		}
	})
	if os.Getuid() == 0 {
		t.Run("another user's file", func(t *testing.T) {
			e := newV2Env(t)
			writeRequest(t, e.uid, v2Body(t, RootHelperRequest{Daemons: []RootHelperDaemonV2{e.daemon(brokerLabel)}}))
			_ = os.Chown(rootHelperRequest(), 0, 0)
			st := applyStatus(t, e.r)
			if st.Error == "" || st.V2 != nil {
				t.Fatalf("status %+v", st)
			}
		})
	}
}

func TestHelperV2LogDirectoryIsRootsOrRefused(t *testing.T) {
	e := newV2Env(t)
	// A symlink where root's log directory should be: nothing is created through it.
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, e.logs); err != nil {
		t.Fatal(err)
	}
	writeRequest(t, e.uid, v2Body(t, RootHelperRequest{Daemons: []RootHelperDaemonV2{e.daemon(brokerLabel)}}))
	st := applyStatus(t, e.r)
	if st.V2 == nil || st.V2.Done || st.V2.Error == "" {
		t.Fatalf("%+v", st.V2)
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Fatalf("wrote through the symlink: %v", entries)
	}

	// A log file that is a symlink is refused too (O_NOFOLLOW), and what it points at stays as it was.
	e2 := newV2Env(t)
	dir := filepath.Join(e2.logs, "argos")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(t.TempDir(), "victim")
	_ = os.WriteFile(victim, []byte("keep"), 0o644)
	if err := os.Symlink(victim, filepath.Join(dir, "broker.log")); err != nil {
		t.Fatal(err)
	}
	writeRequest(t, e2.uid, v2Body(t, RootHelperRequest{Daemons: []RootHelperDaemonV2{e2.daemon(brokerLabel)}}))
	st = applyStatus(t, e2.r)
	if st.V2 == nil || st.V2.Done {
		t.Fatalf("%+v", st.V2)
	}
	if mustRead(t, victim) != "keep" {
		t.Fatal("followed a symlink")
	}
}

func TestHelperV2Retire(t *testing.T) {
	e := newV2Env(t)
	writeRequest(t, e.uid, v2Body(t, RootHelperRequest{Daemons: []RootHelperDaemonV2{e.daemon(orchardWorkerLabel), e.daemon(brokerLabel)}}))
	applyStatus(t, e.r)
	writeRequest(t, e.uid, v2Body(t, RootHelperRequest{Retire: []string{orchardWorkerLabel, brokerLabel}}))
	st := applyStatus(t, e.r)
	if !st.V2.Done || len(st.V2.Retired) != 2 {
		t.Fatalf("%+v", st.V2)
	}
	for _, label := range []string{orchardWorkerLabel, brokerLabel} {
		if _, err := os.Lstat(filepath.Join(e.daemons, label+".plist")); !os.IsNotExist(err) {
			t.Errorf("%s plist still there", label)
		}
		if !containsString(e.launchctl(), "/bin/launchctl bootout system/"+label) {
			t.Errorf("%s not booted out", label)
		}
	}
	// Retiring what is already gone is fine.
	if st := applyStatus(t, e.r); !st.V2.Done {
		t.Fatalf("%+v", st.V2)
	}

	// Something that isn't a regular file root owns is left alone.
	e3 := newV2Env(t)
	dir := filepath.Join(e3.daemons, brokerLabel+".plist")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeRequest(t, e3.uid, v2Body(t, RootHelperRequest{Retire: []string{brokerLabel}}))
	if st := applyStatus(t, e3.r); st.V2.Done || st.V2.Error == "" {
		t.Fatalf("%+v", st.V2)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal("removed a directory")
	}
}

type pmsetRunner struct {
	Runner
	disabled bool
	sets     int
}

func (p *pmsetRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	if name == "/usr/bin/pmset" {
		switch strings.Join(args, " ") {
		case "-g":
			if p.disabled {
				return " SleepDisabled\t\t1\n", "", nil
			}
			return " SleepDisabled\t\t0\n", "", nil
		case "-a disablesleep 1":
			p.disabled = true
			p.sets++
			return "", "", nil
		}
		return "", "", fmt.Errorf("pmset %v is not something the helper runs", args)
	}
	return p.Runner.Run(ctx, name, args...)
}

func TestHelperV2KeepAwake(t *testing.T) {
	e := newV2Env(t)
	yes := true
	p := &pmsetRunner{Runner: e.r}
	writeRequest(t, e.uid, v2Body(t, RootHelperRequest{KeepAwake: &yes}))
	st := applyStatus(t, p)
	if !st.V2.Done || !st.V2.KeepAwake || p.sets != 1 {
		t.Fatalf("%+v sets=%d", st.V2, p.sets)
	}
	if st := applyStatus(t, p); !st.V2.Done || p.sets != 1 {
		t.Fatalf("second pass %+v sets=%d", st.V2, p.sets)
	}
}

// A version 1 request is read as before, and a version 2 request next to the firewall leaves it be.
func TestHelperV2LeavesTheFirewallAlone(t *testing.T) {
	e := newV2Env(t)
	_ = os.WriteFile(rootHelperLastGood(), []byte(oldRules), 0o600)
	writeRequest(t, e.uid, requestJSON(newRules))
	if st := applyStatus(t, e.r); st.RulesSHA256 != sha256Hex(newRules) || st.V2 != nil {
		t.Fatalf("%+v", st)
	}
	yes := true
	writeRequest(t, e.uid, v2Body(t, RootHelperRequest{KeepAwake: &yes}))
	st := applyStatus(t, e.r)
	if st.RulesSHA256 != sha256Hex(newRules) || !st.Loaded || st.V2 == nil {
		t.Fatalf("%+v", st)
	}
}

// --- the user's side ---

// v2UserEnv is a scratch Mac whose root helper (version 2) is installed for the current user.
func v2UserEnv(t *testing.T) (*v2Env, *healEnv, Options) {
	t.Helper()
	u, err := user.Current()
	if err != nil || u.Username == "root" {
		t.Skip("workerUser refuses root")
	}
	v := newV2Env(t)
	cfg, _ := json.Marshal(RootHelperConfig{Version: 1, User: u.Username, UID: v.uid})
	if err := os.WriteFile(rootHelperConfigPath(), cfg, 0o644); err != nil {
		t.Fatal(err)
	}
	e := newHealEnv(t)
	e.r = v.r.FakeRunner
	opts := e.opts()
	opts.User = u.Username
	opts.Controller, opts.Token, opts.Hostname = "https://cp.tailnet.ts.net:6120", "worker-secret-6f32f988", "test-worker"
	opts.LaunchDaemons = v.daemons
	v.home = opts.Home
	rootHelperUserHome = func(RootHelperConfig) (string, error) { return opts.Home, nil }
	return v, e, opts
}

// helperStatus has the helper write its status, as its first pass does.
func helperStatus(t *testing.T, v *v2Env) {
	t.Helper()
	applyStatus(t, v.r)
}

func privilegedNames(steps []Step) []string {
	var out []string
	for _, s := range steps {
		if s.Privileged {
			out = append(out, s.Name)
		}
	}
	return out
}

func TestV2PlanHasNoRootSteps(t *testing.T) {
	v, e, opts := v2UserEnv(t)
	scriptTailscaleUp(e.r)
	scriptPinnedDownloads(e.r, opts)

	// No helper status yet (or a version 1 helper): the daemons and pmset are root steps.
	steps, err := BuildPlan(e.r, opts, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"worker-daemons", "disable-sleep"} {
		if !containsString(privilegedNames(steps), name) {
			t.Errorf("without a version 2 helper %s should be a root step: %v", name, privilegedNames(steps))
		}
	}
	b, _ := json.Marshal(RootHelperStatus{Version: 1, Accepts: []int{1}, User: opts.User, At: time.Now()})
	_ = os.WriteFile(rootHelperStatusPath(), b, 0o644)
	if RootHelperAcceptsV2(opts) {
		t.Fatal("a version 1 helper does not accept version 2")
	}

	helperStatus(t, v)
	if !RootHelperAcceptsV2(opts) {
		t.Fatal("version 2 helper not found")
	}
	steps, err = BuildPlan(e.r, opts, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"worker-daemons", "disable-sleep", "host-firewall"} {
		if !hasStep(steps, name) {
			t.Fatalf("plan lacks %s: %v", name, stepNames(steps))
		}
	}
	for _, name := range privilegedNames(steps) {
		if name == "worker-daemons" || name == "disable-sleep" || name == "host-firewall" || name == retireWorkerDaemonsStepName {
			t.Errorf("with a version 2 helper %s is still a root step", name)
		}
	}
	pending, err := PendingRootSteps(context.Background(), e.r, opts)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range pending {
		if s.Name != "retire-other-user-stacks" {
			t.Errorf("PendingRootSteps has %s", s.Name)
		}
	}
	// An admin's `sudo grove doctor --fix` renders them as root steps again, to run them itself.
	adminOpts := opts
	adminOpts.NoRootHelperV2 = true
	steps, err = BuildPlan(e.r, adminOpts, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !containsString(privilegedNames(steps), "worker-daemons") {
		t.Errorf("NoRootHelperV2 should bring the root steps back: %v", privilegedNames(steps))
	}
}

func TestV2NoRootBlockOrAdminTalk(t *testing.T) {
	v, e, opts := v2UserEnv(t)
	helperStatus(t, v)
	scriptTailscaleUp(e.r)
	scriptPinnedDownloads(e.r, opts)
	var out bytes.Buffer
	steps, err := BuildPlan(e.r, opts, &out)
	if err != nil {
		t.Fatal(err)
	}
	results, _ := RunPlan(context.Background(), steps, PlanOptions{Out: &out, DryRun: true})
	_ = results
	text := out.String()
	for _, banned := range []string{"[root]", "GROVE_ROOT_STEPS", "an admin", "An admin", "grove setup --user", "su -"} {
		if strings.Contains(text, banned) {
			t.Errorf("plan output with a version 2 helper says %q:\n%s", banned, text)
		}
	}
	for _, s := range steps {
		for _, banned := range []string{"admin", "setup --user"} {
			if strings.Contains(s.Description, banned) {
				t.Errorf("step %s describes itself with %q: %s", s.Name, banned, s.Description)
			}
		}
	}
	// And RunRootSteps has nothing to print.
	var rootOut bytes.Buffer
	pending, _ := PendingRootSteps(context.Background(), e.r, opts)
	if outcome, err := RunRootSteps(context.Background(), e.r, pending, RootOptions{Out: &rootOut, NoSudo: true}); err != nil || outcome != RootNone || rootOut.Len() != 0 {
		t.Errorf("outcome %v err %v out %q", outcome, err, rootOut.String())
	}
}

// With no version 2 helper there is one clear thing to do, and it names grove doctor --fix.
func TestV2MissingHelperSaysTheOneThing(t *testing.T) {
	_, e, opts := v2UserEnv(t)
	if err := os.Remove(rootHelperConfigPath()); err != nil {
		t.Fatal(err)
	}
	scriptTailscaleUp(e.r)
	scriptPinnedDownloads(e.r, opts)
	e.r.Script("launchctl print system/"+orchardWorkerLabel, FakeResult{Err: fmt.Errorf("not loaded")})
	c := checkWorkerDaemon(context.Background(), e.r, opts)
	if c.OK || !strings.Contains(c.Remediation, "sudo grove doctor --fix") || !strings.Contains(c.Remediation, "once") {
		t.Fatalf("%+v", c)
	}
	if strings.Count(c.Remediation, "doctor --fix") != 1 {
		t.Errorf("say it once: %q", c.Remediation)
	}
	if !strings.Contains(RootHelperNeededHint, "admin") || !strings.Contains(RootHelperNeededHint, "never asks") {
		t.Errorf("hint %q", RootHelperNeededHint)
	}
}

func TestV2DoctorNeverSaysAdmin(t *testing.T) {
	v, e, opts := v2UserEnv(t)
	helperStatus(t, v)
	e.r.Script("launchctl print system/"+orchardWorkerLabel, FakeResult{Err: fmt.Errorf("not loaded")})
	c := checkWorkerDaemon(context.Background(), e.r, opts)
	if c.OK || !strings.Contains(c.Remediation, "grove doctor --fix") {
		t.Fatalf("%+v", c)
	}
	for _, r := range []string{c.Remediation, checkHostFirewall(context.Background(), e.r, opts).Remediation, otherUsersWorkerFix()} {
		if strings.Contains(strings.ToLower(r), "admin") || strings.Contains(r, "setup --user") || strings.Contains(r, "sudo") {
			t.Errorf("remediation with a version 2 helper says admin: %q", r)
		}
	}
}

func TestV2AutoRootlessAndExplicitRootless(t *testing.T) {
	v, e, opts := v2UserEnv(t)
	e.r.Script("/usr/bin/id -Gn", FakeResult{Stdout: "staff everyone"})
	ctx := context.Background()

	if !AutoRootless(ctx, e.r, opts, io.Discard) {
		t.Fatal("without a helper a non-admin goes rootless")
	}
	helperStatus(t, v)
	if AutoRootless(ctx, e.r, opts, io.Discard) {
		t.Fatal("with a version 2 helper nobody needs rootless")
	}

	// A config.yaml that recorded the automatic choice gives way to daemons.
	if err := os.MkdirAll(filepath.Dir(configFilePath(opts)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configFilePath(opts), []byte("worker:\n  rootless: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	scriptTailscaleUp(e.r)
	scriptPinnedDownloads(e.r, opts)
	steps, err := BuildPlan(e.r, opts, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if hasStep(steps, "worker-agents") || !hasStep(steps, "worker-daemons") || !hasStep(steps, "worker-mode") {
		t.Errorf("config rootless should give way: %v", stepNames(steps))
	}

	// --rootless on the command line is honoured.
	opts.Rootless = true
	steps, err = BuildPlan(e.r, opts, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !hasStep(steps, "worker-agents") || hasStep(steps, "worker-daemons") {
		t.Errorf("explicit --rootless should stay rootless: %v", stepNames(steps))
	}
	if p := privilegedNames(steps); len(p) != 0 {
		t.Errorf("root steps in a rootless plan: %v", p)
	}
	_ = v
}

// The whole user-side path: the step asks the helper, the helper installs, the step's check passes.
func TestV2DaemonsStepEndToEnd(t *testing.T) {
	v, e, opts := v2UserEnv(t)
	helperStatus(t, v)
	ds := workerDaemons(opts)
	for _, d := range ds {
		e.r.Script("launchctl print system/"+d.Label, FakeResult{Stdout: "program = " + d.Program + "\n"})
	}
	step := workerDaemonsStep(e.r, opts, ds)
	if step.Privileged {
		t.Fatal("worker-daemons is a root step with a version 2 helper")
	}
	ctx := context.Background()
	if ok, _ := step.Check(ctx); ok {
		t.Fatal("check passed before anything was installed")
	}
	done := make(chan error, 1)
	go func() { done <- step.Apply(ctx) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(rootHelperRequest()); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no request written")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := RootHelperApply(ctx, v.r, "v", io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if ok, err := step.Check(ctx); !ok || err != nil {
		t.Fatalf("check after apply: %v %v", ok, err)
	}
	if c := checkWorkerDaemon(ctx, e.r, opts); !c.OK {
		t.Fatalf("doctor: %+v", c)
	}
	// What the helper wrote is what this grove renders through the helper's renderer.
	cfg, _ := RootHelperFor(opts)
	want, err := renderHelperDaemonPlist(cfg.User, helperDaemonRequest(ds[1]))
	if err != nil || mustRead(t, filepath.Join(v.daemons, brokerLabel+".plist")) != want {
		t.Fatalf("installed plist differs from the user's rendering (%v)", err)
	}
	// An admin-installed plist (the legacy shape) is also current: nothing restarts for it.
	legacy, _ := ds[1].Render()
	_ = os.WriteFile(filepath.Join(v.daemons, brokerLabel+".plist"), []byte(legacy), 0o644)
	if ok, _ := step.Check(ctx); !ok {
		t.Error("an admin-installed plist should satisfy the check")
	}
}

func TestV2RetireAndKeepAwakeStepsAreOrdinary(t *testing.T) {
	v, e, opts := v2UserEnv(t)
	helperStatus(t, v)
	ds := workerDaemons(opts)
	if s := retireWorkerDaemonsStep(e.r, opts, ds); s.Privileged || s.Name != retireWorkerDaemonsStepName {
		t.Errorf("retire step: %+v", s)
	}
	if s := workerSleepStep(e.r, opts); s.Privileged || s.Name != "disable-sleep" {
		t.Errorf("sleep step: %+v", s)
	}
}

func TestValidateRootHelperV2Home(t *testing.T) {
	d := RootHelperDaemonV2{Label: brokerLabel, Program: "/bin/x", WorkingDir: "/Users/argos/work"}
	req := RootHelperRequest{Version: 2, Daemons: []RootHelperDaemonV2{d}}
	if err := ValidateRootHelperV2(req, "/Users/argos"); err != nil {
		t.Fatal(err)
	}
	if err := ValidateRootHelperV2(req, "/Users/other"); err == nil {
		t.Fatal("working dir outside the home accepted")
	}
	if err := ValidateRootHelperV2(req, ""); err == nil {
		t.Fatal("working dir with no home accepted")
	}
}
