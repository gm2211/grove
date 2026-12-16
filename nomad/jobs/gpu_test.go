package nomadjobs

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/hashicorp/nomad/jobspec2"
)

// A cuda pool's main task asks Nomad for one NVIDIA GPU and runs on the NVIDIA runtime; no other
// task does, and no other pool's job asks for a GPU at all.
func TestCUDAPoolMainTaskGetsOneGPU(t *testing.T) {
	for _, file := range []string{"build.nomad.hcl", "agent.nomad.hcl", "shell.nomad.hcl"} {
		for _, gpu := range []string{"cuda", "", "metal"} {
			data := renderData{Kind: "build", Pool: "gpu", NodePool: "gpu", OS: "linux", GPU: gpu}
			if gpu == "metal" {
				data.OS, data.Pool = "darwin", "metal"
			}
			hcl := render(t, file, data)
			job, err := jobspec2.ParseWithConfig(&jobspec2.ParseConfig{Path: "job.hcl", Body: []byte(hcl)})
			if err != nil {
				t.Fatalf("%s/%q: %v\n%s", file, gpu, err, hcl)
			}
			sawMain := false
			for _, task := range job.TaskGroups[0].Tasks {
				var devices int
				if task.Resources != nil {
					for _, d := range task.Resources.Devices {
						if d.Name != "nvidia/gpu" || d.Count == nil || *d.Count != 1 {
							t.Errorf("%s/%q task %s: device %+v, want nvidia/gpu x1", file, gpu, task.Name, d)
						}
						devices++
					}
				}
				runtime, _ := task.Config["runtime"].(string)
				wantGPU := gpu == "cuda" && task.Name == "main"
				if task.Name == "main" {
					sawMain = true
				}
				if wantGPU && (devices != 1 || runtime != "nvidia") {
					t.Errorf("%s/%q main: devices=%d runtime=%q, want one GPU on the nvidia runtime", file, gpu, devices, runtime)
				}
				if !wantGPU && (devices != 0 || runtime != "") {
					t.Errorf("%s/%q task %s: devices=%d runtime=%q, want none", file, gpu, task.Name, devices, runtime)
				}
			}
			if !sawMain {
				t.Errorf("%s: no main task", file)
			}
		}
	}
}

// A GPU or cloud node has no meta.pool (only a fleet VM's startup script writes it), so a job for
// such a pool must not ask for it, or no node ever fits (g-windows, 2026-12-16). The node pool
// holds the job instead; without one the constraint stays, so a job is never left unpinned.
func TestMachinePoolJobsAreHeldByNodePoolAlone(t *testing.T) {
	for _, file := range []string{"build.nomad.hcl", "agent.nomad.hcl", "shell.nomad.hcl"} {
		for _, c := range []struct {
			name           string
			machines       bool
			nodePool       string
			wantConstraint bool
		}{
			{"gpu node pool", true, "cuda", false},
			{"machines without a node pool", true, "", true},
			{"vm pool", false, "linux", true},
		} {
			hcl := render(t, file, renderData{Kind: "build", Pool: "p", NodePool: c.nodePool, OS: "linux", Machines: c.machines})
			job, err := jobspec2.ParseWithConfig(&jobspec2.ParseConfig{Path: "job.hcl", Body: []byte(hcl)})
			if err != nil {
				t.Fatalf("%s/%s: %v\n%s", file, c.name, err, hcl)
			}
			got := false
			for _, con := range job.Constraints {
				got = got || con.LTarget == "${meta.pool}"
			}
			if got != c.wantConstraint {
				t.Errorf("%s/%s: meta.pool constraint = %v, want %v", file, c.name, got, c.wantConstraint)
			}
			if c.nodePool != "" && (job.NodePool == nil || *job.NodePool != c.nodePool) {
				t.Errorf("%s/%s: node pool = %v, want %s", file, c.name, job.NodePool, c.nodePool)
			}
		}
	}
}

// Under WSL2 the NVIDIA runtime shows a job every card, so a cuda job is held to the one Nomad
// assigned by its id: handed to run.sh as an argument and exported after the job's own env.
func TestCUDAJobIsHeldToItsAssignedGPU(t *testing.T) {
	for _, file := range []string{"build.nomad.hcl", "agent.nomad.hcl", "shell.nomad.hcl"} {
		for _, gpu := range []string{"cuda", ""} {
			hcl := render(t, file, renderData{Kind: "build", Pool: "p", NodePool: "p", OS: "linux", GPU: gpu, Machines: gpu != ""})
			job, err := jobspec2.ParseWithConfig(&jobspec2.ParseConfig{Path: "job.hcl", Body: []byte(hcl)})
			if err != nil {
				t.Fatalf("%s/%q: %v", file, gpu, err)
			}
			for _, task := range job.TaskGroups[0].Tasks {
				if task.Name != "main" {
					continue
				}
				args, _ := task.Config["args"].([]any)
				var runSH string
				for _, tpl := range task.Templates {
					if tpl.DestPath != nil && *tpl.DestPath == "local/run.sh" {
						runSH = *tpl.EmbeddedTmpl
					}
				}
				if len(args) < 4 || args[0] != "-c" || args[1] != `exec /bin/bash "$@" >/dev/null 2>&1` || args[2] != "grove-output" {
					t.Fatalf("%s: missing output quarantine wrapper", file)
				}
				args = args[3:]
				if gpu == "" {
					if len(args) != 1 || strings.Contains(runSH, "CUDA_VISIBLE_DEVICES") {
						t.Errorf("%s: a job without a GPU got one: args %v", file, args)
					}
					continue
				}
				if len(args) != 2 || args[1] != "${NVIDIA_VISIBLE_DEVICES}" {
					t.Fatalf("%s: args %v, want the assigned GPU's id second", file, args)
				}
				_, block, ok := strings.Cut(runSH, "# grove:gpu begin")
				block, _, ok2 := strings.Cut(block, "# grove:gpu end")
				if !ok || !ok2 || strings.Index(runSH, "# grove:gpu begin") < strings.LastIndex(runSH, "env_json") {
					t.Fatalf("%s: no grove:gpu block after the job's env", file)
				}
				script := "set -euo pipefail\nexport CUDA_VISIBLE_DEVICES=0\n" + block + "\necho \"$CUDA_VISIBLE_DEVICES\""
				out, err := exec.Command("/bin/bash", "-c", script, "run.sh", "GPU-1234-ab").CombinedOutput()
				if err != nil || strings.TrimSpace(string(out)) != "GPU-1234-ab" {
					t.Errorf("%s: CUDA_VISIBLE_DEVICES = %q %v", file, out, err)
				}
				for _, bad := range []string{"void", "all", "", "${NVIDIA_VISIBLE_DEVICES}"} {
					if err := exec.Command("/bin/bash", "-c", script, "run.sh", bad).Run(); err == nil {
						t.Errorf("%s: ran with no assigned GPU (%q)", file, bad)
					}
				}
			}
		}
	}
}

// The memory variant takes only a card with that much, under a name of its own.
func TestCUDAMemoryVariantConstrainsTheDevice(t *testing.T) {
	for _, file := range []string{"build.nomad.hcl", "agent.nomad.hcl", "shell.nomad.hcl"} {
		hcl := render(t, file, renderData{Kind: "shell", Pool: "cuda", NodePool: "cuda", OS: "linux", GPU: "cuda", Machines: true, GPUMinMiB: 16239})
		job, err := jobspec2.ParseWithConfig(&jobspec2.ParseConfig{Path: "job.hcl", Body: []byte(hcl)})
		if err != nil {
			t.Fatalf("%s: %v\n%s", file, err, hcl)
		}
		if *job.ID != "grove-shell-cuda-gpu16239" {
			t.Errorf("%s: job %s", file, *job.ID)
		}
		for _, task := range job.TaskGroups[0].Tasks {
			if task.Name != "main" {
				continue
			}
			c := task.Resources.Devices[0].Constraints
			if len(c) != 1 || c[0].LTarget != "${device.attr.memory}" || c[0].Operand != ">=" || c[0].RTarget != "16239 MiB" {
				t.Errorf("%s: device constraints %+v", file, c)
			}
		}
	}
}
