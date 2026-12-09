package fleet

import (
	"os"
	"testing"

	"github.com/gm2211/grove/internal/orchard"
)

// TestMain keeps tests that run a whole startup script from waiting two minutes for a credential
// broker that isn't there (see brokerFetchTries).
func TestMain(m *testing.M) {
	brokerFetchTries = 1
	os.Exit(m.Run())
}

// testWorker is a worker with no labels, i.e. a Mac with no Xcode.
func testWorker(name string) orchard.Worker { return orchard.Worker{Name: name} }
