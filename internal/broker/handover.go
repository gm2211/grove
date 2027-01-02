package broker

import (
	"encoding/json"
	"errors"
	"fmt"
)

// MaxHandover bounds what Seal returns: a pipe has to hold all of it with nobody reading yet
// (64 KiB on Linux and macOS), since the process that wrote it is then replaced.
const MaxHandover = 48 << 10

const handoverVersion = 1

var (
	// ErrSealed: grove serve is about to be replaced by a newer one; the job goes to that one.
	ErrSealed = errors.New("broker: grove is restarting onto a newer version; try again in a moment")
	// ErrHandoverSize: the entries don't fit in MaxHandover.
	ErrHandoverSize = errors.New("broker: too many entries to hand to the next grove at once")
	errHandover     = errors.New("broker: the previous grove's entries are unreadable")
)

type handover struct {
	Version int     `json:"version"`
	Entries []Entry `json:"entries"`
}

func (r *Registry) handoverLocked() ([]byte, error) {
	h := handover{Version: handoverVersion}
	for _, es := range r.byJob {
		h.Entries = append(h.Entries, es...)
	}
	data, err := json.Marshal(h)
	if err != nil {
		return nil, errHandover
	}
	if len(data) > MaxHandover {
		clear(data)
		return nil, ErrHandoverSize
	}
	return data, nil
}

// HandoverFits says whether Seal would succeed now.
func (r *Registry) HandoverFits() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	data, err := r.handoverLocked()
	clear(data)
	return err == nil
}

// Seal returns every entry, for the grove about to replace this process, and refuses new ones
// from then on: an entry put after the copy was taken would be lost with this process. The result
// holds real tokens. It goes only into that process's memory (never a file, a log, an argument or
// the environment), and the caller clears it. After an error nothing is sealed.
func (r *Registry) Seal() ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	data, err := r.handoverLocked()
	if err != nil {
		return nil, err
	}
	r.sealed = true
	return data, nil
}

// Unseal takes entries again: the replacement didn't happen.
func (r *Registry) Unseal() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sealed = false
}

// Restore puts the entries another process sealed, all of them or none, and returns how many jobs
// they belong to. Its errors never quote data.
func (r *Registry) Restore(data []byte) (int, error) {
	var h handover
	if len(data) > MaxHandover || json.Unmarshal(data, &h) != nil || h.Version != handoverVersion {
		return 0, errHandover
	}
	byJob := map[string][]Entry{}
	for _, e := range h.Entries {
		if err := validEntry(e); err != nil || e.Job == "" {
			return 0, errHandover
		}
		byJob[e.Job] = append(byJob[e.Job], e)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.byJob) > 0 {
		return 0, fmt.Errorf("broker: entries can be restored only into an empty registry")
	}
	if len(h.Entries) > r.max {
		return 0, ErrTooMany
	}
	r.byJob = byJob
	return len(byJob), nil
}
