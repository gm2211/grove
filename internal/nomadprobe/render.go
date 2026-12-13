package nomadprobe

import (
	"bytes"
	"fmt"
	"regexp"
	"text/template"

	"github.com/gm2211/grove/internal/dispatch"
	nomadjobs "github.com/gm2211/grove/nomad/jobs"
)

const probeFile = "probe.nomad.hcl"

var (
	nodeIDRE   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	poolNameRE = regexp.MustCompile(`^[a-z][a-z0-9]*$`)
	nodePoolRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,62}$`)
	vmNameRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,80}$`)
	idRE       = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// JobData is everything probe.nomad.hcl is rendered with. Nothing in it comes from a caller: the
// control plane takes the node from Nomad, the pool names from fleet.yaml and the VM name from
// Orchard.
type JobData struct {
	// VM is the Orchard VM's name and ID the request's 32-hex id; the job is grove-probe-<VM>-<id8>.
	VM string
	ID string
	// Pool is the fleet pool, NodePool its Nomad node pool ("" for none).
	Pool     string
	NodePool string
	// NodeID is the Nomad node's UUID.
	NodeID string
	// RunnerImage is a Linux pool's validated runner image.
	RunnerImage string
	// MacOS and Xcode pick the macOS task (and, with hostXcode, `xcodebuild -version`).
	MacOS bool
	Xcode bool
}

// JobID is the Nomad job id of the probe: grove-probe-<vm>-<id8>.
func (d JobData) JobID() string { return "grove-probe-" + d.VM + "-" + d.ID[:8] }

type templateData struct {
	Name        string
	NodePool    string
	NodeID      string
	RunnerImage string
	MacOS       bool
	Xcode       bool
}

// Render validates d and renders the probe job's HCL.
func Render(d JobData) (string, error) {
	switch {
	case !vmNameRE.MatchString(d.VM):
		return "", fmt.Errorf("nomadprobe: VM name %q is not one a job id may carry", d.VM)
	case !idRE.MatchString(d.ID):
		return "", fmt.Errorf("nomadprobe: bad request id")
	case !poolNameRE.MatchString(d.Pool):
		return "", fmt.Errorf("nomadprobe: bad pool name %q", d.Pool)
	case d.NodePool != "" && !nodePoolRE.MatchString(d.NodePool):
		return "", fmt.Errorf("nomadprobe: bad node pool name %q", d.NodePool)
	case !nodeIDRE.MatchString(d.NodeID):
		return "", fmt.Errorf("nomadprobe: bad node id %q", d.NodeID)
	}
	image := ""
	if !d.MacOS {
		var err error
		if image, err = dispatch.RunnerImageOrDefault(d.RunnerImage); err != nil {
			return "", fmt.Errorf("nomadprobe: %w", err)
		}
	}
	tmpl, err := template.New(probeFile).ParseFS(nomadjobs.FS, probeFile)
	if err != nil {
		return "", fmt.Errorf("nomadprobe: parse %s: %w", probeFile, err)
	}
	var buf bytes.Buffer
	data := templateData{Name: d.JobID(), NodePool: d.NodePool, NodeID: d.NodeID, RunnerImage: image, MacOS: d.MacOS, Xcode: d.MacOS && d.Xcode}
	if err := tmpl.ExecuteTemplate(&buf, probeFile, data); err != nil {
		return "", fmt.Errorf("nomadprobe: render %s: %w", probeFile, err)
	}
	return buf.String(), nil
}
