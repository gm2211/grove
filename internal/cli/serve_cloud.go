package cli

import (
	"path/filepath"
	"time"

	"github.com/gm2211/grove/internal/cloudnode"
	"github.com/gm2211/grove/internal/config"
)

// cloudNodeTick is how often grove serve checks its cloud-node tunnels.
const cloudNodeTick = 30 * time.Second

// cloudNodePaths are the cloud-node store and status file, next to devices.json.
func cloudNodePaths(cfgPath string) (store, status string) {
	dir := filepath.Dir(cfgPath)
	return filepath.Join(dir, cloudnode.FileName), filepath.Join(dir, cloudnode.StatusFileName)
}

// newCloudNodeManager is grove serve's cloud-node tunnels (internal/cloudnode), or nil when this
// control plane runs Nomad without mutual TLS (no node may join then) or doesn't know its Nomad RPC
// address. The SSH key is made on first use, so a control plane with no cloud node needs nothing.
func newCloudNodeManager(cfg *config.Config, cfgPath string) (*cloudnode.Manager, error) {
	e := nodeEnroller(cfg)
	if e == nil || e.RPCAddress == "" {
		return nil, nil
	}
	storePath, statusPath := cloudNodePaths(cfgPath)
	dir, err := config.CredentialsDir()
	if err != nil {
		return nil, err
	}
	signer, err := cloudnode.LoadOrCreateKey(filepath.Join(dir, cloudnode.KeyFileName))
	if err != nil {
		return nil, err
	}
	return &cloudnode.Manager{
		Store:      cloudnode.NewStore(storePath),
		Signer:     signer,
		Identity:   e.CloudIdentity,
		Registered: e.Registered,
		NomadRPC:   e.RPCAddress,
		StatusPath: statusPath,
	}, nil
}

// machineNodePool is the roll call's fleet.Options.GPUNodes: an approved GPU node's pool, else a
// live cloud node's.
func machineNodePool(gpu func(string) (string, bool), cloud *cloudnode.Manager) func(string) (string, bool) {
	return func(name string) (string, bool) {
		if gpu != nil {
			if pool, ok := gpu(name); ok {
				return pool, true
			}
		}
		if cloud != nil {
			return cloud.Store.PoolOf(name)
		}
		return "", false
	}
}
