package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/server"
	"github.com/gm2211/grove/internal/tui"
)

func TestReadUnlockPassword_StdinIsOneLineKeptExactly(t *testing.T) {
	got, err := readUnlockPassword(strings.NewReader(" pass word \nsecond\n"), &bytes.Buffer{}, "studio", true)
	if err != nil || got != " pass word " {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestWaitForUnlock_StopsOnceTheBrokerReportsAfterTheSend(t *testing.T) {
	sent := time.Now()
	before, after := sent.Add(-time.Hour), sent.Add(time.Second)
	answers := []server.KeychainUnlockStatus{
		{Pending: true, Keychain: "locked", KeychainAt: &before},
		{Keychain: "locked", KeychainAt: &before},
		{Keychain: "unlocked", KeychainAt: &after},
	}
	calls := 0
	st, err := waitForUnlock(context.Background(), func(context.Context) (*server.KeychainUnlockStatus, error) {
		a := answers[min(calls, len(answers)-1)]
		calls++
		return &a, nil
	}, sent, time.Minute, time.Millisecond)
	if err != nil || calls != 3 || st.Keychain != "unlocked" {
		t.Fatalf("calls %d, status %+v, err %v", calls, st, err)
	}
	var out bytes.Buffer
	if err := reportUnlock(tui.For(&out), "studio", st); err != nil || !strings.Contains(out.String(), "Unlocked.") {
		t.Fatalf("%q %v", out.String(), err)
	}
}

func TestReportUnlock_AWrongPasswordFails(t *testing.T) {
	at := time.Now()
	err := reportUnlock(tui.For(&bytes.Buffer{}), "studio", &server.KeychainUnlockStatus{Keychain: "unlock-failed", KeychainAt: &at})
	if err == nil || !strings.Contains(err.Error(), "could not unlock") {
		t.Fatalf("err %v", err)
	}
}
