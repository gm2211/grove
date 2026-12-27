package cli

import (
	"context"
	"slices"
	"testing"
	"time"
)

// A look that finds a job running is repeated a minute later, not half an hour later.
func TestControllerHealLoop_LooksAgainSoonWhileBusy(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var waits []time.Duration
	after := func(d time.Duration) <-chan time.Time {
		waits = append(waits, d)
		c := make(chan time.Time, 1)
		if len(waits) == 5 {
			cancel() // c stays empty: only the cancelled context ends the loop
			return c
		}
		c <- time.Time{}
		return c
	}
	busy := []bool{true, true, false, false}
	looks := 0
	controllerHealLoop(ctx, after, func() bool { looks++; return busy[looks-1] })
	want := []time.Duration{controllerHealFirst, controllerHealBusy, controllerHealBusy, controllerHealInterval, controllerHealInterval}
	if !slices.Equal(waits, want) || looks != 4 {
		t.Fatalf("waits = %v after %d looks, want %v after 4", waits, looks, want)
	}
}
