package nomadjobs

import (
	"github.com/hashicorp/nomad/jobspec2"
	"testing"
)

// Every production task starts with both output descriptors closed to Nomad;
// direct script unit tests continue testing setup/secret/timeout behavior.
func TestUntrustedTaskOutputDescriptors(t *testing.T) {
	for _, kind := range []string{"build", "agent", "shell"} {
		for _, pool := range []string{"linux", "macos"} {
			job, err := jobspec2.ParseWithConfig(&jobspec2.ParseConfig{Path: "job.hcl", Body: []byte(render(t, kind+".nomad.hcl", renderData{Kind: kind, Pool: pool}))})
			if err != nil {
				t.Fatal(err)
			}
			for _, group := range job.TaskGroups {
				for _, task := range group.Tasks {
					args, ok := task.Config["args"].([]interface{})
					if !ok || len(args) != 4 || args[0] != "-c" || args[1] != `exec /bin/bash "$@" >/dev/null 2>&1` || args[2] != "grove-output" {
						t.Errorf("%s/%s/%s lacks output quarantine", kind, pool, task.Name)
					}
				}
			}
		}
	}
}
