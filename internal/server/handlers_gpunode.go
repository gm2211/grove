package server

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/gm2211/grove/internal/compute"
	"github.com/gm2211/grove/internal/fleet"
)

// GPUNodeMeta is the Nomad client meta key a GPU node sets (to "true"): the cutoff drains such a
// node like a VM's.
const GPUNodeMeta = "grove_gpu_node"

// GPUReportHeader is the header an approved GPU node sends on its broker poll: its GPU, as
// compute.GPU JSON (what nvidia-smi says), at most maxGPUReport bytes.
const GPUReportHeader = "Grove-Gpu"

const maxGPUReport = 1024

// gpuNodeOnline is how recently a GPU node must have polled to be offered as online.
const gpuNodeOnline = 2 * time.Minute

// GPUNodeEnroller hands an approved GPU node its Nomad identity; *fleet.GPUNodeEnroller
// implements it.
type GPUNodeEnroller interface {
	Pool() string
	Registered(ctx context.Context, name, pool string) (bool, error)
	Identity(ctx context.Context, name string) (*fleet.NodeIdentity, error)
}

// GPUNodeStatus is the part of a GPU node's broker poll answer that says where it stands.
type GPUNodeStatus struct {
	// Pool is the GPU node pool it belongs to, "" when fleet.yaml has none yet.
	Pool string `json:"pool"`
	// Registered is whether its Nomad client is registered there; until it is, the node asks for
	// an identity (?nomadNode=1), which then carries an introduction token.
	Registered bool `json:"registered"`
	// Error says why no identity could be given, when the node asked for one.
	Error string `json:"error,omitempty"`
}

type gpuReport struct {
	gpu  compute.GPU
	seen time.Time
}

// gpuReports holds what each GPU node last reported. Memory only.
type gpuReports struct {
	mu sync.Mutex
	m  map[string]gpuReport
}

// ParseGPUReport reads GPUReportHeader; ok is false when it is missing or doesn't parse as a CUDA
// GPU with memory.
func ParseGPUReport(h http.Header) (compute.GPU, bool) {
	v := h.Get(GPUReportHeader)
	if v == "" || len(v) > maxGPUReport {
		return compute.GPU{}, false
	}
	var g compute.GPU
	if err := json.Unmarshal([]byte(v), &g); err != nil || g.Backend != compute.BackendCUDA || g.MemoryMiB <= 0 || g.MemoryMiB > compute.MaxMemoryGiB*1024 {
		return compute.GPU{}, false
	}
	// Re-derive everything a node could dress up: only these fields, cleaned.
	clean := compute.GPU{Backend: compute.BackendCUDA, Vendor: "nvidia", Model: compute.Slug(g.Model), MemoryMiB: g.MemoryMiB, Count: max(1, min(g.Count, 64))}
	if fromLabels, ok := compute.FromLabels(map[string]string{compute.LabelBackend: "cuda", compute.LabelMemory: "1", compute.LabelCompute: g.ComputeCapability}); ok {
		clean.ComputeCapability = fromLabels.ComputeCapability
	}
	return clean, true
}

// SetGPUReport sets GPUReportHeader.
func SetGPUReport(h http.Header, g compute.GPU) {
	b, err := json.Marshal(g)
	if err == nil && len(b) <= maxGPUReport {
		h.Set(GPUReportHeader, string(b))
	}
}

// gpuNodePoll handles the GPU node part of a broker poll: p's credential is bound and of
// RoleGPUNode. It records the node's GPU report, says where the node stands, and hands it a Nomad
// identity when it asks for one (?nomadNode=1).
func (s *Server) gpuNodePoll(r *http.Request, name string, resp *BrokerEntriesResponse) {
	if g, ok := ParseGPUReport(r.Header); ok {
		s.gpuReports.mu.Lock()
		s.gpuReports.m[name] = gpuReport{gpu: g, seen: time.Now()}
		s.gpuReports.mu.Unlock()
	}
	e := s.opts.GPUNodes
	if e == nil {
		resp.GPUNode = &GPUNodeStatus{Error: "this control plane has no GPU node support configured"}
		return
	}
	st := &GPUNodeStatus{Pool: e.Pool()}
	resp.GPUNode = st
	if st.Pool == "" {
		st.Error = "fleet.yaml has no GPU node pool (a pool with gpu: {backend: cuda})"
		return
	}
	if reg, err := e.Registered(r.Context(), name, st.Pool); err == nil {
		st.Registered = reg
	}
	if r.URL.Query().Get("nomadNode") != "1" {
		return
	}
	id, err := e.Identity(r.Context(), name)
	if err != nil {
		st.Error = err.Error()
		s.log.Warn("gpu node: no Nomad identity", "node", name, "err", err)
		return
	}
	resp.NomadNode = id
	s.log.Info("gpu node: Nomad identity collected", "node", name, "pool", id.NodePool, "until", id.NotAfter, "introToken", id.IntroToken != "")
}

// GPUNodes lists every approved GPU node with what it last reported, for the compute catalog
// (fleet.Spec.ComputeOffers). A node that never reported a GPU is left out.
func (s *Server) GPUNodes() []fleet.GPUNode {
	if s.opts.AccessStore == nil || s.opts.GPUNodes == nil {
		return nil
	}
	pool := s.opts.GPUNodes.Pool()
	approved := s.opts.AccessStore.GPUNodeNames()
	now := time.Now()
	s.gpuReports.mu.Lock()
	defer s.gpuReports.mu.Unlock()
	var out []fleet.GPUNode
	for name := range approved {
		rep, ok := s.gpuReports.m[name]
		if !ok {
			continue
		}
		out = append(out, fleet.GPUNode{Name: name, Pool: pool, GPU: rep.gpu, Online: now.Sub(rep.seen) < gpuNodeOnline})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// GPUNodePool says which GPU node pool name belongs to, for the roll call (fleet.Options.GPUNodes):
// only a machine with a live approved GPU node credential, and only the GPU node pool.
func (s *Server) GPUNodePool(name string) (string, bool) {
	if s.opts.AccessStore == nil || s.opts.GPUNodes == nil || !s.opts.AccessStore.GPUNodeNames()[name] {
		return "", false
	}
	pool := s.opts.GPUNodes.Pool()
	return pool, pool != ""
}
