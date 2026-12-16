package fleet

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/gm2211/grove/internal/pki"
)

// NodeIdentity is what a GPU node's Nomad client needs to join: grove's CA, a certificate and key
// of its own (pki.CA.IssueNode, bound to its name), and, until it has registered, an introduction
// token bound to its name and its GPU node pool. It travels only in the answer to that node's own
// broker poll (internal/server handlers_gpunode.go), never in argv, a log or a file other than the
// node's root-only Nomad TLS directory. String never prints the key or the token.
type NodeIdentity struct {
	Name     string    `json:"name"`
	NodePool string    `json:"nodePool"`
	CA       string    `json:"ca"`
	Cert     string    `json:"cert"`
	Key      string    `json:"key"`
	NotAfter time.Time `json:"notAfter"`
	// IntroToken is empty once the node has registered (a renewal).
	IntroToken string `json:"introToken,omitempty"`
	// Servers is the Nomad RPC address the node dials, "ip:4647", resolved by the control plane.
	Servers []string `json:"servers"`
}

func (n NodeIdentity) String() string {
	return fmt.Sprintf("fleet.NodeIdentity{%s in %s, until %s, key and token elided}", n.Name, n.NodePool, n.NotAfter.UTC().Format(time.RFC3339))
}

// GoString is String.
func (n NodeIdentity) GoString() string { return n.String() }

// GPUNodeEnroller hands approved GPU nodes their Nomad identity. It is Enrol for machines that
// have no VM: the node pulls it over its bound broker credential instead of grove pushing it over
// Orchard exec, and the same rules hold (a certificate of its own for a day, renewed at half-life;
// an introduction token only while it isn't registered, bound to its name and node pool).
type GPUNodeEnroller struct {
	// Spec loads the fleet spec, fresh on every call.
	Spec   func() (*Spec, error)
	CA     string // PEM of grove's Nomad CA (NodeTLS.CA)
	Certs  NodeCertIssuer
	Intros interface {
		CreateIntroToken(ctx context.Context, nodeName, nodePool string, ttl time.Duration) (string, error)
	}
	Pools interface {
		EnsureNodePool(ctx context.Context, name, description string) error
	}
	Nodes      NodeLister
	RPCAddress string
	Now        func() time.Time
}

// Pool is the GPU node pool approved GPU nodes join: the first pool by name with gpu.backend cuda,
// or "" when fleet.yaml has none (and then no GPU node gets an identity).
func (e *GPUNodeEnroller) Pool() string {
	if e == nil || e.Spec == nil {
		return ""
	}
	spec, err := e.Spec()
	if err != nil || spec == nil {
		return ""
	}
	var names []string
	for _, p := range spec.Pools {
		if p.Nodes() {
			names = append(names, p.Name)
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

// Registered reports whether a live, eligible Nomad node named name is in pool.
func (e *GPUNodeEnroller) Registered(ctx context.Context, name, pool string) (bool, error) {
	nodes, err := e.Nodes.ListNodeSummaries(ctx)
	if err != nil {
		return false, err
	}
	for _, n := range nodes {
		if n.Name == name && n.NodePool == pool && n.Status != "down" && n.Eligible {
			return true, nil
		}
	}
	return false, nil
}

// Identity issues name's Nomad identity for the GPU node pool. The caller has checked that name is
// an approved GPU node asking over its own bound credential.
func (e *GPUNodeEnroller) Identity(ctx context.Context, name string) (*NodeIdentity, error) {
	if e == nil || e.Certs == nil || e.Intros == nil || e.Pools == nil || e.Nodes == nil {
		return nil, errors.New("this control plane runs Nomad without mutual TLS, so it has no identity to give a GPU node")
	}
	if strings.TrimSpace(e.RPCAddress) == "" {
		return nil, errors.New("this control plane does not know its Nomad RPC address")
	}
	pool := e.Pool()
	if pool == "" {
		return nil, errors.New("fleet.yaml has no GPU node pool (a pool with gpu: {backend: cuda}); add one (docs/GPU.md)")
	}
	return e.IdentityIn(ctx, name, pool)
}

// IdentityIn is Identity for the node pool pool, which the caller has chosen: a cloud node's pool
// (internal/cloudnode) is the one its operator added it to.
func (e *GPUNodeEnroller) IdentityIn(ctx context.Context, name, pool string) (*NodeIdentity, error) {
	if e == nil || e.Certs == nil || e.Intros == nil || e.Pools == nil || e.Nodes == nil {
		return nil, errors.New("this control plane runs Nomad without mutual TLS, so it has no identity to give a node")
	}
	if strings.TrimSpace(e.RPCAddress) == "" {
		return nil, errors.New("this control plane does not know its Nomad RPC address")
	}
	now := time.Now()
	if e.Now != nil {
		now = e.Now()
	}
	cert, err := e.Certs.IssueNode(name, now, pki.NodeCertValidity)
	if err != nil {
		return nil, err
	}
	id := &NodeIdentity{Name: name, NodePool: pool, CA: e.CA, Cert: cert.Cert, Key: cert.Key, NotAfter: cert.NotAfter, Servers: []string{e.RPCAddress}}
	registered, err := e.Registered(ctx, name, pool)
	if err != nil {
		return nil, err
	}
	if !registered {
		if err := e.Pools.EnsureNodePool(ctx, pool, "grove node pool "+pool); err != nil {
			return nil, err
		}
		if id.IntroToken, err = e.Intros.CreateIntroToken(ctx, name, pool, introTokenTTL); err != nil {
			return nil, err
		}
	}
	return id, nil
}

// CloudIdentity is IdentityIn for a cloud node (internal/cloudnode): only when pool is, in
// fleet.yaml as it is now, a cloud pool (Pool.Cloud), so an operator's typo or a changed fleet.yaml
// can never put an untrusted machine into a pool whose jobs trust their machine.
func (e *GPUNodeEnroller) CloudIdentity(ctx context.Context, name, pool string) (*NodeIdentity, error) {
	if e == nil || e.Spec == nil {
		return nil, errors.New("this control plane runs Nomad without mutual TLS, so it has no identity to give a cloud node")
	}
	spec, err := e.Spec()
	if err != nil {
		return nil, err
	}
	for _, p := range spec.Pools {
		if p.Name == pool {
			if !p.CloudNodes() {
				return nil, fmt.Errorf("pool %q is not a cloud pool (cloud: {} in fleet.yaml); a cloud node joins only a cloud pool", pool)
			}
			return e.IdentityIn(ctx, name, pool)
		}
	}
	return nil, fmt.Errorf("fleet.yaml has no pool %q", pool)
}
