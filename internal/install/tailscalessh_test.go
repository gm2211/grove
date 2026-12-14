package install

import (
	"errors"
	"strings"
	"testing"
)

func TestTailscaleSSHResult(t *testing.T) {
	never := func() (string, error) { t.Fatal("the app build's settings were read"); return "", nil }
	for _, tc := range []struct {
		name, bin, prefs string
		err              error
		warn             bool
		want             string
	}{
		{"app build", tailscaleStandaloneBinary, "", nil, true, "brew install tailscale"},
		{"homebrew off", "/opt/homebrew/bin/tailscale", `{"RunSSH": false}`, nil, true, tailscaleSSHFix},
		{"homebrew on", "/opt/homebrew/bin/tailscale", `{"RunSSH": true, "WantRunning": true}`, nil, false, "on:"},
		{"unreadable", "/opt/homebrew/bin/tailscale", "", errors.New("boom"), true, tailscaleSSHFix},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefs := func() (string, error) { return tc.prefs, tc.err }
			if tc.bin == tailscaleStandaloneBinary {
				prefs = never
			}
			res := tailscaleSSHResult(tc.bin, prefs)
			if !res.OK {
				t.Fatalf("the check must never fail the doctor: %+v", res)
			}
			if res.Warn != tc.warn || !strings.Contains(res.Detail, tc.want) {
				t.Fatalf("got %+v, want warn=%v and %q in the detail", res, tc.warn, tc.want)
			}
		})
	}
}
