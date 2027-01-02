package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/install"
	"github.com/gm2211/grove/internal/signer"
)

const signerTestCommit = "0123456789abcdef0123456789abcdef01234567"

// fakeSigner serves st on a socket and returns the uploads asked of it.
func fakeSigner(t *testing.T, st signer.Status) *[]signer.Request {
	t.Helper()
	dir, err := os.MkdirTemp("", "gs") // a socket's path has to be short
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	var got []signer.Request
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(st) })
	mux.HandleFunc("POST /uploads", func(w http.ResponseWriter, r *http.Request) {
		var req signer.Request
		_ = json.NewDecoder(r.Body).Decode(&req)
		got = append(got, req)
		_ = json.NewEncoder(w).Encode(signer.Upload{App: req.App, Version: "1.2.0", Build: "7", Commit: signerTestCommit})
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(l)
	old := signerClient
	signerClient = func() signer.Client { return signer.Client{Socket: l.Addr().String()} }
	t.Cleanup(func() { signerClient = old; srv.Close(); os.RemoveAll(dir) })
	return &got
}

func TestSignerShip_SaysNoBeforeBuilding(t *testing.T) {
	app := signer.App{Name: "demo-ios", Repo: "https://github.com/acme/demo", Build: "make B={build}", Artifact: "a.tar.gz"}
	done := signer.Upload{App: "demo-ios", Version: "1.2.0", Build: "7", Commit: signerTestCommit, State: signer.Uploaded}
	for name, tc := range map[string]struct {
		st   signer.Status
		args []string
		want string
	}{
		"unknown app":      {signer.Status{HasKey: true}, []string{"demo-ios"}, "has no app"},
		"no key":           {signer.Status{Apps: []signer.App{app}}, []string{"demo-ios"}, "no App Store Connect key"},
		"already uploaded": {signer.Status{HasKey: true, Apps: []signer.App{app}, Uploads: []signer.Upload{done}}, []string{"demo-ios", "--commit", signerTestCommit, "--build", "9"}, "already uploaded"},
	} {
		t.Run(name, func(t *testing.T) {
			got := fakeSigner(t, tc.st)
			out, err := runRoot(t, append([]string{"signer", "ship"}, tc.args...)...)
			if err != nil {
				out += err.Error()
			}
			if !strings.Contains(out, tc.want) || len(*got) != 0 {
				t.Fatalf("said %q and asked for %d uploads; want %q and none", out, len(*got), tc.want)
			}
		})
	}
}

type jobAnswers []func() (*dispatch.Job, error)

func (a *jobAnswers) GetJob(context.Context, string) (*dispatch.Job, error) {
	next := (*a)[0]
	if len(*a) > 1 {
		*a = (*a)[1:]
	}
	return next()
}

func TestWaitForBuild(t *testing.T) {
	old := signerPoll
	signerPoll = 0
	t.Cleanup(func() { signerPoll = old })
	is := func(s dispatch.Status, files ...string) func() (*dispatch.Job, error) {
		j := &dispatch.Job{Status: s}
		for _, f := range files {
			j.Artifacts = append(j.Artifacts, dispatch.Artifact{Path: f})
		}
		return func() (*dispatch.Job, error) { return j, nil }
	}
	down := func() (*dispatch.Job, error) { return nil, errors.New("connection refused") }
	wait := func(a ...func() (*dispatch.Job, error)) error {
		answers := jobAnswers(a)
		return waitForBuild(context.Background(), &answers, "j", "a.tar.gz")
	}
	if err := wait(is(dispatch.StatusPending), down, is(dispatch.StatusRunning), is(dispatch.StatusSuccess), is(dispatch.StatusSuccess, "a.tar.gz")); err != nil {
		t.Errorf("a build through a restart of grove: %v", err)
	}
	for name, err := range map[string]error{
		"failed":    wait(is(dispatch.StatusRunning), is(dispatch.StatusFailed)),
		"grove off": wait(down),
		"no file":   wait(is(dispatch.StatusSuccess, "other.tar.gz")),
	} {
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestSignerApps_OnlyAsks(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte(`{"version":1,"apps":[{"name":"x"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runRoot(t, "signer", "apps", bad); err == nil {
		t.Fatal("a bad list was taken")
	}
	good := filepath.Join(t.TempDir(), "good.json")
	if err := os.WriteFile(good, []byte(`{"version":1,"apps":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := runRoot(t, "signer", "apps", good); err != nil || !strings.Contains(out, "grove doctor --fix") {
		t.Fatalf("%q, %v", out, err)
	}
	if _, err := os.Stat(install.SignerWantedPath(install.Options{})); err != nil {
		t.Fatal(err)
	}
}
