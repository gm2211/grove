package cli

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/install"
	"github.com/gm2211/grove/internal/server"
)

func TestBrokerFetchReadsItsCredentialOnceFound(t *testing.T) {
	var auth, made []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/broker/entries" {
			http.NotFound(w, r)
			return
		}
		auth = append(auth, r.Header.Get("Authorization"))
		made = append(made, r.Header.Get(server.BrokerCAMadeHeader))
		w.Write([]byte(`{"entries":[]}`))
	}))
	defer srv.Close()

	reads := 0
	stored := false
	caMade := time.Date(2026, 11, 22, 5, 24, 5, 0, time.UTC)
	fetch := brokerFetch(srv.URL, caMade, func(context.Context) (string, error) {
		reads++
		if !stored {
			return "", errors.New("no broker credential in Keychain")
		}
		return "broker-token", nil
	}, nil, nil, nil)
	ctx := context.Background()
	if _, err := fetch(ctx); err == nil {
		t.Fatal("fetch without a credential succeeded")
	}
	if len(auth) != 0 {
		t.Fatal("called the control plane without a credential")
	}
	stored = true
	for i := 0; i < 3; i++ {
		if _, err := fetch(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if reads != 2 {
		t.Errorf("Keychain read %d times, want once more after the credential appeared", reads)
	}
	for _, a := range auth {
		if a != "Bearer broker-token" {
			t.Errorf("Authorization = %q", a)
		}
	}
	// Every sync tells the control plane when this broker made its CA, so it can rebuild the VMs
	// that booted trusting an older one.
	for _, m := range made {
		if m != "2026-11-22T05:24:05Z" {
			t.Errorf("%s = %q, want the CA's creation time", server.BrokerCAMadeHeader, m)
		}
	}
}

type brokerTartRunner struct{ ran []string }

func (r *brokerTartRunner) Run(_ context.Context, name string, args ...string) (string, string, error) {
	r.ran = append(r.ran, name+" "+strings.Join(args, " "))
	const vm = "orchard-vm-a-0b1e5a3c-1f0e-4c56-9d2a-6f3c2b1a0d9e-0"
	if len(args) > 0 && args[0] == "list" {
		return `[{"Name":"` + vm + `","Source":"local","Running":true}]`, "", nil
	}
	return "192.168.64.5\n", "", nil
}

// The broker asks the worker's own Tart, by absolute path: the Grove Tart shim the worker daemon's
// wrapper puts first on PATH, never a bare `tart` (Homebrew's, or whatever launchd's PATH finds).
func TestBrokerSourcesRunOnlyTheGroveTart(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GROVE_CONFIG", "")
	shim := filepath.Join(home, ".config", "grove", "tart-bin", "tart")

	r := &brokerTartRunner{}
	src := brokerSources(r)
	if src.Bin != shim {
		t.Fatalf("Bin = %q, want the Grove Tart shim %q", src.Bin, shim)
	}
	addrs, failed := src.Sources(context.Background(), []string{"vm-a"})
	if addrs["vm-a"] != netip.MustParseAddr("192.168.64.5") || len(failed) != 0 {
		t.Fatalf("addrs %v, failed %v", addrs, failed)
	}
	if len(r.ran) != 2 {
		t.Fatalf("ran %q, want a list and an ip", r.ran)
	}
	for _, c := range r.ran {
		if !strings.HasPrefix(c, shim+" ") {
			t.Errorf("ran %q, want only %s", c, shim)
		}
	}
}

// A request `grove doctor --fix` left in the worker request file rides every sync as the
// Grove-Worker-Request header until the control plane answers with its id; the file is then
// deleted, and the report keeps the answer and the VMs for the waiter.
func TestBrokerFetch_SendsTheWorkerRequestUntilAnswered(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	dir := t.TempDir()
	oldReq, oldRep := brokerRequestPath, brokerNotJoinedPath
	t.Cleanup(func() { brokerRequestPath, brokerNotJoinedPath = oldReq, oldRep })
	brokerRequestPath = filepath.Join(dir, "credentials", "worker-request.json")
	brokerNotJoinedPath = filepath.Join(dir, "not-joined.json")
	var headers []string
	answer := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers = append(headers, r.Header.Get(server.WorkerRequestHeader))
		body := `{"entries":[],"vms":[{"name":"vm-a","status":"running","nodeReady":false}]`
		if answer {
			body += `,"rejoin":{"id":"` + id + `","accepted":true,"vms":["vm-a"]}`
		}
		w.Write([]byte(body + "}"))
	}))
	defer srv.Close()
	fetch := brokerFetch(srv.URL, time.Time{}, func(context.Context) (string, error) { return "t", nil }, nil, nil, nil)
	ctx := context.Background()
	if _, err := fetch(ctx); err != nil {
		t.Fatal(err)
	}
	if err := install.WriteWorkerRequest(brokerRequestPath, install.WorkerRequest{ID: id, Rejoin: true}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ { // not answered yet: sent again
		if _, err := fetch(ctx); err != nil {
			t.Fatal(err)
		}
	}
	answer = true
	if _, err := fetch(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := fetch(ctx); err != nil { // after the file is gone: nothing sent
		t.Fatal(err)
	}
	want := []string{"", "rejoin=" + id, "rejoin=" + id, "rejoin=" + id, ""}
	if strings.Join(headers, "|") != strings.Join(want, "|") {
		t.Fatalf("headers = %q, want %q", headers, want)
	}
	if _, err := os.Stat(brokerRequestPath); !os.IsNotExist(err) {
		t.Errorf("the answered request file is still there: %v", err)
	}
	data, _ := os.ReadFile(brokerNotJoinedPath)
	if !strings.Contains(string(data), `"rejoin"`) || !strings.Contains(string(data), "vm-a") {
		t.Errorf("report lacks the answer or the VMs: %s", data)
	}
}

// A request file that is a symlink is not followed.
func TestBrokerFetch_IgnoresASymlinkedRequestFile(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	dir := t.TempDir()
	oldReq, oldRep := brokerRequestPath, brokerNotJoinedPath
	t.Cleanup(func() { brokerRequestPath, brokerNotJoinedPath = oldReq, oldRep })
	real := filepath.Join(dir, "real.json")
	os.WriteFile(real, []byte(`{"id":"`+id+`","rejoin":true}`), 0o600)
	brokerRequestPath = filepath.Join(dir, "worker-request.json")
	brokerNotJoinedPath = ""
	os.Symlink(real, brokerRequestPath)
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get(server.WorkerRequestHeader))
		w.Write([]byte(`{"entries":[]}`))
	}))
	defer srv.Close()
	fetch := brokerFetch(srv.URL, time.Time{}, func(context.Context) (string, error) { return "t", nil }, nil, nil, nil)
	if _, err := fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "" {
		t.Fatalf("sent %q for a symlinked request file", got)
	}
}

// A probe request rides every sync until the control plane's answer is Done: the progress answers
// leave the file; the report keeps the last answer for the waiter. With a rejoin asked for too, the
// file goes only once both have their answers.
func TestBrokerFetch_ProbeRequestStaysUntilTheAnswerIsDone(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	dir := t.TempDir()
	oldReq, oldRep := brokerRequestPath, brokerNotJoinedPath
	t.Cleanup(func() { brokerRequestPath, brokerNotJoinedPath = oldReq, oldRep })
	brokerRequestPath = filepath.Join(dir, "credentials", "worker-request.json")
	brokerNotJoinedPath = filepath.Join(dir, "not-joined.json")
	var headers []string
	answers := []string{"", `,"probe":{"id":"` + id + `","done":false}`, `,"probe":{"id":"` + id + `","done":true,"vms":[{"vm":"vm-a","pool":"linux","status":"ok"}]}`, ""}
	rejoin := ""
	call := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers = append(headers, r.Header.Get(server.WorkerRequestHeader))
		w.Write([]byte(`{"entries":[]` + rejoin + answers[call] + "}"))
		call++
	}))
	defer srv.Close()
	fetch := brokerFetch(srv.URL, time.Time{}, func(context.Context) (string, error) { return "t", nil }, nil, nil, nil)
	ctx := context.Background()
	if err := install.WriteWorkerRequest(brokerRequestPath, install.WorkerRequest{ID: id, Probe: true}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ { // no answer, then a progress answer: the file stays
		if _, err := fetch(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(brokerRequestPath); err != nil {
			t.Fatalf("the request was deleted before the answer was done (sync %d): %v", i, err)
		}
	}
	if _, err := fetch(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(brokerRequestPath); !os.IsNotExist(err) {
		t.Errorf("the finished request file is still there: %v", err)
	}
	if _, err := fetch(ctx); err != nil { // nothing sent; the report keeps the final answer
		t.Fatal(err)
	}
	want := []string{"probe=" + id, "probe=" + id, "probe=" + id, ""}
	if strings.Join(headers, "|") != strings.Join(want, "|") {
		t.Fatalf("headers = %q, want %q", headers, want)
	}
	data, _ := os.ReadFile(brokerNotJoinedPath)
	if !strings.Contains(string(data), `"probe"`) || !strings.Contains(string(data), `"done":true`) || !strings.Contains(string(data), "vm-a") {
		t.Errorf("report lacks the probe answer: %s", data)
	}

	// Both kinds: the probe is done but the rejoin has no answer, so the file stays.
	headers, call = nil, 2
	if err := install.WriteWorkerRequest(brokerRequestPath, install.WorkerRequest{ID: id, Rejoin: true, Probe: true}); err != nil {
		t.Fatal(err)
	}
	fetch = brokerFetch(srv.URL, time.Time{}, func(context.Context) (string, error) { return "t", nil }, nil, nil, nil)
	if _, err := fetch(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(brokerRequestPath); err != nil {
		t.Fatalf("the request was deleted with no rejoin answer: %v", err)
	}
	if len(headers) != 1 || headers[0] != "rejoin="+id+",probe="+id {
		t.Fatalf("headers = %q", headers)
	}
}
