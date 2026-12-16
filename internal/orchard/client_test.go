package orchard

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/cirruslabs/orchard/pkg/resource/v1"
)

func TestSplitToken(t *testing.T) {
	cases := []struct {
		in       string
		wantName string
		wantTok  string
	}{
		{"", "", ""},
		{"bare-token", "", "bare-token"},
		{"svc:secret", "svc", "secret"},
		{"svc:secret:with:colons", "svc", "secret:with:colons"},
	}

	for _, c := range cases {
		name, tok := splitToken(c.in)
		if name != c.wantName || tok != c.wantTok {
			t.Errorf("splitToken(%q) = (%q, %q), want (%q, %q)", c.in, name, tok, c.wantName, c.wantTok)
		}
	}
}

func TestVMToV1_PinsWorkerFromSpecWorker(t *testing.T) {
	spec := VMSpec{
		Name:   "linux-mac1-0",
		Worker: "mac1",
		Labels: map[string]string{"arch": "arm64"}, // a pool-declared worker selector
	}

	vm := vmToV1(spec)

	if vm.Labels[v1.LabelWorkerName] != "mac1" {
		t.Errorf("want %s=%q, got %+v", v1.LabelWorkerName, "mac1", vm.Labels)
	}

	if vm.Labels["arch"] != "arm64" {
		t.Errorf("want original labels preserved, got %+v", vm.Labels)
	}
}

func TestVMToV1_NoWorker_NoPinLabel(t *testing.T) {
	vm := vmToV1(VMSpec{Name: "vm1"})

	if _, ok := vm.Labels[v1.LabelWorkerName]; ok {
		t.Errorf("want no %s label when Spec.Worker is unset, got %+v", v1.LabelWorkerName, vm.Labels)
	}
}

func TestVMToV1_EmptyLabels_OnlyThePin(t *testing.T) {
	// The bug this guards against: grove used to also stuff "pool"/"host"/a spec-hash into VM
	// labels, but Orchard's scheduler treats VM labels as a hard selector a worker's own labels
	// must be a superset of — a worker only ever carries the pin label plus whatever --labels an
	// operator passed, so any extra label with no matching worker left the VM "pending" forever.
	vm := vmToV1(VMSpec{Name: "vm1", Worker: "mac1"})

	if len(vm.Labels) != 1 || vm.Labels[v1.LabelWorkerName] != "mac1" {
		t.Errorf("want only the worker pin label, got %+v", vm.Labels)
	}
}

func TestVMToV1_StartupScript(t *testing.T) {
	vm := vmToV1(VMSpec{Name: "vm1", StartupScript: "echo hi"})

	if vm.StartupScript == nil || vm.StartupScript.ScriptContent != "echo hi" {
		t.Errorf("want startup script %q, got %+v", "echo hi", vm.StartupScript)
	}
}

func TestVMToV1_NoStartupScript(t *testing.T) {
	vm := vmToV1(VMSpec{Name: "vm1"})

	if vm.StartupScript != nil {
		t.Errorf("want nil startup script, got %+v", vm.StartupScript)
	}
}

func TestVMToV1_ShutdownScript(t *testing.T) {
	vm := vmToV1(VMSpec{
		Name:            "vm1",
		ShutdownScript:  "echo bye",
		ShutdownTimeout: 30 * time.Second,
	})

	if vm.ShutdownScript == nil || vm.ShutdownScript.ScriptContent != "echo bye" {
		t.Errorf("want shutdown script %q, got %+v", "echo bye", vm.ShutdownScript)
	}

	if vm.ShutdownScriptTimeoutSeconds != 30 {
		t.Errorf("want shutdown script timeout 30s, got %d", vm.ShutdownScriptTimeoutSeconds)
	}
}

func TestVMToV1_NoShutdownScript(t *testing.T) {
	vm := vmToV1(VMSpec{Name: "vm1"})

	if vm.ShutdownScript != nil {
		t.Errorf("want nil shutdown script, got %+v", vm.ShutdownScript)
	}

	if vm.ShutdownScriptTimeoutSeconds != 0 {
		t.Errorf("want zero shutdown script timeout, got %d", vm.ShutdownScriptTimeoutSeconds)
	}
}

func TestVMToV1_TTL(t *testing.T) {
	vm := vmToV1(VMSpec{Name: "vm1", TTL: 90 * time.Minute})

	if vm.TTLSeconds != uint64(90*time.Minute/time.Second) {
		t.Errorf("want TTLSeconds %d, got %d", uint64(90*time.Minute/time.Second), vm.TTLSeconds)
	}
}

func TestVMToV1_NoTTL(t *testing.T) {
	vm := vmToV1(VMSpec{Name: "vm1"})

	if vm.TTLSeconds != 0 {
		t.Errorf("want zero TTLSeconds when spec.TTL unset, got %d", vm.TTLSeconds)
	}
}

func TestVMToV1_HostDirsWireFormat(t *testing.T) {
	vm := vmToV1(VMSpec{
		Name: "macos-mac1-0",
		HostDirs: []HostDir{{
			Name:     "grove-xcode.app",
			Path:     "/Applications/Xcode.app",
			ReadOnly: true,
		}},
	})

	encoded, err := json.Marshal(vm)
	if err != nil {
		t.Fatalf("marshal Orchard VM: %v", err)
	}
	if !strings.Contains(string(encoded), `"hostDirs":[{"name":"grove-xcode.app","path":"/Applications/Xcode.app","ro":true}]`) {
		t.Fatalf("want Orchard hostDirs/ro wire fields, got %s", encoded)
	}
}

func TestVMToV1_SoftnetWireFormat(t *testing.T) {
	vm := vmToV1(VMSpec{Name: "linux-mac1-0", Softnet: true, SoftnetBlock: []string{"out @host"}})

	encoded, err := json.Marshal(vm)
	if err != nil {
		t.Fatalf("marshal Orchard VM: %v", err)
	}
	if !strings.Contains(string(encoded), `"netSoftnet":true,"netSoftnetBlock":["out @host"]`) {
		t.Fatalf("want Orchard netSoftnet/netSoftnetBlock wire fields, got %s", encoded)
	}

	plain, err := json.Marshal(vmToV1(VMSpec{Name: "linux-mac1-0"}))
	if err != nil {
		t.Fatalf("marshal Orchard VM: %v", err)
	}
	if strings.Contains(string(plain), "Softnet") {
		t.Fatalf("a shared-network VM must not mention Softnet on the wire, got %s", plain)
	}
}

func TestVMFromV1_Softnet(t *testing.T) {
	var v v1.VM
	v.Name = "linux-mac1-0"
	v.NetSoftnet = true
	v.NetSoftnetBlock = []string{"out @host"}

	out := vmFromV1(v)
	if !out.Softnet || len(out.SoftnetBlock) != 1 || out.SoftnetBlock[0] != "out @host" {
		t.Fatalf("want Softnet with the host blocked, got Softnet=%v SoftnetBlock=%q", out.Softnet, out.SoftnetBlock)
	}

	// Orchard sets the legacy net-softnet flag alongside netSoftnet; either one means Softnet.
	var legacy v1.VM
	legacy.NetSoftnetDeprecated = true
	if !vmFromV1(legacy).Softnet {
		t.Fatal("want the legacy net-softnet flag read as Softnet")
	}

	if shared := vmFromV1(v1.VM{Meta: v1.Meta{Name: "linux-mac1-0"}}); shared.Softnet || shared.SoftnetBlock != nil {
		t.Fatalf("want no Softnet on a shared-network VM, got %+v", shared)
	}
}

func TestVMFromV1_HostDirs(t *testing.T) {
	out := vmFromV1(v1.VM{
		Meta:     v1.Meta{Name: "macos-mac1-0"},
		HostDirs: []v1.HostDir{{Name: "grove-xcode.app", Path: "/Applications/Xcode.app", ReadOnly: true}},
	})

	want := []HostDir{{Name: "grove-xcode.app", Path: "/Applications/Xcode.app", ReadOnly: true}}
	if len(out.HostDirs) != 1 || out.HostDirs[0] != want[0] {
		t.Fatalf("want host directory %+v, got %+v", want, out.HostDirs)
	}
}

func TestVMFromV1_TTL(t *testing.T) {
	v := v1.VM{Meta: v1.Meta{Name: "vm1"}, TTLSeconds: 3600}

	out := vmFromV1(v)

	if out.TTL != time.Hour {
		t.Errorf("want TTL 1h, got %v", out.TTL)
	}
}

func TestVMFromV1_NoTTL(t *testing.T) {
	v := v1.VM{Meta: v1.Meta{Name: "vm1"}}

	out := vmFromV1(v)

	if out.TTL != 0 {
		t.Errorf("want zero TTL when TTLSeconds unset, got %v", out.TTL)
	}
}

func TestVMFromV1_MapsAssignedResources(t *testing.T) {
	created := time.Now().Add(-time.Hour).Truncate(time.Second)

	v := v1.VM{
		Meta:                         v1.Meta{Name: "vm1", CreatedAt: created},
		Image:                        "img:latest",
		Status:                       v1.VMStatusRunning,
		Worker:                       "mac1",
		AssignedCPU:                  4,
		AssignedMemory:               8192,
		DiskSize:                     100,
		RestartPolicy:                v1.RestartPolicyOnFailure,
		RestartCount:                 2,
		Labels:                       v1.Labels{"org.cirruslabs.orchard.worker-name": "mac1"},
		StartupScript:                &v1.VMScript{ScriptContent: "echo start"},
		ShutdownScript:               &v1.VMScript{ScriptContent: "echo stop"},
		ShutdownScriptTimeoutSeconds: 45,
	}

	out := vmFromV1(v)

	if out.Name != "vm1" || out.Image != "img:latest" || out.Worker != "mac1" {
		t.Fatalf("unexpected mapping: %+v", out)
	}

	if out.CPU != 4 || out.Memory != 8192 || out.DiskSize != 100 {
		t.Errorf("want assigned cpu/memory/diskSize 4/8192/100, got %d/%d/%d", out.CPU, out.Memory, out.DiskSize)
	}

	if out.Status != string(v1.VMStatusRunning) || out.RestartPolicy != string(v1.RestartPolicyOnFailure) {
		t.Errorf("unexpected status/restart policy: %+v", out)
	}

	if !out.CreatedAt.Equal(created) {
		t.Errorf("want createdAt %v, got %v", created, out.CreatedAt)
	}

	if out.Labels["org.cirruslabs.orchard.worker-name"] != "mac1" {
		t.Errorf("want worker-pin label preserved, got %+v", out.Labels)
	}

	if out.StartupScript != "echo start" || out.ShutdownScript != "echo stop" {
		t.Errorf("want startup/shutdown script content mapped, got %+v", out)
	}

	if out.ShutdownTimeout != 45*time.Second {
		t.Errorf("want shutdown timeout 45s, got %v", out.ShutdownTimeout)
	}
}

func TestVMFromV1_NilScripts_EmptyStrings(t *testing.T) {
	out := vmFromV1(v1.VM{Meta: v1.Meta{Name: "vm1"}})

	if out.StartupScript != "" || out.ShutdownScript != "" {
		t.Errorf("want empty script strings when v1.VM has none, got %+v", out)
	}
}

func TestWorkerFromV1_Offline(t *testing.T) {
	stale := v1.Worker{Name: "mac1", LastSeen: time.Now().Add(-time.Minute)}
	fresh := v1.Worker{Name: "mac2", LastSeen: time.Now()}

	if !workerFromV1(stale).Offline {
		t.Errorf("want worker last seen 1m ago to be offline")
	}

	if workerFromV1(fresh).Offline {
		t.Errorf("want worker last seen just now to be online")
	}
}

// fakeController is a minimal in-memory implementation of the slice of the Orchard v1 HTTP API
// that internal/orchard/client.go talks to, enough to exercise Client end-to-end without a real
// Orchard controller.
type fakeController struct {
	mu      sync.Mutex
	workers map[string]v1.Worker
	vms     map[string]v1.VM
}

func newFakeController() (*fakeController, http.Handler) {
	fc := &fakeController{
		workers: map[string]v1.Worker{},
		vms:     map[string]v1.VM{},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", fc.handle)

	return fc, mux
}

func (fc *fakeController) handle(w http.ResponseWriter, r *http.Request) {
	fc.mu.Lock()
	defer fc.mu.Unlock()

	path := r.URL.Path

	switch {
	case path == "/v1" || path == "/v1/":
		w.WriteHeader(http.StatusOK)
	case path == "/v1/workers" && r.Method == http.MethodGet:
		writeJSON(w, valuesOf(fc.workers))
	case strings.HasPrefix(path, "/v1/workers/") && r.Method == http.MethodGet:
		name := strings.TrimPrefix(path, "/v1/workers/")
		worker, ok := fc.workers[name]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeJSON(w, worker)
	case strings.HasPrefix(path, "/v1/workers/") && r.Method == http.MethodPut:
		name := strings.TrimPrefix(path, "/v1/workers/")
		var worker v1.Worker
		_ = json.NewDecoder(r.Body).Decode(&worker)
		fc.workers[name] = worker
		writeJSON(w, worker)
	case path == "/v1/vms" && r.Method == http.MethodGet:
		writeJSON(w, valuesOf(fc.vms))
	case path == "/v1/vms" && r.Method == http.MethodPost:
		var vm v1.VM
		_ = json.NewDecoder(r.Body).Decode(&vm)
		vm.Status = v1.VMStatusRunning
		vm.UID = "21f38893-226d-4128-b4d7-b0500115aa54"
		fc.vms[vm.Name] = vm
		w.WriteHeader(http.StatusOK)
	case strings.HasPrefix(path, "/v1/vms/") && r.Method == http.MethodGet:
		name := strings.TrimPrefix(path, "/v1/vms/")
		vm, ok := fc.vms[name]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeJSON(w, vm)
	case strings.HasPrefix(path, "/v1/vms/") && r.Method == http.MethodDelete:
		name, uid, bound := strings.Cut(strings.TrimPrefix(path, "/v1/vms/"), "/uid/")
		if !bound || uid == "" || fc.vms[name].UID != uid {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		delete(fc.vms, name)
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func valuesOf[V any](m map[string]V) []V {
	out := make([]V, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}

	return out
}

func TestClient_EndToEnd(t *testing.T) {
	fc, handler := newFakeController()
	ts := httptest.NewServer(handler)
	defer ts.Close()

	c, err := New(ts.URL, "svc:token")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx := context.Background()

	if err := c.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}

	// Seed a worker directly, then verify ListWorkers/PauseWorker/ResumeWorker.
	fc.mu.Lock()
	fc.workers["mac1"] = v1.Worker{Name: "mac1", LastSeen: time.Now()}
	fc.mu.Unlock()

	workers, err := c.ListWorkers(ctx)
	if err != nil {
		t.Fatalf("ListWorkers: %v", err)
	}

	if len(workers) != 1 || workers[0].Name != "mac1" || workers[0].Offline {
		t.Fatalf("unexpected workers: %+v", workers)
	}

	if err := c.PauseWorker(ctx, "mac1"); err != nil {
		t.Fatalf("PauseWorker: %v", err)
	}

	workers, err = c.ListWorkers(ctx)
	if err != nil {
		t.Fatalf("ListWorkers after pause: %v", err)
	}

	if len(workers) != 1 || !workers[0].SchedulingPaused {
		t.Fatalf("want worker paused, got %+v", workers)
	}

	if err := c.ResumeWorker(ctx, "mac1"); err != nil {
		t.Fatalf("ResumeWorker: %v", err)
	}

	workers, err = c.ListWorkers(ctx)
	if err != nil {
		t.Fatalf("ListWorkers after resume: %v", err)
	}

	if len(workers) != 1 || workers[0].SchedulingPaused {
		t.Fatalf("want worker resumed, got %+v", workers)
	}

	created, err := c.CreateVM(ctx, VMSpec{
		Name:   "linux-mac1-0",
		Worker: "mac1",
		Image:  "ghcr.io/example/linux:latest",
		HostDirs: []HostDir{{
			Name:     "grove-xcode.app",
			Path:     "/Applications/Xcode.app",
			ReadOnly: true,
		}},
	})
	if err != nil {
		t.Fatalf("CreateVM: %v", err)
	}

	if created.Name != "linux-mac1-0" || created.Status != string(v1.VMStatusRunning) {
		t.Fatalf("unexpected created VM: %+v", created)
	}
	if len(created.HostDirs) != 1 || created.HostDirs[0].Name != "grove-xcode.app" ||
		created.HostDirs[0].Path != "/Applications/Xcode.app" || !created.HostDirs[0].ReadOnly {
		t.Fatalf("CreateVM lost the read-only Orchard host directory: %+v", created.HostDirs)
	}

	got, err := c.GetVM(ctx, "linux-mac1-0")
	if err != nil {
		t.Fatalf("GetVM: %v", err)
	}

	if got.Name != "linux-mac1-0" {
		t.Fatalf("unexpected GetVM result: %+v", got)
	}

	vms, err := c.ListVMs(ctx)
	if err != nil {
		t.Fatalf("ListVMs: %v", err)
	}

	if len(vms) != 1 {
		t.Fatalf("want 1 vm, got %d", len(vms))
	}

	if err := c.DeleteVM(ctx, got.Name, "7322b63b-4c98-4f2b-b11f-d536822c8f35"); err == nil {
		t.Fatal("delete accepted stale UID")
	}
	if err := c.DeleteVM(ctx, got.Name, got.UID); err != nil {
		t.Fatalf("DeleteVM: %v", err)
	}

	vms, err = c.ListVMs(ctx)
	if err != nil {
		t.Fatalf("ListVMs after delete: %v", err)
	}

	if len(vms) != 0 {
		t.Fatalf("want 0 vms after delete, got %d", len(vms))
	}
}

func TestVMDefensivePolicyRoundTrip(t *testing.T) {
	spec := VMSpec{Name: "policy", Headless: true, NoClipboard: true, NoAudio: true, Softnet: true, SoftnetBlock: []string{"out @host", "out 0.0.0.0/0"}}
	wire := vmToV1(spec)
	encoded, err := json.Marshal(wire)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"headless":true`, `"netSoftnetBlock":["out @host","out 0.0.0.0/0"]`} {
		if !strings.Contains(string(encoded), field) {
			t.Fatalf("missing policy field %s", field)
		}
	}
	// Audio and clipboard sharing are opt-in in Orchard, so a defensive spec sends neither.
	for _, field := range []string{`"audio"`, `"clipboard"`} {
		if strings.Contains(string(encoded), field) {
			t.Fatalf("defensive spec enables %s", field)
		}
	}
	if enabled := vmToV1(VMSpec{Name: "shared"}); !enabled.Audio || !enabled.Clipboard {
		t.Fatal("a spec that doesn't refuse audio and clipboard must keep them on")
	}
	observed := vmFromV1(*wire)
	if !observed.Headless || !observed.NoClipboard || !observed.NoAudio {
		t.Fatal("integration policy lost on read")
	}
	wire.NetBridged = "en0"
	wire.Nested = true
	wire.NetSoftnetAllow = []string{"out 1.1.1.1"}
	observed = vmFromV1(*wire)
	if observed.Bridged != "en0" || !observed.Nested || len(observed.SoftnetAllow) != 1 {
		t.Fatal("unsafe policy fields lost on read")
	}
	wire.NetSoftnetAllow[0] = "changed"
	if observed.SoftnetAllow[0] != "out 1.1.1.1" {
		t.Fatal("observed allow list aliases wire data")
	}
	unknown := vmFromV1(v1.VM{})
	if unknown.Headless {
		t.Fatal("unknown policy read as safe")
	}
	// Orchard's VM has audio and clipboard off unless asked for, so their absence is safe.
	if !unknown.NoAudio || !unknown.NoClipboard {
		t.Fatal("audio or clipboard read as on when Orchard has them off")
	}
}
