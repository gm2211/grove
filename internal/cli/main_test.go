package cli

import (
	"context"
	"io"
	"os"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/install"
)

// TestMain keeps the Nomad-join waits out of every test: each real one polls this Mac's broker
// report for minutes. A test of one sets the seam itself.
func TestMain(m *testing.M) {
	verifyWorkerNomad = func(context.Context, io.Writer, time.Duration, bool) error { return nil }
	repairNomadJoin = func(context.Context, io.Writer) error { return nil }
	runNomadProbe = func(context.Context, io.Writer) error { return nil }
	verifyTailscaleSSH = func(context.Context, io.Writer) error { return nil }
	setupVerifyNomad = func(context.Context, install.Runner, io.Writer, string, string) error { return nil }
	verifyControlPlaneNomad = func(context.Context, io.Writer) error { return nil }
	os.Exit(m.Run())
}
