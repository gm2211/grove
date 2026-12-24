package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/privatejob"
)

// privatePools is an offline macOS pool with one model, an isolated one, and a shared one.
func privatePools() []PoolConfig {
	return []PoolConfig{
		{Name: "private", OS: "darwin", Isolated: true, Offline: true, PrivateModels: []string{"qwen3-14b"}},
		{Name: "sealed", OS: "darwin", Isolated: true, PrivateModels: []string{"qwen3-14b"}},
		{Name: "linux"},
	}
}

func newPrivateService(t *testing.T, keys *privatejob.Keys) (*service, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.json")
	svc, err := New(fakeWithReadyPools(), Options{StorePath: path, StatusTTL: time.Millisecond, Pools: privatePools(), PrivateKeys: keys})
	if err != nil {
		t.Fatal(err)
	}
	return svc.(*service), path
}

// privateJob is a well-formed private job: its words sealed under key.
func privateJob(t *testing.T, words string) (JobRequest, []byte) {
	t.Helper()
	ticket, err := privatejob.NewTicket()
	if err != nil {
		t.Fatal(err)
	}
	key, err := privatejob.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	frame, err := privatejob.Seal(key, ticket, privatejob.In, 0, true, []byte(words))
	if err != nil {
		t.Fatal(err)
	}
	return JobRequest{
		Pool:      "private",
		Requester: "argos",
		Private:   &Private{Model: "qwen3-14b", Ticket: ticket, Input: frame, Key: append([]byte(nil), key...)},
	}, key
}

// TestSubmitPrivate_KeepsOnlyBookkeeping: a private job's key and input go into Keys and nowhere
// else: not the payload, not meta, not the record on disk, not the answer.
func TestSubmitPrivate_KeepsOnlyBookkeeping(t *testing.T) {
	keys := privatejob.NewKeys()
	svc, path := newPrivateService(t, keys)
	nc := svc.nomad.(*fakeNomad)
	req, key := privateJob(t, "my bank balance is 1234")
	ticket, input := req.Private.Ticket, req.Private.Input

	job, created, err := svc.Submit(context.Background(), req)
	if err != nil || !created {
		t.Fatalf("Submit: %v %v", created, err)
	}
	if len(nc.dispatchCalls) != 1 {
		t.Fatalf("%d dispatches", len(nc.dispatchCalls))
	}
	call := nc.dispatchCalls[0]
	if call.jobName != "grove-shell-private" || string(call.payload) != PrivatePayload {
		t.Fatalf("dispatched %s with payload %q", call.jobName, call.payload)
	}
	if call.meta[metaPrivateTicket] != ticket || call.meta[metaPrivateModel] != "qwen3-14b" || call.meta["retry_lost"] != "false" {
		t.Fatalf("meta %v", call.meta)
	}
	answer, _ := json.Marshal(job)
	disk, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	metaJSON, _ := json.Marshal(call.meta)
	for where, b := range map[string][]byte{"meta": metaJSON, "payload": call.payload, "answer": answer, "jobs.json": disk} {
		if bytes.Contains(b, []byte(input)) || bytes.Contains(b, []byte("bank")) {
			t.Fatalf("the input is in the %s", where)
		}
		for _, enc := range [][]byte{key, []byte(jsonBytes(key))} {
			if bytes.Contains(b, enc) {
				t.Fatalf("the key is in the %s", where)
			}
		}
	}
	got, gotInput, ok := keys.TakeWithInput(ticket)
	if !ok || !bytes.Equal(got, key) || gotInput != input {
		t.Fatal("Keys does not hold the job's key and input")
	}
	for _, b := range req.Private.Key {
		if b != 0 {
			t.Fatal("Submit left the caller's copy of the key in place")
		}
	}
}

func jsonBytes(b []byte) string {
	s, _ := json.Marshal(b)
	return strings.Trim(string(s), `"`)
}

// TestSubmitPrivate_RefusesWhatAdmitRefuses: the pool must be offline, and the job may carry
// nothing grove would keep in the clear; a refused job is never dispatched and holds no key.
func TestSubmitPrivate_RefusesWhatAdmitRefuses(t *testing.T) {
	keys := privatejob.NewKeys()
	svc, _ := newPrivateService(t, keys)
	nc := svc.nomad.(*fakeNomad)
	tr := true
	cases := map[string]func(*JobRequest){
		"sealed pool":     func(r *JobRequest) { r.Pool = "sealed" },
		"linux pool":      func(r *JobRequest) { r.Pool = "linux" },
		"no pool":         func(r *JobRequest) { r.Pool = "" },
		"unknown model":   func(r *JobRequest) { r.Private.Model = "llama" },
		"script":          func(r *JobRequest) { r.Script = "cat" },
		"env":             func(r *JobRequest) { r.Env = map[string]string{"A": "b"} },
		"meta":            func(r *JobRequest) { r.Meta = map[string]string{"a": "b"} },
		"secrets":         func(r *JobRequest) { r.Secrets = []string{"X"} },
		"retry":           func(r *JobRequest) { r.RetryLost = &tr },
		"repo":            func(r *JobRequest) { r.Repo = "https://github.com/gm2211/grove" },
		"bad ticket":      func(r *JobRequest) { r.Private.Ticket = "x" },
		"short key":       func(r *JobRequest) { r.Private.Key = r.Private.Key[:16] },
		"plain input":     func(r *JobRequest) { r.Private.Input = "my bank balance" },
		"idempotency":     func(r *JobRequest) { r.IdempotencyKey = "k" },
		"kind":            func(r *JobRequest) { r.Kind = KindBuild },
		"free requester":  func(r *JobRequest) { r.Requester = "my bank balance" },
		"model with path": func(r *JobRequest) { r.Private.Model = "../x" },
	}
	for name, mutate := range cases {
		req, _ := privateJob(t, "words")
		mutate(&req)
		if _, _, err := svc.Submit(context.Background(), req); err == nil {
			t.Errorf("%s: admitted", name)
		}
		if keys.Held() != 0 {
			t.Fatalf("%s: a refused job left a key held", name)
		}
	}
	if len(nc.dispatchCalls) != 0 {
		t.Fatalf("a refused private job was dispatched (%d)", len(nc.dispatchCalls))
	}
}

// TestSubmitPrivate_NoKeysNoPrivateJobs and a failed dispatch forgets the key.
func TestSubmitPrivate_DispatchFailureForgetsTheKey(t *testing.T) {
	keys := privatejob.NewKeys()
	svc, _ := newPrivateService(t, keys)
	svc.nomad.(*fakeNomad).dispatchErr = os.ErrDeadlineExceeded
	req, _ := privateJob(t, "words")
	if _, _, err := svc.Submit(context.Background(), req); err == nil {
		t.Fatal("a failed dispatch reported success")
	}
	if keys.Held() != 0 {
		t.Fatal("a job that was never dispatched left its key held")
	}

	none, _ := newPrivateService(t, nil)
	req, _ = privateJob(t, "words")
	if _, _, err := none.Submit(context.Background(), req); err != ErrNoPrivateKeys {
		t.Fatalf("no key store: err = %v", err)
	}
}

// TestCancelPrivate_ForgetsTheKey: a private job cancelled before its runner took the key leaves
// none behind.
func TestCancelPrivate_ForgetsTheKey(t *testing.T) {
	keys := privatejob.NewKeys()
	svc, _ := newPrivateService(t, keys)
	req, _ := privateJob(t, "words")
	job, _, err := svc.Submit(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if keys.Held() != 1 {
		t.Fatalf("held %d", keys.Held())
	}
	if err := svc.Cancel(context.Background(), job.ID); err != nil {
		t.Fatal(err)
	}
	if keys.Held() != 0 {
		t.Fatal("a cancelled private job's key is still held")
	}
}
