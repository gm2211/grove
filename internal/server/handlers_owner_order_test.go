package server

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/ownerkey"
)

// The control plane passes an order to the workers it names and to no one else, and only an operator
// can hand it one. Whether it is the owner's is for the worker to check.
func TestOwnerOrder_ReachesOnlyTheWorkersItNames(t *testing.T) {
	access, err := NewAccessStore(filepath.Join(t.TempDir(), "devices.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv := newTestServer(&fakeOrchard{}, nil, &fakeDispatch{jobs: map[string]*dispatch.Job{}}, Options{Token: "operator", AccessStore: access})
	mac1, _, _ := access.IssueJoinedBound("mac-1", []string{ScopeBroker}, Binding{IP: "127.0.0.1"})
	mac2, _, _ := access.IssueJoinedBound("mac-2", []string{ScopeBroker}, Binding{IP: "127.0.0.1"})
	body := func(o ownerkey.Order) string {
		b, _ := json.Marshal(o)
		out, _ := json.Marshal(ownerkey.Signed{Order: string(b), Signature: "sig"})
		return string(out)
	}
	order, err := ownerkey.NewGoBack("0.1.50", []string{"mac-1"}, time.Now(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	post := func(worker, body, token string) int {
		return peerRequest(srv, http.MethodPost, "/api/v1/workers/"+worker+"/owner-order", body, "127.0.0.1:1", token).Code
	}
	if code := post("mac-1", body(order), mac1); code != http.StatusForbidden {
		t.Errorf("a worker handed in an order: %d", code)
	}
	if code := post("mac-2", body(order), "operator"); code != http.StatusBadRequest {
		t.Errorf("a worker the order doesn't name: %d", code)
	}
	late := order
	late.Expires = time.Now().Add(-time.Minute)
	if code := post("mac-1", body(late), "operator"); code != http.StatusBadRequest {
		t.Errorf("an expired order: %d", code)
	}
	if code := post("mac-1", body(order), "operator"); code != http.StatusAccepted {
		t.Fatalf("a good order: %d", code)
	}
	if _, got := brokerSync(srv, mac1, GroveReport{Version: "0.1.110"}); got.OwnerOrder == nil || got.OwnerOrder.Signature != "sig" || got.GroveRollout != GroveHold {
		t.Errorf("mac-1 got %+v", got)
	}
	if _, got := brokerSync(srv, mac2, GroveReport{Version: "0.1.110"}); got.OwnerOrder != nil {
		t.Errorf("mac-2 got an order that names mac-1")
	}
	if _, ok := srv.ownerOrders.get("mac-1", time.Now().Add(2*time.Hour)); ok {
		t.Error("an expired order is still passed on")
	}
}
