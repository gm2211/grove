package fleet

import (
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/orchard"
)

// fakeOrchardClient is a minimal in-memory orchard.Client for table-driven Plan/Apply tests.
type fakeOrchardClient struct {
	workers []orchard.Worker
	vms     []orchard.VM

	created []orchard.VMSpec
	deleted []string

	// exec, when set, answers Exec: it gets the VM, the command and its stdin, and returns the
	// exit code and output.
	exec func(vm string, command []string, stdin string) (int, string)
}

func (f *fakeOrchardClient) ListWorkers(context.Context) ([]orchard.Worker, error) {
	return f.workers, nil
}

func (f *fakeOrchardClient) PauseWorker(context.Context, string) error  { return nil }
func (f *fakeOrchardClient) ResumeWorker(context.Context, string) error { return nil }

func (f *fakeOrchardClient) ListVMs(context.Context) ([]orchard.VM, error) {
	return f.vms, nil
}

func (f *fakeOrchardClient) GetVM(_ context.Context, name string) (*orchard.VM, error) {
	for _, vm := range f.vms {
		if vm.Name == name {
			out := vm
			return &out, nil
		}
	}

	return nil, errors.New("vm not found")
}

func (f *fakeOrchardClient) CreateVM(_ context.Context, spec orchard.VMSpec) (*orchard.VM, error) {
	f.created = append(f.created, spec)

	return &orchard.VM{Name: spec.Name, Labels: spec.Labels}, nil
}

func (f *fakeOrchardClient) DeleteVM(_ context.Context, name, expectedUID string) error {
	f.deleted = append(f.deleted, name)

	return nil
}

func (f *fakeOrchardClient) Exec(
	_ context.Context,
	vm string,
	command []string,
	opts orchard.ExecOptions,
) (orchard.ExecSession, error) {
	if f.exec == nil {
		return nil, errors.New("not implemented")
	}
	stdin := ""
	if opts.Stdin != nil {
		data, err := io.ReadAll(opts.Stdin)
		if err != nil {
			return nil, err
		}
		stdin = string(data)
	}
	code, out := f.exec(vm, command, stdin)
	return &fakeExecSession{code: code, out: strings.NewReader(out)}, nil
}

type fakeExecSession struct {
	code int
	out  io.Reader
}

func (s *fakeExecSession) Output() io.Reader                 { return s.out }
func (s *fakeExecSession) Wait(context.Context) (int, error) { return s.code, nil }
func (s *fakeExecSession) Close() error                      { return nil }

func (f *fakeOrchardClient) Ping(context.Context) error { return nil }

// basePool is the explicit legacy shared pool used by Nomad and broker tests.
func basePool() Pool {
	return Pool{
		Network:   NetworkShared,
		Name:      "linux",
		Image:     "ghcr.io/example/linux:latest",
		PerWorker: 1,
		CPU:       4,
		Memory:    8192,
	}
}

// onlineWorker is a worker running a current Orchard (see legacyWorker).
func onlineWorker(name string) orchard.Worker {
	return orchard.Worker{
		Name:         name,
		Labels:       map[string]string{WorkerLabelOffline: WorkerOfflineVersion},
		Capabilities: []string{WorkerCapabilityGuestPasswordRotation},
	}
}

// legacyWorker is a worker whose Orchard predates guest password rotation.
func legacyWorker(name string) orchard.Worker {
	return orchard.Worker{Name: name, Labels: map[string]string{}}
}

func TestPlan_MissingVM_Create(t *testing.T) {
	pool := basePool()
	client := &fakeOrchardClient{workers: []orchard.Worker{onlineWorker("mac1")}}
	r := &Reconciler{Client: client, Spec: &Spec{Pools: []Pool{pool}}}

	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	wantName := VMName("linux", "mac1", 0)

	if len(plan.Creates) != 1 || plan.Creates[0].Spec.Name != wantName {
		t.Fatalf("want 1 create of %q, got %+v", wantName, plan.Creates)
	}

	if len(plan.Deletes) != 0 {
		t.Fatalf("want 0 deletes, got %+v", plan.Deletes)
	}

	// The created VM's labels must be ONLY what fleet.yaml declared (empty here) — no
	// pool/host/hash bookkeeping labels, since Orchard treats VM labels as worker selectors the
	// target worker must also carry (see Pool.Labels' doc comment). The worker pin itself is
	// applied downstream by orchard.vmToV1, not here.
	if got := plan.Creates[0].Spec.Labels; len(got) != 0 {
		t.Fatalf("want no labels on a pool with no declared Labels, got %+v", got)
	}

	if got := plan.Creates[0].Spec.Worker; got != "mac1" {
		t.Fatalf("want Spec.Worker = mac1, got %q", got)
	}
}

func TestPlan_MissingVM_Create_PoolLabelsPassedThrough(t *testing.T) {
	pool := basePool()
	pool.Labels = map[string]string{"arch": "arm64"}

	client := &fakeOrchardClient{workers: []orchard.Worker{onlineWorker("mac1")}}
	r := &Reconciler{Client: client, Spec: &Spec{Pools: []Pool{pool}}}

	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	if len(plan.Creates) != 1 || plan.Creates[0].Spec.Labels["arch"] != "arm64" {
		t.Fatalf("want pool.Labels passed through to the VMSpec, got %+v", plan.Creates)
	}
}

func TestPlan_PausedWorker_Skipped(t *testing.T) {
	pool := basePool()
	worker := onlineWorker("mac1")
	worker.SchedulingPaused = true

	client := &fakeOrchardClient{workers: []orchard.Worker{worker}}
	r := &Reconciler{Client: client, Spec: &Spec{Pools: []Pool{pool}}}

	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	if !plan.Empty() {
		t.Fatalf("want empty plan for a paused worker, got %+v", plan)
	}
}

// A paused worker's existing VMs are not left running: Plan deletes them (the Reconciler drains
// each VM's Nomad node first), which is what makes a snooze actually free the Mac.
func TestPlan_PausedWorkerWithVMs_DeletedAndReportedPausedOnly(t *testing.T) {
	pool := basePool()
	worker := onlineWorker("mac1")
	worker.SchedulingPaused = true
	vm := orchard.VM{Name: VMName("linux", "mac1", 0), Worker: "mac1", Labels: map[string]string{LabelWorkerPin: "mac1"}}

	client := &fakeOrchardClient{workers: []orchard.Worker{worker}, vms: []orchard.VM{vm}}
	r := &Reconciler{Client: client, Spec: &Spec{Pools: []Pool{pool}}}
	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(plan.Deletes) != 1 || plan.Deletes[0].Name != vm.Name || len(plan.Creates) != 0 {
		t.Fatalf("want the paused worker's VM deleted and nothing created, got %+v", plan)
	}
	if len(plan.Unmatched) != 0 {
		t.Fatalf("an all-paused pool must not be Unmatched, got %v", plan.Unmatched)
	}
	if len(plan.PausedOnly) != 1 || plan.PausedOnly[0].Pool != "linux" || len(plan.PausedOnly[0].Workers) != 1 || plan.PausedOnly[0].Workers[0] != "mac1" {
		t.Fatalf("PausedOnly = %+v", plan.PausedOnly)
	}
}

func TestPlan_PartlyPausedPool_ListedPausedNotPausedOnly(t *testing.T) {
	pool := basePool()
	paused := onlineWorker("mac1")
	paused.SchedulingPaused = true
	client := &fakeOrchardClient{workers: []orchard.Worker{paused, onlineWorker("mac2")}}
	r := &Reconciler{Client: client, Spec: &Spec{Pools: []Pool{pool}}}
	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(plan.Paused) != 1 || len(plan.PausedOnly) != 0 || len(plan.Unmatched) != 0 {
		t.Fatalf("Paused=%v PausedOnly=%v Unmatched=%v", plan.Paused, plan.PausedOnly, plan.Unmatched)
	}
}

func TestPlan_OfflineWorker_Skipped(t *testing.T) {
	pool := basePool()
	worker := onlineWorker("mac1")
	worker.Offline = true

	client := &fakeOrchardClient{workers: []orchard.Worker{worker}}
	r := &Reconciler{Client: client, Spec: &Spec{Pools: []Pool{pool}}}

	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	if !plan.Empty() {
		t.Fatalf("want empty plan for an offline worker, got %+v", plan)
	}
}

func TestPlan_WorkerSelector_NoMatch_Skipped(t *testing.T) {
	pool := basePool()
	pool.WorkerSelector = map[string]string{"arch": "arm64"}

	worker := onlineWorker("mac1")
	worker.Labels = map[string]string{"arch": "amd64"}

	client := &fakeOrchardClient{workers: []orchard.Worker{worker}}
	r := &Reconciler{Client: client, Spec: &Spec{Pools: []Pool{pool}}}

	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	if !plan.Empty() {
		t.Fatalf("want empty plan when workerSelector doesn't match, got %+v", plan)
	}
	if len(plan.Unmatched) != 1 || plan.Unmatched[0] != pool.Name {
		t.Fatalf("Unmatched = %v, want [%s]", plan.Unmatched, pool.Name)
	}
}

func TestPlan_ExtraVM_Delete(t *testing.T) {
	pool := basePool()

	extraVM := orchard.VM{
		Name:   VMName("linux", "ghost", 0),
		Worker: "ghost",
		Labels: map[string]string{LabelWorkerPin: "ghost"},
	}

	client := &fakeOrchardClient{
		workers: []orchard.Worker{onlineWorker("mac1")}, // "ghost" isn't a known worker anymore
		vms:     []orchard.VM{extraVM},
	}
	r := &Reconciler{Client: client, Spec: &Spec{Pools: []Pool{pool}}}

	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	wantCreate := VMName("linux", "mac1", 0)
	if len(plan.Creates) != 1 || plan.Creates[0].Spec.Name != wantCreate {
		t.Fatalf("want 1 create of %q, got %+v", wantCreate, plan.Creates)
	}

	if len(plan.Deletes) != 1 || plan.Deletes[0].Name != extraVM.Name || plan.Deletes[0].Reason != "no longer desired" {
		t.Fatalf("want delete of %q (no longer desired), got %+v", extraVM.Name, plan.Deletes)
	}

	if plan.Deletes[0].Pool != "linux" || plan.Deletes[0].Worker != "ghost" {
		t.Fatalf("want delete pool/worker derived from name (linux/ghost), got %+v", plan.Deletes[0])
	}
}

func TestPlan_ExtraVM_NameLikeButNotOurs_NotDeleted(t *testing.T) {
	// A VM whose name happens to parse as "<pool>-<worker>-<n>" but that grove didn't create
	// (no worker pin, or a pin that disagrees with the parsed worker) must never be swept up as
	// "no longer desired" — grove only ever touches resources it created.
	pool := basePool()

	unrelated := orchard.VM{Name: VMName("linux", "someone-else", 0)}

	client := &fakeOrchardClient{
		workers: []orchard.Worker{onlineWorker("mac1")},
		vms:     []orchard.VM{unrelated},
	}
	r := &Reconciler{Client: client, Spec: &Spec{Pools: []Pool{pool}}}

	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	for _, d := range plan.Deletes {
		if d.Name == unrelated.Name {
			t.Fatalf("want unrelated VM %q left alone, got it in deletes: %+v", unrelated.Name, plan.Deletes)
		}
	}
}

func TestPlan_SpecChanged_DeleteAndCreate(t *testing.T) {
	pool := basePool()
	name := VMName("linux", "mac1", 0)

	existing := orchard.VM{
		Headless: true, NoAudio: true, NoClipboard: true,
		Name:   name,
		Worker: "mac1",
		Image:  "ghcr.io/example/OLD:latest", // differs from pool.Image below
		Labels: map[string]string{LabelWorkerPin: "mac1"},
	}

	client := &fakeOrchardClient{
		workers: []orchard.Worker{onlineWorker("mac1")},
		vms:     []orchard.VM{existing},
	}
	r := &Reconciler{Client: client, Spec: &Spec{Pools: []Pool{pool}}}

	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	if len(plan.Deletes) != 1 || plan.Deletes[0].Name != name || !strings.HasPrefix(plan.Deletes[0].Reason, "spec changed") {
		t.Fatalf("want 1 delete of %q (spec changed), got %+v", name, plan.Deletes)
	}

	if len(plan.Creates) != 1 || plan.Creates[0].Spec.Name != name {
		t.Fatalf("want 1 create of %q, got %+v", name, plan.Creates)
	}
}

func TestPlan_SpecChanged_DriftOnScriptContent(t *testing.T) {
	pool := basePool()
	pool.ShutdownScript = "echo custom"
	name := VMName("linux", "mac1", 0)

	r := &Reconciler{Spec: &Spec{Pools: []Pool{pool}}}
	desired := r.vmSpec(pool, testWorker("mac1"), name)

	existing := orchard.VM{
		Headless: true, NoAudio: true, NoClipboard: true,
		Name:           name,
		Worker:         "mac1",
		Image:          desired.Image,
		CPU:            desired.CPU,
		Memory:         desired.Memory,
		RestartPolicy:  desired.RestartPolicy,
		StartupScript:  desired.StartupScript,
		ShutdownScript: "echo old", // stale
		Labels:         map[string]string{LabelWorkerPin: "mac1"},
	}

	client := &fakeOrchardClient{
		workers: []orchard.Worker{onlineWorker("mac1")},
		vms:     []orchard.VM{existing},
	}
	r.Client = client

	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	if len(plan.Deletes) != 1 || !strings.HasPrefix(plan.Deletes[0].Reason, "spec changed") {
		t.Fatalf("want 1 delete (spec changed) for shutdown-script drift, got %+v", plan.Deletes)
	}
}

func TestPlan_UpToDate_Empty(t *testing.T) {
	pool := basePool()
	name := VMName("linux", "mac1", 0)

	r := &Reconciler{Spec: &Spec{Pools: []Pool{pool}}}
	desired := r.vmSpec(pool, testWorker("mac1"), name)

	existing := orchard.VM{
		Headless: true, NoAudio: true, NoClipboard: true,
		Name:            name,
		Worker:          "mac1",
		Image:           desired.Image,
		CPU:             desired.CPU,
		Memory:          desired.Memory,
		DiskSize:        desired.DiskSize,
		RestartPolicy:   desired.RestartPolicy,
		StartupScript:   desired.StartupScript,
		ShutdownScript:  desired.ShutdownScript,
		ShutdownTimeout: desired.ShutdownTimeout,
		Labels:          map[string]string{LabelWorkerPin: "mac1"},
	}

	client := &fakeOrchardClient{
		workers: []orchard.Worker{onlineWorker("mac1")},
		vms:     []orchard.VM{existing},
	}
	r.Client = client

	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	if !plan.Empty() {
		t.Fatalf("want empty plan when the VM is already up to date, got %+v", plan)
	}
}

func TestPlan_TTLChangeAlone_IsDrift(t *testing.T) {
	// TTL is observable on orchard.VM (populated from the controller's ttl_seconds), so a
	// TTL-only change in fleet.yaml must, on its own, be detected as drift and recreate the VM.
	pool := basePool()
	pool.TTL = Duration(2 * time.Hour)
	name := VMName("linux", "mac1", 0)

	r := &Reconciler{Spec: &Spec{Pools: []Pool{pool}}}
	desired := r.vmSpec(pool, testWorker("mac1"), name)

	existing := orchard.VM{
		Headless: true, NoAudio: true, NoClipboard: true,
		Name:            name,
		Worker:          "mac1",
		Image:           desired.Image,
		CPU:             desired.CPU,
		Memory:          desired.Memory,
		DiskSize:        desired.DiskSize,
		RestartPolicy:   desired.RestartPolicy,
		StartupScript:   desired.StartupScript,
		ShutdownScript:  desired.ShutdownScript,
		ShutdownTimeout: desired.ShutdownTimeout,
		TTL:             time.Hour, // stale — desired is 2h
		Labels:          map[string]string{LabelWorkerPin: "mac1"},
	}

	client := &fakeOrchardClient{
		workers: []orchard.Worker{onlineWorker("mac1")},
		vms:     []orchard.VM{existing},
	}
	r.Client = client

	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	if len(plan.Deletes) != 1 || !strings.HasPrefix(plan.Deletes[0].Reason, "spec changed") {
		t.Fatalf("want 1 delete (spec changed) for TTL drift, got %+v", plan.Deletes)
	}
}

func TestPlan_UpToDate_TTLMatches_Empty(t *testing.T) {
	pool := basePool()
	pool.TTL = Duration(2 * time.Hour)
	name := VMName("linux", "mac1", 0)

	r := &Reconciler{Spec: &Spec{Pools: []Pool{pool}}}
	desired := r.vmSpec(pool, testWorker("mac1"), name)

	existing := orchard.VM{
		Headless: true, NoAudio: true, NoClipboard: true,
		Name:            name,
		Worker:          "mac1",
		Image:           desired.Image,
		CPU:             desired.CPU,
		Memory:          desired.Memory,
		DiskSize:        desired.DiskSize,
		RestartPolicy:   desired.RestartPolicy,
		StartupScript:   desired.StartupScript,
		ShutdownScript:  desired.ShutdownScript,
		ShutdownTimeout: desired.ShutdownTimeout,
		TTL:             desired.TTL,
		Labels:          map[string]string{LabelWorkerPin: "mac1"},
	}

	client := &fakeOrchardClient{
		workers: []orchard.Worker{onlineWorker("mac1")},
		vms:     []orchard.VM{existing},
	}
	r.Client = client

	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	if !plan.Empty() {
		t.Fatalf("want empty plan when TTL (and everything else) matches, got %+v", plan)
	}
}

func TestPlan_PerWorkerMultiple(t *testing.T) {
	pool := basePool()
	pool.PerWorker = 3

	client := &fakeOrchardClient{workers: []orchard.Worker{onlineWorker("mac1")}}
	r := &Reconciler{Client: client, Spec: &Spec{Pools: []Pool{pool}}}

	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	if len(plan.Creates) != 3 {
		t.Fatalf("want 3 creates, got %d: %+v", len(plan.Creates), plan.Creates)
	}
}

func TestApply_DeletesThenCreates(t *testing.T) {
	client := &fakeOrchardClient{}
	r := &Reconciler{Client: client}

	plan := Plan{
		Deletes: []PlannedDelete{{Name: "old-vm"}},
		Creates: []PlannedCreate{{Spec: orchard.VMSpec{Name: "new-vm"}}},
	}

	if err := r.Apply(context.Background(), plan); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	if len(client.deleted) != 1 || client.deleted[0] != "old-vm" {
		t.Fatalf("want delete of old-vm, got %+v", client.deleted)
	}

	if len(client.created) != 1 || client.created[0].Name != "new-vm" {
		t.Fatalf("want create of new-vm, got %+v", client.created)
	}
}

func TestSpecDrifted_FieldByField(t *testing.T) {
	r := &Reconciler{}
	base := r.vmSpec(basePool(), testWorker("mac1"), "linux-mac1-0")

	cases := []struct {
		name    string
		status  string
		mutate  func(orchard.VM) orchard.VM
		drifted bool
	}{
		{"identical", "running", func(vm orchard.VM) orchard.VM { return vm }, false},
		{"image changed", "running", func(vm orchard.VM) orchard.VM { vm.Image = "other:latest"; return vm }, true},
		{"cpu changed", "running", func(vm orchard.VM) orchard.VM { vm.CPU++; return vm }, true},
		{"memory changed", "running", func(vm orchard.VM) orchard.VM { vm.Memory++; return vm }, true},
		{"diskSize changed", "running", func(vm orchard.VM) orchard.VM { vm.DiskSize++; return vm }, true},
		{"restartPolicy changed", "running", func(vm orchard.VM) orchard.VM { vm.RestartPolicy = "Never"; return vm }, true},
		{"startupScript changed", "running", func(vm orchard.VM) orchard.VM { vm.StartupScript += "\n# extra"; return vm }, true},
		{"shutdownScript changed", "running", func(vm orchard.VM) orchard.VM { vm.ShutdownScript += "\n# extra"; return vm }, true},
		{"shutdownTimeout changed", "running", func(vm orchard.VM) orchard.VM { vm.ShutdownTimeout += time.Minute; return vm }, true},
		{"ttl changed", "running", func(vm orchard.VM) orchard.VM { vm.TTL += time.Hour; return vm }, true},
		{"host directory mount changed", "running", func(vm orchard.VM) orchard.VM {
			vm.HostDirs = []orchard.HostDir{{Name: "grove-xcode.app", Path: "/Applications/Other.app", ReadOnly: true}}
			return vm
		}, true},
		{
			// The bug this guards against: a freshly created VM is "pending" until Orchard
			// actually schedules it, and its AssignedCPU/AssignedMemory (what CPU/Memory map
			// from — see vmFromV1) read zero the whole time it's pending. Comparing them
			// unconditionally would make every brand-new VM look drifted before it ever gets a
			// chance to schedule, and the reconciler would delete+recreate it forever.
			"pending vm with zero assigned cpu/memory: not drift",
			"pending",
			func(vm orchard.VM) orchard.VM { vm.CPU, vm.Memory = 0, 0; return vm },
			false,
		},
		{
			"pending vm with an actual image change: still drift",
			"pending",
			func(vm orchard.VM) orchard.VM { vm.CPU, vm.Memory = 0, 0; vm.Image = "other:latest"; return vm },
			true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			existing := orchard.VM{
				Headless: true, NoAudio: true, NoClipboard: true,
				Status:          c.status,
				Image:           base.Image,
				CPU:             base.CPU,
				Memory:          base.Memory,
				DiskSize:        base.DiskSize,
				RestartPolicy:   base.RestartPolicy,
				StartupScript:   base.StartupScript,
				ShutdownScript:  base.ShutdownScript,
				ShutdownTimeout: base.ShutdownTimeout,
				TTL:             base.TTL,
			}
			existing = c.mutate(existing)

			if got := specDrifted(base, existing); got != c.drifted {
				t.Errorf("specDrifted() = %v, want %v", got, c.drifted)
			}
		})
	}
}

func xcodeWorker(name, build string) orchard.Worker {
	w := orchard.Worker{Name: name, Labels: map[string]string{}}
	if build != "" {
		w.Labels[WorkerLabelXcode] = build
	}
	return w
}

func TestVMspec_HostXcodeMountsOnlyOnWorkersThatHaveXcode(t *testing.T) {
	pool := hostXcodePool()
	name := VMName(pool.Name, "mac1", 0)
	r := &Reconciler{}

	spec := r.vmSpec(pool, xcodeWorker("mac1", "17A123"), name)
	want := orchard.HostDir{Name: "grove-xcode.app", Path: "/Applications/Xcode.app", ReadOnly: true}
	if len(spec.HostDirs) != 1 || spec.HostDirs[0] != want {
		t.Fatalf("want fixed read-only Xcode mount %+v, got %+v", want, spec.HostDirs)
	}
	if !strings.Contains(spec.StartupScript, "'17A123'") || !strings.Contains(spec.StartupScript, "xcode-select --switch") {
		t.Errorf("a VM sharing Xcode must check its worker's build:\n%s", spec.StartupScript)
	}

	for name, w := range map[string]orchard.Worker{
		"no label":        testWorker("mac2"),
		"empty label":     xcodeWorker("mac2", ""),
		"malformed label": {Name: "mac2", Labels: map[string]string{WorkerLabelXcode: "17A;rm"}},
	} {
		none := r.vmSpec(pool, w, VMName(pool.Name, "mac2", 0))
		if len(none.HostDirs) != 0 || strings.Contains(none.StartupScript, "xcode-select") {
			t.Errorf("%s: a Mac without Xcode must get a VM without the share, got %+v", name, none.HostDirs)
		}
	}
	if plain := r.vmSpec(basePool(), xcodeWorker("mac1", "17A123"), name); len(plain.HostDirs) != 0 {
		t.Fatalf("expected no host directory mount for a pool without hostXcode, got %+v", plain.HostDirs)
	}
}

func TestVMspec_HostXcodeBuildVersionNarrowsSharing(t *testing.T) {
	pool := hostXcodePool()
	pool.HostXcode.BuildVersion = "17A123"
	r := &Reconciler{}
	if got := r.vmSpec(pool, xcodeWorker("mac1", "17A123"), "macos-mac1-0"); len(got.HostDirs) != 1 {
		t.Errorf("matching build: want the share, got %+v", got.HostDirs)
	}
	got := r.vmSpec(pool, xcodeWorker("mac2", "17B999"), "macos-mac2-0")
	if len(got.HostDirs) != 0 || strings.Contains(got.StartupScript, "xcode-select") {
		t.Errorf("other build: want no share, got %+v", got.HostDirs)
	}
}

func hostXcodePool() Pool {
	pool := basePool()
	pool.Name = "macos"
	pool.HostXcode = &HostXcodeConfig{}
	return pool
}

// A Mac with no Xcode still gets its macOS VMs, and an Xcode update on one Mac recycles only that
// Mac's VM.
func TestPlan_HostXcodePerWorkerKeepsPlacementAndRecyclesOnlyChangedWorker(t *testing.T) {
	pool := hostXcodePool()
	workers := []orchard.Worker{onlineWorker("mac1"), onlineWorker("mac2"), onlineWorker("mac3")}
	workers[0].Labels = map[string]string{WorkerLabelXcode: "17A123"}
	workers[1].Labels = map[string]string{WorkerLabelXcode: "17A123"}
	r := &Reconciler{Client: &fakeOrchardClient{workers: workers}, Spec: &Spec{Pools: []Pool{pool}}}

	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	mounted := map[string]bool{}
	for _, c := range plan.Creates {
		mounted[c.Worker] = len(c.Spec.HostDirs) == 1
	}
	if len(plan.Creates) != 3 || !mounted["mac1"] || !mounted["mac2"] || mounted["mac3"] {
		t.Fatalf("want a VM on every Mac, with Xcode only on mac1 and mac2; got creates %+v, mounted %v", plan.Creates, mounted)
	}

	// All three VMs exist as planned; then mac2's Xcode moves to a new build and mac1's is untouched.
	var existing []orchard.VM
	for _, c := range plan.Creates {
		existing = append(existing, existingFrom(c.Spec))
	}
	workers[1].Labels = map[string]string{WorkerLabelXcode: "17B999"}
	r = &Reconciler{Client: &fakeOrchardClient{workers: workers, vms: existing}, Spec: &Spec{Pools: []Pool{pool}}}
	plan, err = r.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Deletes) != 1 || plan.Deletes[0].Worker != "mac2" || len(plan.Creates) != 1 || plan.Creates[0].Worker != "mac2" {
		t.Fatalf("an Xcode update on mac2 must recycle only mac2's VM; got deletes %+v creates %+v", plan.Deletes, plan.Creates)
	}
}

func TestParseVMName(t *testing.T) {
	cases := []struct {
		name       string
		wantPool   string
		wantWorker string
		wantN      int
		wantOK     bool
	}{
		{"linux-mac1-0", "linux", "mac1", 0, true},
		{"synth-my-macbook-pro.local-0", "synth", "my-macbook-pro.local", 0, true},
		{"macos-worker-01.example.com-12", "macos", "worker-01.example.com", 12, true},
		{"linux-mac1-3", "linux", "mac1", 3, true},
		{"noseparator", "", "", 0, false},
		{"linux-", "", "", 0, false},
		{"linux--0", "", "", 0, false}, // empty worker between the two dashes
		{"linux-mac1-", "", "", 0, false},
		{"linux-mac1-notanumber", "", "", 0, false},
		{"", "", "", 0, false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pool, worker, n, ok := ParseVMName(c.name)
			if ok != c.wantOK {
				t.Fatalf("ParseVMName(%q) ok = %v, want %v", c.name, ok, c.wantOK)
			}
			if !ok {
				return
			}
			if pool != c.wantPool || worker != c.wantWorker || n != c.wantN {
				t.Errorf("ParseVMName(%q) = (%q, %q, %d), want (%q, %q, %d)",
					c.name, pool, worker, n, c.wantPool, c.wantWorker, c.wantN)
			}
		})
	}
}

func TestParseVMName_RoundTripsWithVMName(t *testing.T) {
	name := VMName("linux", "my-macbook-pro.local", 7)

	pool, worker, n, ok := ParseVMName(name)
	if !ok {
		t.Fatalf("ParseVMName(%q) ok = false, want true", name)
	}
	if pool != "linux" || worker != "my-macbook-pro.local" || n != 7 {
		t.Errorf("ParseVMName(%q) = (%q, %q, %d), want (linux, my-macbook-pro.local, 7)", name, pool, worker, n)
	}
}

func TestPoolAndHost(t *testing.T) {
	cases := []struct {
		name     string
		vm       orchard.VM
		wantPool string
		wantHost string
	}{
		{
			name:     "scheduled: prefers observed Worker",
			vm:       orchard.VM{Name: "linux-mac1-0", Worker: "mac1"},
			wantPool: "linux",
			wantHost: "mac1",
		},
		{
			name: "pending: falls back to the worker-pin label",
			vm: orchard.VM{
				Name:   "linux-mac1-0",
				Worker: "",
				Labels: map[string]string{LabelWorkerPin: "mac1"},
			},
			wantPool: "linux",
			wantHost: "mac1",
		},
		{
			name:     "pending, no pin label: falls back to the name's worker component",
			vm:       orchard.VM{Name: "linux-mac1-0"},
			wantPool: "linux",
			wantHost: "mac1",
		},
		{
			name:     "unparseable name: pool empty, host still from Worker",
			vm:       orchard.VM{Name: "not-a-grove-name", Worker: "mac1"},
			wantPool: "",
			wantHost: "mac1",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pool, host := PoolAndHost(c.vm)
			if pool != c.wantPool || host != c.wantHost {
				t.Errorf("PoolAndHost(%+v) = (%q, %q), want (%q, %q)", c.vm, pool, host, c.wantPool, c.wantHost)
			}
		})
	}
}

func TestPlan_FailedVM_RebuiltAfterRetryWait(t *testing.T) {
	pool := basePool()
	now := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
	r := &Reconciler{Spec: &Spec{Pools: []Pool{pool}}, Options: Options{Now: func() time.Time { return now }}}
	name := VMName(pool.Name, "mac1", 0)
	failed := existingFrom(r.vmSpec(pool, testWorker("mac1"), name))
	failed.Status = "failed"
	failed.StatusMessage = "failed to pull image"
	failed.CPU, failed.Memory = 0, 0
	client := &fakeOrchardClient{workers: []orchard.Worker{onlineWorker("mac1")}, vms: []orchard.VM{failed}}
	r.Client = client

	failed.CreatedAt = now.Add(-time.Minute)
	client.vms[0] = failed
	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Empty() {
		t.Fatalf("a VM that just failed should get FailedVMRetry before it's rebuilt, got %+v", plan)
	}

	failed.CreatedAt = now.Add(-29 * 24 * time.Hour)
	client.vms[0] = failed
	plan, err = r.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Deletes) != 1 || len(plan.Creates) != 1 || plan.Deletes[0].Name != name || plan.Creates[0].Spec.Name != name {
		t.Fatalf("want the long-failed VM deleted and recreated, got %+v", plan)
	}
	if plan.Deletes[0].Reason != "failed: failed to pull image" {
		t.Errorf("delete reason = %q, want Orchard's failure message", plan.Deletes[0].Reason)
	}
}

func TestPlan_BootLoopingVM_Rebuilt(t *testing.T) {
	pool := basePool()
	now := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
	r := &Reconciler{Spec: &Spec{Pools: []Pool{pool}}, Options: Options{Now: func() time.Time { return now }}}
	name := VMName(pool.Name, "mac1", 0)
	vm := existingFrom(r.vmSpec(pool, testWorker("mac1"), name))
	vm.Status = "running"
	vm.CreatedAt = now.Add(-691 * time.Hour)
	client := &fakeOrchardClient{workers: []orchard.Worker{onlineWorker("mac1")}, vms: []orchard.VM{vm}}
	r.Client = client

	vm.RestartCount = BootLoopRestarts - 1
	client.vms[0] = vm
	if plan, err := r.Plan(context.Background()); err != nil || !plan.Empty() {
		t.Fatalf("a VM restarted a couple of times is still healthy: plan=%+v err=%v", plan, err)
	}

	vm.RestartCount = 40426
	client.vms[0] = vm
	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Deletes) != 1 || len(plan.Creates) != 1 || plan.Deletes[0].Reason != "boot loop: restarted 40426 times" {
		t.Fatalf("want the boot-looping VM rebuilt, got %+v", plan)
	}
}

// The resolved RPC address lands in every VM's startup script: an IP passes through untouched, and
// a name resolves to the same address whatever order the resolver answers in.
func TestResolveNomadRPCAddress(t *testing.T) {
	answers := [][]net.IP{
		{net.ParseIP("fd7a:115c:a1e0::60"), net.ParseIP("100.101.229.61"), net.ParseIP("100.101.229.60")},
		{net.ParseIP("100.101.229.60"), net.ParseIP("fd7a:115c:a1e0::60"), net.ParseIP("100.101.229.61")},
	}
	for _, ips := range answers {
		lookup := func(context.Context, string, string) ([]net.IP, error) { return slices.Clone(ips), nil }
		if got, err := ResolveNomadRPCAddress(context.Background(), "nomad.tail.ts.net:4647", lookup); err != nil || got != "100.101.229.60:4647" {
			t.Errorf("ResolveNomadRPCAddress = %q, %v; want 100.101.229.60:4647", got, err)
		}
	}
	never := func(context.Context, string, string) ([]net.IP, error) { t.Fatal("looked up an IP"); return nil, nil }
	for _, addr := range []string{"", "100.101.229.60:4647", "[fd7a:115c:a1e0::60]:4647"} {
		if got, err := ResolveNomadRPCAddress(context.Background(), addr, never); err != nil || got != addr {
			t.Errorf("ResolveNomadRPCAddress(%q) = %q, %v", addr, got, err)
		}
	}
	v6 := func(context.Context, string, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("fd7a:115c:a1e0::60")}, nil
	}
	if got, _ := ResolveNomadRPCAddress(context.Background(), "nomad:4647", v6); got != "[fd7a:115c:a1e0::60]:4647" {
		t.Errorf("IPv6-only host = %q", got)
	}
}

// A macOS VM that failed because the worker user has no login session (issue #132) fails the same
// way on every rebuild, so it is retried hourly, not every FailedVMRetry.
func TestPlan_FailedVM_NeedsLoginSession_RetriedHourly(t *testing.T) {
	pool := basePool()
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	r := &Reconciler{Spec: &Spec{Pools: []Pool{pool}}, Options: Options{Now: func() time.Time { return now }}}
	name := VMName(pool.Name, "mac1", 0)
	failed := existingFrom(r.vmSpec(pool, testWorker("mac1"), name))
	failed.Status = "failed"
	failed.StatusMessage = `Error Domain=VZErrorDomain Code=-9 "The virtual machine encountered a security error." UserInfo={NSDebugDescription=Failed to get current host key}`
	failed.CPU, failed.Memory = 0, 0
	client := &fakeOrchardClient{workers: []orchard.Worker{onlineWorker("mac1")}, vms: []orchard.VM{failed}}
	r.Client = client

	failed.CreatedAt = now.Add(-(FailedVMRetry + time.Minute))
	client.vms[0] = failed
	plan, err := r.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Empty() {
		t.Fatalf("a login-session failure must not be rebuilt every %s, got %+v", FailedVMRetry, plan)
	}

	failed.CreatedAt = now.Add(-LoginSessionRetry)
	client.vms[0] = failed
	plan, err = r.Plan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Deletes) != 1 || len(plan.Creates) != 1 {
		t.Fatalf("want one rebuild after %s, got %+v", LoginSessionRetry, plan)
	}
	if !strings.Contains(plan.Deletes[0].Reason, "the worker user on mac1 has no login session") {
		t.Errorf("delete reason = %q, want the login hint", plan.Deletes[0].Reason)
	}
}

func TestNeedsLoginSession(t *testing.T) {
	for msg, want := range map[string]bool{
		"Failed to get current host key":                                true,
		`The virtual machine encountered a security error.`:             true,
		"SecKeyCreateRandomKey_ios failed: errSecInteractionNotAllowed": true,
		"failed to pull image":                                          false,
		"":                                                              false,
		"not enough room on the host for another VM (security of the pool)": false,
	} {
		if got := NeedsLoginSession(msg); got != want {
			t.Errorf("NeedsLoginSession(%q) = %v, want %v", msg, got, want)
		}
	}
}

func TestLoginSessionFailures(t *testing.T) {
	key := "Failed to get current host key"
	got := LoginSessionFailures([]orchard.VM{
		{Name: "macos-mac2-0", Worker: "mac2", Status: "failed", StatusMessage: key},
		{Name: "macos-mac1-1", Worker: "mac1", Status: "failed", StatusMessage: key},
		{Name: "macos-mac1-0", Worker: "mac1", Status: "failed", StatusMessage: key},
		{Name: "linux-mac1-0", Worker: "mac1", Status: "failed", StatusMessage: "failed to pull image"},
		{Name: "macos-mac3-0", Worker: "mac3", Status: "running", StatusMessage: key},
	})
	if len(got) != 2 || got[0].Worker != "mac1" || strings.Join(got[0].VMs, ",") != "macos-mac1-0,macos-mac1-1" || got[1].Worker != "mac2" {
		t.Fatalf("LoginSessionFailures = %+v", got)
	}
	if d := got[0].Describe(); !strings.Contains(d, "mac1") || !strings.Contains(d, "every 1h0m0s") {
		t.Errorf("Describe = %q", d)
	}
}

func TestVMIntegrationPolicyAndDrift(t *testing.T) {
	for _, network := range []string{NetworkShared, NetworkIsolated} {
		t.Run(network, func(t *testing.T) {
			pool := basePool()
			pool.Network = network
			desired := (&Reconciler{}).vmSpec(pool, testWorker("mac1"), "linux-mac1-0")
			if !desired.Headless || !desired.NoAudio || !desired.NoClipboard {
				t.Fatal("missing integration protections")
			}
			safe := existingFrom(desired)
			if specDrifted(desired, safe) {
				t.Fatal("matching spec drifted")
			}
			for name, mutate := range map[string]func(*orchard.VM){
				"clipboard": func(v *orchard.VM) { v.NoClipboard = false },
				"audio":     func(v *orchard.VM) { v.NoAudio = false },
				"display":   func(v *orchard.VM) { v.Headless = false },
				"nested":    func(v *orchard.VM) { v.Nested = true },
				"bridge":    func(v *orchard.VM) { v.Bridged = "en0" },
				"allow":     func(v *orchard.VM) { v.SoftnetAllow = []string{"out 1.1.1.1"} },
			} {
				t.Run(name, func(t *testing.T) {
					v := safe
					mutate(&v)
					if !specDrifted(desired, v) {
						t.Fatal("unsafe drift ignored")
					}
				})
			}
		})
	}
}
