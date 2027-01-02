package cli

import (
	"context"
	"fmt"
	"os"
	"runtime"

	"github.com/gm2211/grove/internal/sandbox"
)

// takePrivate is a private job's runner side of POST /private/take: it takes the job's key and
// sealed input from grove serve's memory, once, and the grove binary the guest helper runs. The key
// stays in this process's memory until the bundle carries it into the VM (internal/sandbox).
func takePrivate(ctx context.Context, ticket string) (*sandbox.PrivateRun, error) {
	// The guest is an Apple-silicon Mac; the helper is this very binary, so it must be one too.
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		return nil, fmt.Errorf("a private job's runner must be a darwin/arm64 grove (this one is %s/%s)", runtime.GOOS, runtime.GOARCH)
	}
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("find the grove binary for the guest: %w", err)
	}
	bin, err := os.ReadFile(self)
	if err != nil {
		return nil, fmt.Errorf("read the grove binary for the guest: %w", err)
	}
	client, err := newAPIClient()
	if err != nil {
		return nil, err
	}
	taken, err := client.TakePrivateKey(ctx, ticket)
	if err != nil {
		// The error names the route and status, never the key.
		return nil, fmt.Errorf("take the private job's key: %w", err)
	}
	return &sandbox.PrivateRun{
		Ticket:      ticket,
		Model:       os.Getenv("NOMAD_META_private_model"),
		Server:      os.Getenv("NOMAD_META_private_server"),
		Key:         taken.Key,
		Input:       taken.Input,
		GuestBinary: bin,
	}, nil
}
