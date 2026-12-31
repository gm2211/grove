package cli

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/broker"
)

const (
	handoverStage = "GROVE_TEST_HANDOVER_STAGE"
	handoverToken = "tok-only-in-memory"
)

func handoverRegistry(t *testing.T) *broker.Registry {
	t.Helper()
	ph, err := broker.NewPlaceholder()
	if err != nil {
		t.Fatal(err)
	}
	reg := broker.NewRegistry(0)
	if err := reg.Put("job1", []broker.Entry{{Placeholder: ph, Job: "job1", Kind: broker.KindGitHub, Token: handoverToken, CloneRepo: "o/r"}}); err != nil {
		t.Fatal(err)
	}
	return reg
}

// The real thing: a process hands its entries to the one it execs, which finds the token in its
// registry and nowhere in its arguments, its environment or what a child of it inherits.
func TestServeHandover_TheNextProcessHasTheTokens(t *testing.T) {
	switch os.Getenv(handoverStage) {
	case "":
		cmd := exec.Command(os.Args[0], "-test.run=^TestServeHandover_TheNextProcessHasTheTokens$", "-test.v")
		cmd.Env = append(os.Environ(), handoverStage+"=old")
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "TOOK-OVER") {
			t.Fatalf("handover: %v\n%s", err, out)
		}
		if strings.Contains(string(out), handoverToken) {
			t.Fatal("the token was printed or logged")
		}
	case "old":
		os.Setenv(handoverStage, "new")
		reg := handoverRegistry(t)
		// Nearly as much as a handover may be, so a pipe too small on some system shows here.
		more := reg.Job("job1")
		more[0].Job, more[0].Token = "job2", strings.Repeat("x", broker.MaxHandover-1024)
		if err := reg.Put("job2", more); err != nil {
			t.Fatal(err)
		}
		t.Fatalf("still here: %v", handOver(reg, func() {}, execSelf))
	case "new":
		fd := os.Getenv(handoverEnv)
		for _, s := range append(os.Environ(), os.Args...) {
			if strings.Contains(s, handoverToken) {
				t.Fatal("the token is in the environment or the arguments")
			}
		}
		reg := broker.NewRegistry(0)
		if err := takeOver(reg); err != nil {
			t.Fatal(err)
		}
		if got := reg.Job("job1"); len(got) != 1 || got[0].Token != handoverToken || got[0].CloneRepo != "o/r" {
			t.Fatal("the entry did not arrive as it was")
		}
		if len(reg.Job("job2")) != 1 {
			t.Fatal("the second job's entry did not arrive")
		}
		if _, ok := os.LookupEnv(handoverEnv); ok {
			t.Fatal("the pipe's variable is still set")
		}
		if err := exec.Command("/bin/sh", "-c", "[ ! -p /dev/fd/"+fd+" ]").Run(); err != nil {
			t.Fatal("a child inherited the pipe")
		}
		os.Stdout.WriteString("TOOK-OVER\n")
	}
}

func TestServeHandover_AFailureBeforeStoppingChangesNothing(t *testing.T) {
	reg := broker.NewRegistry(0)
	ph, _ := broker.NewPlaceholder()
	big := []broker.Entry{{Placeholder: ph, Job: "j", Kind: broker.KindGitHub, Token: strings.Repeat("x", broker.MaxHandover)}}
	if err := reg.Put("j", big); err != nil {
		t.Fatal(err)
	}
	err := handOver(reg, func() { t.Error("stopped answering") }, func([]string) error { t.Error("replaced"); return nil })
	if !errors.Is(err, broker.ErrHandoverSize) || errors.Is(err, errHandoverStopped) {
		t.Fatalf("err = %v", err)
	}
	if err := reg.Put("j", nil); err != nil {
		t.Fatalf("the registry stayed sealed: %v", err)
	}
}

func TestServeHandover_StopsAnsweringBeforeItIsReplaced(t *testing.T) {
	reg := handoverRegistry(t)
	stopped := false
	boom := errors.New("boom")
	err := handOver(reg, func() {
		stopped = true
		if err := reg.Put("late", reg.Job("job1")); err == nil {
			t.Error("took an entry after the copy was made")
		}
	}, func([]string) error {
		if !stopped {
			t.Error("replaced while still answering")
		}
		return boom
	})
	if !errors.Is(err, errHandoverStopped) || !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
}

func TestTakeOver_IgnoresWhatIsNoHandover(t *testing.T) {
	reg := broker.NewRegistry(0)
	if err := takeOver(reg); err != nil {
		t.Fatalf("with no handover: %v", err)
	}
	for _, v := range []string{"0", "x", "99999"} {
		t.Setenv(handoverEnv, v)
		if err := takeOver(reg); err == nil {
			t.Errorf("%s=%s was taken", handoverEnv, v)
		}
		if _, ok := os.LookupEnv(handoverEnv); ok {
			t.Errorf("%s=%s is still set", handoverEnv, v)
		}
	}
}

func TestServeGate_WaitsForIdleThenGoesAheadOnlyWhenSafe(t *testing.T) {
	ctx, now := context.Background(), time.Unix(0, 0)
	idle, safe := false, false
	is := func(b *bool) func(context.Context) bool { return func(context.Context) bool { return *b } }
	g := &serveGate{idle: is(&idle), safe: is(&safe), atMost: time.Hour, now: func() time.Time { return now }}
	safe = true
	if g.ready(ctx) {
		t.Fatal("went ahead at once with jobs around")
	}
	now = now.Add(time.Hour)
	safe = false
	if g.ready(ctx) {
		t.Fatal("went ahead though a job would lose something")
	}
	safe = true
	if !g.ready(ctx) {
		t.Fatal("still waiting after the whole wait")
	}
	idle = true
	if !g.ready(ctx) {
		t.Fatal("not ready while idle")
	}
	idle = false
	if g.ready(ctx) {
		t.Fatal("an idle moment did not start the wait again")
	}
}

func TestRestartServe_HandsOverOnlyWhenSafeAndTriesAgain(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	never := func(context.Context) bool { return false }
	safe, handed, slept := false, 0, 0
	restartServe(ctx, never, func(context.Context) bool { return safe }, func() error {
		handed++
		if handed == 2 {
			cancel()
		}
		return errors.New("not now")
	}, func(time.Duration) { slept++; safe = true })
	if handed != 2 || slept != 3 {
		t.Fatalf("handed over %d times, slept %d", handed, slept)
	}
}

func TestStopServers_CutsOffAFollowerOnlyAfterTheOthers(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for serveStopWait")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	inside := make(chan struct{})
	s := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(inside)
		time.Sleep(200 * time.Millisecond) // a submit being answered
		w.WriteHeader(http.StatusCreated)
	})}
	go func() { _ = s.Serve(l) }()
	code := make(chan int, 1)
	go func() {
		resp, err := http.Get("http://" + l.Addr().String())
		if err != nil {
			code <- 0
			return
		}
		resp.Body.Close()
		code <- resp.StatusCode
	}()
	<-inside
	stopServers(s, nil)
	if got := <-code; got != http.StatusCreated {
		t.Fatalf("the request being answered got %d", got)
	}
	if _, err := net.Dial("tcp", l.Addr().String()); err == nil {
		t.Fatal("still taking connections")
	}
}
