package nomadjobs

import (
	"strings"
	"testing"
	"text/template"

	"github.com/hashicorp/nomad/jobspec2"
)

// probeData mirrors internal/nomadprobe's templateData: all probe.nomad.hcl may be rendered with.
// A template that read any other field would fail to execute.
type probeData struct {
	Name        string
	NodePool    string
	NodeID      string
	RunnerImage string
	MacOS       bool
	Xcode       bool
}

const probeNode = "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"

func renderProbe(t *testing.T, d probeData) string {
	t.Helper()
	tmpl, err := template.New("probe.nomad.hcl").ParseFS(FS, "probe.nomad.hcl")
	if err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	if err := tmpl.ExecuteTemplate(&sb, "probe.nomad.hcl", d); err != nil {
		t.Fatal(err)
	}
	return sb.String()
}

// The probe is one fixed command on exactly one node: no payload, no meta, no env, no caller input.
func TestProbeJobIsOneFixedCommandOnOneNode(t *testing.T) {
	cases := map[string]probeData{
		"linux":     {Name: "grove-probe-linux-mac1-1-01234567", NodePool: "linux", NodeID: probeNode, RunnerImage: "ghcr.io/gm2211/grove-runner@sha256:abc"},
		"macos":     {Name: "grove-probe-macos-mac1-1-01234567", NodePool: "macos", NodeID: probeNode, MacOS: true},
		"xcode":     {Name: "grove-probe-macos-mac1-1-01234567", NodePool: "macos", NodeID: probeNode, MacOS: true, Xcode: true},
		"no-nodepl": {Name: "grove-probe-linux-mac1-1-01234567", NodeID: probeNode, RunnerImage: "img:1"},
	}
	for name, d := range cases {
		t.Run(name, func(t *testing.T) {
			hcl := renderProbe(t, d)
			var code []string
			for _, line := range strings.Split(hcl, "\n") {
				if !strings.HasPrefix(strings.TrimSpace(line), "#") {
					code = append(code, line)
				}
			}
			body := strings.Join(code, "\n")
			for _, bad := range []string{"parameterized", "dispatch_payload", "meta", "env", "template", "NOMAD_META", "artifact", "volume", "network", "privileged", "mount"} {
				if strings.Contains(body, bad) {
					t.Errorf("the probe mentions %q:\n%s", bad, hcl)
				}
			}
			job, err := jobspec2.ParseWithConfig(&jobspec2.ParseConfig{Path: "job.hcl", Body: []byte(hcl)})
			if err != nil {
				t.Fatalf("%v\n%s", err, hcl)
			}
			if *job.ID != d.Name || *job.Type != "batch" || job.ParameterizedJob != nil || len(job.Meta) != 0 {
				t.Errorf("job = %s %s parameterized=%v meta=%v", *job.ID, *job.Type, job.ParameterizedJob, job.Meta)
			}
			if len(job.Constraints) != 1 || job.Constraints[0].LTarget != "${node.unique.id}" || job.Constraints[0].RTarget != probeNode || (job.Constraints[0].Operand != "=" && job.Constraints[0].Operand != "") {
				t.Errorf("constraints = %+v, want exactly one on the node id", job.Constraints)
			}
			if d.NodePool != "" && (job.NodePool == nil || *job.NodePool != d.NodePool) {
				t.Errorf("node pool = %v, want %q", job.NodePool, d.NodePool)
			}
			if d.NodePool == "" && job.NodePool != nil && *job.NodePool != "" && *job.NodePool != "default" {
				t.Errorf("node pool = %q, want none", *job.NodePool)
			}
			if r := job.Reschedule; r == nil || r.Attempts == nil || *r.Attempts != 0 || r.Unlimited == nil || *r.Unlimited {
				t.Errorf("reschedule = %+v, want attempts 0, not unlimited", r)
			}
			if len(job.TaskGroups) != 1 || len(job.TaskGroups[0].Tasks) != 1 {
				t.Fatalf("want one group with one task:\n%s", hcl)
			}
			g := job.TaskGroups[0]
			if rp := g.RestartPolicy; rp == nil || *rp.Attempts != 0 || *rp.Mode != "fail" {
				t.Errorf("restart = %+v, want attempts 0 mode fail", rp)
			}
			task := g.Tasks[0]
			if task.Resources == nil || *task.Resources.CPU != 50 || *task.Resources.MemoryMB != 32 {
				t.Errorf("resources = %+v, want cpu 50 memory 32", task.Resources)
			}
			if len(task.Env) != 0 || task.DispatchPayload != nil || len(task.Templates) != 0 || len(task.Artifacts) != 0 {
				t.Errorf("task carries env/payload/templates/artifacts: %+v", task)
			}
			switch {
			case !d.MacOS:
				if task.Driver != "docker" || task.User != "" || task.Config["image"] != d.RunnerImage || task.Config["command"] != "sh" {
					t.Errorf("linux task = %s %q %v", task.Driver, task.User, task.Config)
				}
				args, _ := task.Config["args"].([]any)
				if len(args) != 2 || args[0] != "-c" || args[1] != "echo grove-probe-ok" {
					t.Errorf("args = %v", task.Config["args"])
				}
			case d.Xcode:
				if task.Driver != "raw_exec" || task.User != "_grovejob" || task.Config["command"] != "/usr/bin/xcodebuild" {
					t.Errorf("xcode task = %s %q %v", task.Driver, task.User, task.Config)
				}
			default:
				if task.Driver != "raw_exec" || task.User != "_grovejob" || task.Config["command"] != "/bin/echo" {
					t.Errorf("macos task = %s %q %v", task.Driver, task.User, task.Config)
				}
			}
		})
	}
}

// The macOS probe runs as the same unprivileged user, on the same driver, as the shell job's main
// task: the probe invents no privilege path.
func TestProbeMacOSMirrorsTheShellJobsUser(t *testing.T) {
	shell := render(t, "shell.nomad.hcl", renderData{Kind: "shell", Pool: "macos", OS: "darwin"})
	probe := renderProbe(t, probeData{Name: "grove-probe-x-01234567", NodeID: probeNode, MacOS: true})
	for _, want := range []string{`driver = "raw_exec"`, `user = "_grovejob"`} {
		if !strings.Contains(shell, want) && !strings.Contains(shell, strings.ReplaceAll(want, " = ", "   = ")) {
			t.Fatalf("the shell job no longer has %q", want)
		}
	}
	if !strings.Contains(probe, `driver = "raw_exec"`) || !strings.Contains(probe, `user   = "_grovejob"`) {
		t.Errorf("probe:\n%s", probe)
	}
	if strings.Contains(probe, `user   = "root"`) {
		t.Error("the probe runs as root")
	}
}
