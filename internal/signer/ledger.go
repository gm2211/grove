package signer

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"
)

// The states of an upload.
const (
	Started  = "started" // also what a run cut short by a restart leaves
	Uploaded = "uploaded"
	Failed   = "failed"
)

// Upload is one commit of an app, and how far its upload got.
type Upload struct {
	App      string    `json:"app"`
	BundleID string    `json:"bundleId"`
	Version  string    `json:"version"`
	Build    string    `json:"build"`
	Commit   string    `json:"commit"`
	Job      string    `json:"job"`
	State    string    `json:"state"`
	Error    string    `json:"error,omitempty"`
	At       time.Time `json:"at"`
}

// maxUploads bounds the ledger. What falls off is still caught by App Store Connect's own list.
const maxUploads = 500

// Ledger remembers uploads, one per app and commit, oldest first.
type Ledger struct {
	path string
	mu   sync.Mutex
	all  []Upload
}

// OpenLedger reads the ledger at path; a missing file is an empty one. An unreadable one is an
// error, never an empty one: it is what stops a second upload.
func OpenLedger(path string) (*Ledger, error) {
	l := &Ledger{path: path}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &l.all); err != nil {
		return nil, fmt.Errorf("signer: %s: %w", path, err)
	}
	return l, nil
}

// Find returns the upload of commit of app.
func (l *Ledger) Find(app, commit string) (Upload, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, u := range l.all {
		if u.App == app && u.Commit == commit {
			return u, true
		}
	}
	return Upload{}, false
}

// All returns every upload, newest first.
func (l *Ledger) All() []Upload {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := slices.Clone(l.all)
	slices.Reverse(out)
	return out
}

// Put records u in place of any earlier entry of its app and commit.
func (l *Ledger) Put(u Upload) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	next := slices.DeleteFunc(slices.Clone(l.all), func(o Upload) bool { return o.App == u.App && o.Commit == u.Commit })
	next = append(next, u)
	if len(next) > maxUploads {
		next = next[len(next)-maxUploads:]
	}
	b, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFile(l.path, b); err != nil {
		return err
	}
	l.all = next
	return nil
}
