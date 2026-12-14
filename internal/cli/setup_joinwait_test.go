package cli

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestJoinDeadlineUsesOwnClock(t *testing.T) {
	now := time.Date(2026, 12, 4, 23, 53, 0, 0, time.UTC)
	cases := []struct {
		name  string
		start joinStart
		want  time.Duration
	}{
		{"expiresIn wins over a skewed expiresAt", joinStart{ExpiresIn: 600, ExpiresAt: now.Add(2 * time.Minute)}, 10 * time.Minute},
		{"old control plane, plausible expiresAt", joinStart{ExpiresAt: now.Add(9 * time.Minute)}, 9 * time.Minute},
		{"old control plane, clock far behind", joinStart{ExpiresAt: now.Add(-3 * time.Minute)}, defaultJoinWait},
		{"old control plane, clock far ahead", joinStart{ExpiresAt: now.Add(3 * time.Hour)}, defaultJoinWait},
	}
	for _, tc := range cases {
		if got := joinDeadline(&tc.start, now).Sub(now); got != tc.want {
			t.Errorf("%s: wait %v, want %v", tc.name, got, tc.want)
		}
	}
	if got := joinWaitMessage(now.Add(10*time.Minute), now); got != "Waiting up to 10 minutes (until 00:03)..." {
		t.Errorf("joinWaitMessage = %q", got)
	}
}

// One failed poll used to end setup on the spot, minutes before the operator approved. Now a
// blip is retried until the deadline, and approval still gets through.
func TestWaitForJoinSurvivesTransientPollFailures(t *testing.T) {
	old := joinPollInterval
	joinPollInterval = 5 * time.Millisecond
	defer func() { joinPollInterval = old }()
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch n := polls.Add(1); {
		case n <= 2:
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"status":"pending"}`))
		case n <= 5:
			http.Error(w, "upstream restarting", http.StatusBadGateway)
		case n <= 6:
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"status":"pending"}`))
		default:
			_, _ = w.Write([]byte(`{"status":"approved","controllerUrl":"http://c","bootstrapToken":"t"}`))
		}
	}))
	defer srv.Close()
	var warn bytes.Buffer
	start := &joinStart{ID: "id", Secret: "s", deadline: time.Now().Add(10 * time.Second)}
	res, err := waitForJoin(context.Background(), srv.URL, start, &warn)
	if err != nil {
		t.Fatalf("waitForJoin: %v", err)
	}
	if res.BootstrapToken != "t" {
		t.Fatalf("result = %+v", res)
	}
	if !strings.Contains(warn.String(), "still waiting") || strings.Count(warn.String(), "Lost touch") != 1 {
		t.Fatalf("warnings = %q, want one lost-touch notice and a recovery", warn.String())
	}
}

func TestWaitForJoinSaysWhenTheRequestIsGone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "join request not found", http.StatusNotFound)
	}))
	defer srv.Close()
	start := &joinStart{ID: "id", Secret: "s", deadline: time.Now().Add(time.Minute)}
	_, err := waitForJoin(context.Background(), srv.URL, start, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "restarted") {
		t.Fatalf("err = %v, want it to say the control plane forgot the request", err)
	}
}

func TestWaitForJoinStopsWhenTheOperatorDenies(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"status":"denied"}`))
	}))
	defer srv.Close()
	start := &joinStart{ID: "id", Secret: "s", deadline: time.Now().Add(time.Minute)}
	_, err := waitForJoin(context.Background(), srv.URL, start, &bytes.Buffer{})
	if err == nil || err.Error() != "the operator denied this join on the control plane" {
		t.Fatalf("err = %v, want the denied message", err)
	}
}
