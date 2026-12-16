package sandbox

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/conformance"
	"github.com/gm2211/grove/internal/orchard"
)

// uidAuthority changes the binding after the runner's last GetVM. An
// unconditioned call would act on the replacement; record it as a failure.
type uidAuthority struct {
	*fakeOrchard
	current, received string
	calls             int
}

func (a *uidAuthority) act(uid string) error {
	a.received = uid
	a.calls++
	if uid == "" || uid != a.current {
		return errors.New("VM precondition failed")
	}
	return nil
}

func (a *uidAuthority) Exec(_ context.Context, _ string, _ []string, opts orchard.ExecOptions) (orchard.ExecSession, error) {
	if err := a.act(opts.ExpectedUID); err != nil {
		return nil, err
	}
	return done("", 0), nil
}

func (a *uidAuthority) DeleteVM(_ context.Context, _, uid string) error { return a.act(uid) }

func runUIDActions(t *testing.T) ([]string, []string) {
	t.Helper()
	var queries, results []string
	uids := []string{"", "vm-a", "vm-b", "vm-A", "vm-a-1"}
	for _, expected := range uids {
		for _, current := range uids {
			for _, op := range []string{"exec", "delete"} {
				vm := sealedVM("linux-mac1-0")
				vm.UID = expected
				a := &uidAuthority{fakeOrchard: &fakeOrchard{vms: []orchard.VM{vm}}, current: current}
				j := &job{r: &Runner{Orchard: a, Stderr: io.Discard}, vm: vm.Name, uid: expected}
				var err error
				if op == "exec" {
					_, err = j.exec(t.Context(), time.Second, "true", nil, nil, nil)
				} else {
					err = j.deleteOnce(t.Context())
				}
				if expected == "" && a.calls != 0 || expected != "" && (a.calls != 1 || a.received != expected) {
					t.Fatalf("%s failed to bind %q at authority: calls=%d, received=%q", op, expected, a.calls, a.received)
				}
				if (err == nil) != (expected != "" && expected == current) {
					t.Fatalf("%s expected=%q current=%q: %v", op, expected, current, err)
				}
				result := "refused"
				if err == nil {
					result = "ok"
				}
				queries = append(queries, strings.Join([]string{"uid-action", expected, current, op}, "\t"))
				results = append(results, result)
			}
		}
	}
	return queries, results
}

func TestUIDReplacementBetweenCheckAndAction(t *testing.T) { runUIDActions(t) }

func TestSpec_UIDAction(t *testing.T) {
	oracle := conformance.LeanBinary(t)
	queries, results := runUIDActions(t)
	oracle.Compare(t, queries, results)
}
