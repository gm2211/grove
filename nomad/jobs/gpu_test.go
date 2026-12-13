package nomadjobs

import (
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
