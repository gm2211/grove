package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/orchard"
)

// A worker's broker says whether its login keychain is unlocked for its VMs. Only the three known
// words are heard; a locked one is a needs-unlock problem on /fleet before any VM fails on it, and
// the unlock status says what the worker last reported.
func TestBrokerSyncReportsTheKeychain(t *testing.T) {
	for _, bad := range []string{"", "Locked", "unlocked; rm -rf", "open"} {
		h := http.Header{}
		h.Set(GroveVersionHeader, "0.1.110")
		h.Set(GroveKeychainHeader, bad)
		if rep, _ := ParseGroveReport(h); rep.Keychain != "" {
			t.Fatalf("%q was heard as %q", bad, rep.Keychain)
		}
	}

	access, err := NewAccessStore(filepath.Join(t.TempDir(), "devices.json"))
	if err != nil {
		t.Fatal(err)
	}
	oc := &fakeOrchard{workers: []orchard.Worker{{Name: "mac-1"}}}
	srv := newTestServer(oc, nil, &fakeDispatch{jobs: map[string]*dispatch.Job{}}, Options{Token: "operator", AccessStore: access})
	mac1, _, _ := access.IssueJoinedBound("mac-1", []string{ScopeBroker}, Binding{IP: "127.0.0.1"})

	brokerSync(srv, mac1, GroveReport{Version: "0.1.110", Account: "argos", Keychain: fleet.KeychainLocked})
	_, fr := fleetWorker(t, srv, "mac-1")
	if len(fr.Problems) != 1 || fr.Problems[0].Kind != fleet.ProblemNeedsUnlock || fr.Problems[0].VM != "" ||
		fr.Problems[0].Account != "argos" || !strings.Contains(fr.Problems[0].Detail, "the account argos on mac-1 is locked") {
		t.Fatalf("a locked keychain is not a problem: %+v", fr.Problems)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/workers/mac-1/unlock-keychain", nil)
	req.Header.Set("Authorization", "Bearer operator")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	var st KeychainUnlockStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil || st.Keychain != fleet.KeychainLocked || st.KeychainAt == nil {
		t.Fatalf("status = %s (%v)", rec.Body.String(), err)
	}

	brokerSync(srv, mac1, GroveReport{Version: "0.1.110", Keychain: fleet.KeychainUnlockFailed})
	if _, fr := fleetWorker(t, srv, "mac-1"); len(fr.Problems) != 1 || !strings.Contains(fr.Problems[0].Detail, "did not unlock") {
		t.Fatalf("a failed unlock is not said: %+v", fr.Problems)
	}
	brokerSync(srv, mac1, GroveReport{Version: "0.1.110", Keychain: fleet.KeychainUnlocked})
	if _, fr := fleetWorker(t, srv, "mac-1"); len(fr.Problems) != 0 {
		t.Fatalf("still a problem once unlocked: %+v", fr.Problems)
	}
}
