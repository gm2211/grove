package server

import (
	"encoding/json"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/gm2211/grove/internal/ownerkey"
)

// ownerOrders holds the orders the fleet owner signed (internal/ownerkey) until each worker collects
// them or they expire. The control plane only passes them on: it can't make or change one, and the
// worker checks the signature itself. In memory: the owner sends an order again if it was lost.
type ownerOrders struct {
	mu       sync.Mutex
	byWorker map[string]ownerOrder
}

type ownerOrder struct {
	signed  ownerkey.Signed
	version string
	expires time.Time
}

func (o *ownerOrders) put(worker string, order ownerOrder) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.byWorker == nil {
		o.byWorker = map[string]ownerOrder{}
	}
	o.byWorker[worker] = order
}

// get is worker's live order, if any.
func (o *ownerOrders) get(worker string, now time.Time) (ownerOrder, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	order, ok := o.byWorker[worker]
	if ok && now.After(order.expires) {
		delete(o.byWorker, worker)
		return ownerOrder{}, false
	}
	return order, ok
}

// WorkerOrderResponse is what POST /workers/{name}/owner-order answers.
type WorkerOrderResponse struct {
	Worker  string    `json:"worker"`
	Version string    `json:"version"`
	Expires time.Time `json:"expires"`
}

// handleOwnerOrder takes a signed order for one of the workers it names.
func (s *Server) handleOwnerOrder(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !validWorkerName(name) {
		http.Error(w, "invalid worker name", http.StatusBadRequest)
		return
	}
	var signed ownerkey.Signed
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2*ownerkey.MaxSize)).Decode(&signed); err != nil {
		http.Error(w, "not a signed order", http.StatusBadRequest)
		return
	}
	order, err := ownerkey.Read(signed)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	now := time.Now()
	if !slices.Contains(order.Workers, name) || now.After(order.Expires) || order.Expires.After(now.Add(ownerkey.MaxLife+time.Hour)) {
		http.Error(w, "the order does not name this worker, or is not valid now", http.StatusBadRequest)
		return
	}
	if s.workerBrokerUnbound(name) {
		http.Error(w, "this worker's broker credential was issued before credentials were bound to their machine; run `grove setup` on that Mac once", http.StatusConflict)
		return
	}
	s.ownerOrders.put(name, ownerOrder{signed: signed, version: order.Version, expires: order.Expires})
	s.log.Info("owner's order taken for a worker, which checks it itself", "worker", name, "version", order.Version, "by", principalFromContext(r.Context()).Name)
	s.writeJSON(w, http.StatusAccepted, WorkerOrderResponse{Worker: name, Version: order.Version, Expires: order.Expires})
}
