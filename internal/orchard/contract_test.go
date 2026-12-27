package orchard

// Contract tests: VM parsing against JSON shaped like GET /v1/vms. Key names come from the JSON
// tags of the fork's v1.VM and its api/openapi.yaml.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	v1 "github.com/cirruslabs/orchard/pkg/resource/v1"
)

const vmsFixture = "testdata/contract/vms-list.json"

func readVMsFixture(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(vmsFixture)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestContract_ListVMs(t *testing.T) {
	body := readVMsFixture(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/vms" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	c, err := New(srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.ListVMs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		name, status, worker, message string
		restarts                      uint64
		started                       time.Time
	}{
		{name: "linux-studio-0", status: "running", worker: "studio", started: time.Date(2026, 12, 26, 10, 1, 0, 0, time.UTC)},
		{name: "linux-studio-1", status: "pending"},
		{name: "linux-studio-2", status: "failed", worker: "studio", restarts: 3, message: "VM exited unexpectedly"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d VMs, want %d", len(got), len(want))
	}
	created := time.Date(2026, 12, 26, 10, 0, 0, 123456000, time.UTC)
	for i, w := range want {
		g := got[i]
		if g.Name != w.name || g.Status != w.status || g.Worker != w.worker || g.StatusMessage != w.message ||
			g.RestartCount != w.restarts || !g.StartedAt.Equal(w.started) {
			t.Errorf("VM %d = %+v, want %+v", i, g, w)
		}
		if !g.CreatedAt.Equal(created) || g.TTL != 24*time.Hour {
			t.Errorf("%s: CreatedAt, TTL = %v, %v, want %v, 24h", g.Name, g.CreatedAt, g.TTL, created)
		}
		if g.Labels[v1.LabelWorkerName] != "studio" {
			t.Errorf("%s: labels = %v", g.Name, g.Labels)
		}
	}
}

// Every key fleet's busy and health logic depends on must be in the shape Orchard sends it in.
// Orchard omits zero values, so some are only on some VMs.
func TestContract_FieldsFleetReadsExist(t *testing.T) {
	var vms []map[string]any
	if err := json.Unmarshal(readVMsFixture(t), &vms); err != nil {
		t.Fatal(err)
	}
	for key, everyVM := range map[string]bool{
		"name": true, "status": true, "createdAt": true, "labels": true,
		"worker": false, "restart_count": false, "ttl_seconds": false,
		"started_at": false, "status_message": false,
	} {
		n := 0
		for _, vm := range vms {
			if _, ok := vm[key]; ok {
				n++
			}
		}
		if n == 0 || (everyVM && n != len(vms)) {
			t.Errorf("%s: key %q is on %d of %d VMs", vmsFixture, key, n, len(vms))
		}
	}
}

// The fixture holds no key v1.VM doesn't know, so none is made up.
func TestContract_FixtureMatchesV1VM(t *testing.T) {
	d := json.NewDecoder(bytes.NewReader(readVMsFixture(t)))
	d.DisallowUnknownFields()
	if err := d.Decode(new([]v1.VM)); err != nil {
		t.Fatal(err)
	}
}
