package nomad

// Contract tests: busy detection against JSON shaped like Nomad's documented responses
// (https://developer.hashicorp.com/nomad/api-docs/nodes), not hand-picked maps. The fixtures are
// in testdata/contract. node-read.json is the api.Node that both GET /v1/node/:id and
// `nomad node status -self -json` print.

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	nomadapi "github.com/hashicorp/nomad/api"
)

func contractFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "contract", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func contractJSON(t *testing.T, name string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(contractFixture(t, name), &v); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return v
}

// contractNode is one node served to the client: a list stub, its node and its allocations.
type contractNode struct {
	stub   map[string]any
	node   map[string]any
	allocs []byte
}

// newContractNode builds a node from the fixtures: the list stub with that status, and
// node-read.json, both given the node's own ID, name, status and meta.vm.
func newContractNode(t *testing.T, id, status, allocs string) contractNode {
	t.Helper()
	var stub map[string]any
	for _, s := range contractJSON(t, "nodes-list.json").([]any) {
		if m := s.(map[string]any); m["Status"] == status {
			stub = maps.Clone(m)
			break
		}
	}
	if stub == nil {
		t.Fatalf("nodes-list.json has no %q node", status)
	}
	node := contractJSON(t, "node-read.json").(map[string]any)
	for _, m := range []map[string]any{stub, node} {
		m["ID"], m["Name"], m["Status"] = id, "grove-"+id, status
	}
	node["Meta"] = map[string]any{"vm": id}
	n := contractNode{stub: stub, node: node, allocs: []byte("[]")}
	if allocs != "" {
		n.allocs = contractFixture(t, allocs)
	}
	return n
}

func contractClient(t *testing.T, h http.HandlerFunc) Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	useTestCA(t)
	c, err := New(srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// useTestCA gives the Nomad client a CA file. With none, it loads the system's roots on macOS by
// running /usr/bin/security, which a sandboxed test run may not do. The server here is plain HTTP.
func useTestCA(t *testing.T) {
	t.Helper()
	s := httptest.NewTLSServer(http.NotFoundHandler())
	defer s.Close()
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NOMAD_CACERT", path)
}

func contractCluster(t *testing.T, nodes map[string]contractNode) Client {
	t.Helper()
	return contractClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/nodes" {
			stubs := []any{}
			for _, n := range nodes {
				stubs = append(stubs, n.stub)
			}
			_ = json.NewEncoder(w).Encode(stubs)
			return
		}
		rest, ok := strings.CutPrefix(r.URL.Path, "/v1/node/")
		id, sub, _ := strings.Cut(rest, "/")
		n, found := nodes[id]
		switch {
		case ok && found && sub == "":
			_ = json.NewEncoder(w).Encode(n.node)
		case ok && found && sub == "allocations":
			_, _ = w.Write(n.allocs)
		default:
			http.NotFound(w, r)
		}
	})
}

func TestContract_VMLoadsAndRunningVMs(t *testing.T) {
	const absent, idle, busy = "absent", "idle", "busy"
	cases := []struct {
		vm, status, allocs string
		loads, running     string
	}{
		{"ready-none", "ready", "", idle, idle},
		{"ready-running", "ready", "allocs-running.json", busy, busy},
		{"ready-pending", "ready", "allocs-pending.json", busy, idle},
		{"ready-pending-stop", "ready", "allocs-pending-desired-stop.json", idle, idle},
		{"ready-pending-evict", "ready", "allocs-evicted.json", idle, idle},
		{"ready-running-stop", "ready", "allocs-running-desired-stop.json", busy, busy},
		{"ready-complete", "ready", "allocs-complete.json", idle, idle},
		{"ready-failed-lost", "ready", "allocs-failed-lost.json", idle, idle},
		{"down-unknown", "down", "allocs-unknown.json", busy, absent},
		{"down-running", "down", "allocs-running.json", busy, absent},
		{"down-pending", "down", "allocs-pending.json", busy, absent},
		{"down-complete", "down", "allocs-complete.json", absent, absent},
		{"down-failed-lost", "down", "allocs-failed-lost.json", absent, absent},
		{"down-none", "down", "", absent, absent},
		{"disconnected-unknown", "disconnected", "allocs-unknown.json", busy, absent},
		{"disconnected-running", "disconnected", "allocs-running.json", busy, absent},
		{"disconnected-pending", "disconnected", "allocs-pending.json", busy, absent},
		{"disconnected-none", "disconnected", "", absent, absent},
		{"initializing-none", "initializing", "", absent, absent},
	}
	nodes := map[string]contractNode{}
	for _, tc := range cases {
		nodes[tc.vm] = newContractNode(t, tc.vm, tc.status, tc.allocs)
	}
	c := contractCluster(t, nodes)

	loads, err := c.(NodeLoads).VMLoads(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	running, err := c.(RunningVMs).RunningVMs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	state := func(m map[string]bool, vm string) string {
		b, ok := m[vm]
		switch {
		case !ok:
			return absent
		case b:
			return busy
		}
		return idle
	}
	for _, tc := range cases {
		if got := state(loads, tc.vm); got != tc.loads {
			t.Errorf("VMLoads[%s] = %s, want %s", tc.vm, got, tc.loads)
		}
		if got := state(running, tc.vm); got != tc.running {
			t.Errorf("RunningVMs[%s] = %s, want %s", tc.vm, got, tc.running)
		}
	}
}

func TestContract_ListNodeSummaries(t *testing.T) {
	body := contractFixture(t, "nodes-list.json")
	c := contractClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/nodes" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	})
	p, ok := AsNodePurger(c)
	if !ok {
		t.Fatal("client is not a NodePurger")
	}
	got, err := p.ListNodeSummaries(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		name, status string
		eligible     bool
		reason       string
		drainStatus  string
		started      time.Time
	}{
		{name: "grove-linux-studio-0", status: "ready", eligible: true},
		{name: "grove-linux-studio-1", status: "ready", reason: ReplaceDrain, drainStatus: "draining",
			started: time.Date(2026, 12, 26, 11, 0, 0, 0, time.UTC)},
		{name: "grove-macos-studio-0", status: "down", eligible: true},
		{name: "grove-macos-mbp-0", status: "disconnected", eligible: true},
		{name: "grove-linux-mbp-0", status: "initializing", eligible: true},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d nodes, want %d: %+v", len(got), len(want), got)
	}
	// The Nomad client orders the list itself, so match by name.
	byName := map[string]NodeSummary{}
	for _, n := range got {
		byName[n.Name] = n
	}
	for _, w := range want {
		g := byName[w.name]
		if g.ID == "" || g.NodePool != "linux" || g.Name != w.name || g.Status != w.status || g.Eligible != w.eligible ||
			g.DrainReason != w.reason || g.DrainStatus != w.drainStatus || !g.DrainStartedAt.Equal(w.started) {
			t.Errorf("node %s = %+v, want %+v", w.name, g, w)
		}
	}
}

// contractValues returns what the dot-separated path holds in v, looking into every element of
// any array on the way. It reports how many objects lack the path's next key; a null on the way
// counts as lacking it. Keys match exactly, unlike encoding/json's case-insensitive decoding.
func contractValues(v any, path []string) (found []any, missing int) {
	if a, ok := v.([]any); ok {
		for _, e := range a {
			f, m := contractValues(e, path)
			found, missing = append(found, f...), missing+m
		}
		return found, missing
	}
	if len(path) == 0 {
		return []any{v}, 0
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, 1
	}
	next, ok := m[path[0]]
	if !ok {
		return nil, 1
	}
	return contractValues(next, path[1:])
}

// Every field busy detection reads must be in the shape Nomad sends it in.
func TestContract_FieldsBusyDetectionReadsExist(t *testing.T) {
	type field struct {
		file, path string
		optional   bool // set on some elements only, so one must have it
	}
	var fields []field
	for _, f := range []string{"running", "pending", "pending-desired-stop", "evicted", "running-desired-stop", "complete", "unknown", "failed-lost"} {
		fields = append(fields,
			field{file: "allocs-" + f + ".json", path: "ClientStatus"},
			field{file: "allocs-" + f + ".json", path: "DesiredStatus"})
	}
	for _, p := range []string{"ID", "Name", "Status", "Meta.vm"} {
		fields = append(fields, field{file: "node-read.json", path: p})
	}
	for _, p := range []string{"ID", "Name", "Status", "NodePool", "SchedulingEligibility"} {
		fields = append(fields, field{file: "nodes-list.json", path: p})
	}
	for _, p := range []string{"LastDrain.Meta", "LastDrain.Status", "LastDrain.StartedAt"} {
		fields = append(fields, field{file: "nodes-list.json", path: p, optional: true})
	}
	for _, f := range fields {
		found, missing := contractValues(contractJSON(t, f.file), strings.Split(f.path, "."))
		if len(found) == 0 || (!f.optional && missing > 0) {
			t.Errorf("%s: path %s: found in %d, missing from %d", f.file, f.path, len(found), missing)
		}
	}
}

// The fixtures hold no field the Nomad client's structs don't know, so none is made up.
func TestContract_FixturesMatchAPIStructs(t *testing.T) {
	check := func(name string, into any) {
		d := json.NewDecoder(bytes.NewReader(contractFixture(t, name)))
		d.DisallowUnknownFields()
		if err := d.Decode(into); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	check("nodes-list.json", new([]*nomadapi.NodeListStub))
	check("node-read.json", new(nomadapi.Node))
	files, err := filepath.Glob(filepath.Join("testdata", "contract", "allocs-*.json"))
	if err != nil || len(files) != 8 {
		t.Fatalf("alloc fixtures = %v (%v), want 8", files, err)
	}
	for _, f := range files {
		check(filepath.Base(f), new([]*nomadapi.Allocation))
	}
}

// node-read.json is what `nomad node status -self -json` prints: the node, with no Allocations
// key. Any check counting `.Allocations` from it counts zero on a busy node, which is why the
// shutdown script of #325 never waited. Allocations come from /v1/node/:id/allocations.
func TestContract_NodeStatusHasNoAllocations(t *testing.T) {
	node, ok := contractJSON(t, "node-read.json").(map[string]any)
	if !ok {
		t.Fatal("node-read.json is not an object")
	}
	if v, ok := node["Allocations"]; ok {
		t.Fatalf("node-read.json has Allocations = %v", v)
	}
	if _, ok := reflect.TypeOf(nomadapi.Node{}).FieldByName("Allocations"); ok {
		t.Fatal("api.Node has an Allocations field now; re-check what node status -self -json prints")
	}
}

// The fleet tripwire's count (fleet.RemoveVM): the live allocations on every node named after the
// VM, whatever the node's status, by hasJob's test.
func TestContract_LiveAllocsCountsJobsOnTheVMsNodes(t *testing.T) {
	nodes := map[string]contractNode{}
	add := func(id, vm, status, allocs string) {
		n := newContractNode(t, id, status, allocs)
		n.stub["Name"], n.node["Name"] = vm, vm
		nodes[id] = n
	}
	add("a", "linux-mac1-0", "ready", "allocs-pending.json")
	add("b", "linux-mac1-0", "down", "allocs-running.json")
	add("c", "linux-mac1-0", "ready", "allocs-pending-desired-stop.json")
	add("d", "linux-mac2-0", "ready", "allocs-running.json")
	add("e", "linux-mac3-0", "ready", "allocs-complete.json")
	c := contractCluster(t, nodes)
	for vm, want := range map[string]int{"linux-mac1-0": 2, "linux-mac2-0": 1, "linux-mac3-0": 0, "gone": 0} {
		got, err := c.(interface {
			LiveAllocs(context.Context, string) (int, error)
		}).LiveAllocs(context.Background(), vm)
		if err != nil || got != want {
			t.Errorf("LiveAllocs(%s) = %d, %v; want %d", vm, got, err, want)
		}
	}
}
