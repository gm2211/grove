package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func testGate(atMost time.Duration) (*idleGate, *time.Time, *bool) {
	now, noCredentials := time.Now(), true
	g := &idleGate{st: newSelfUpdateState(), unknown: func() bool { return noCredentials }, atMost: atMost,
		now: func() time.Time { return now }}
	return g, &now, &noCredentials
}

// Idle means no job runs on this Mac, waited for at most two hours.
func TestIdleGateWaitsForJobsAtMostTwoHours(t *testing.T) {
	g, now, _ := testGate(busyRestartWait)
	ctx, busy := context.Background(), true
	for waited := time.Duration(0); waited < busyRestartWait; waited += 10 * time.Minute {
		g.st.heardJobs(&busy)
		g.st.jobsAt = *now
		if g.idle(ctx) {
			t.Fatalf("idle after %s with a job running", waited)
		}
		*now = now.Add(10 * time.Minute)
	}
	g.st.jobsAt = *now
	if !g.idle(ctx) {
		t.Fatal("new jobs kept the update waiting past two hours")
	}
	if g.idle(ctx) {
		t.Fatal("the next wait did not start over")
	}
}

func TestIdleGateBelievesTheControlPlaneOverCredentials(t *testing.T) {
	g, now, noCredentials := testGate(busyRestartWait)
	ctx := context.Background()
	for _, running := range []bool{true, false} {
		*noCredentials = running // the opposite of what the credentials suggest
		g.st.heardJobs(&running)
		g.st.jobsAt = *now
		if g.idle(ctx) == running {
			t.Errorf("jobs running %v: idle %v", running, !running)
		}
	}
}

// No word from the control plane (an older one, or out of reach) is today's behaviour.
func TestIdleGateFallsBackToCredentials(t *testing.T) {
	g, now, noCredentials := testGate(busyRestartWait)
	ctx, busy := context.Background(), true
	stale := func() { g.st.heardJobs(&busy); g.st.jobsAt = now.Add(-jobsAnswerTTL) }
	for name, say := range map[string]func(){"never heard": func() {}, "not said": func() { g.st.heardJobs(nil) }, "stale": stale} {
		say()
		for _, credentials := range []bool{false, true} {
			*noCredentials = !credentials
			if g.idle(ctx) == credentials {
				t.Errorf("%s, credentials held %v: idle %v", name, credentials, credentials)
			}
		}
	}
}

// An older control plane's answer has no jobsRunning, and an answer clears an earlier one.
func TestBrokerFetchHearsWhetherJobsRunHere(t *testing.T) {
	body := `{"entries":[],"jobsRunning":true}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
	defer srv.Close()
	st := newSelfUpdateState()
	fetch := brokerFetch(srv.URL, time.Time{}, func(context.Context) (string, error) { return "t", nil }, nil, st, nil)
	if _, err := fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if running, known := st.jobsHere(time.Now()); !known || !running {
		t.Fatalf("running %v, known %v", running, known)
	}
	body = `{"entries":[]}`
	if _, err := fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, known := st.jobsHere(time.Now()); known {
		t.Fatal("an answer without the field left the old one standing")
	}
}

// The wait starts when there is something to do, not whenever the Mac happens to be busy.
func TestNothingToDoStartsNoWait(t *testing.T) {
	w := &fakeUpdateWorld{now: time.Unix(1_800_000_000, 0), idle: true}
	l := w.loop(true, nil)
	asked := 0
	l.idle = func(context.Context) bool { asked++; return true }
	l.lastLookup = w.now
	l.step(context.Background(), false)
	if asked != 0 {
		t.Fatalf("asked %d times with nothing to do", asked)
	}
}
