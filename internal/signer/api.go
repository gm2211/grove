package signer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// Status is what the signer says about itself. It never holds the key or a token.
type Status struct {
	Version string   `json:"version"`
	HasKey  bool     `json:"hasKey"`
	Apps    []App    `json:"apps"`
	Uploads []Upload `json:"uploads"`
}

// shipTimeout bounds one upload. It runs on when the caller hangs up: stopping half way would
// leave a build Apple may or may not have.
const shipTimeout = time.Hour

// Handler serves the signer's socket, whose peers the listener has already checked. The key goes
// in and there is no way to ask for it back.
func (s *Signer) Handler(version string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		_, err := os.Stat(s.Vault.File)
		reply(w, Status{Version: version, HasKey: err == nil, Apps: s.Apps.Apps, Uploads: s.Ledger.All()}, nil)
	})
	mux.HandleFunc("PUT /key", func(w http.ResponseWriter, r *http.Request) {
		var k Key
		if !decode(w, r, &k) {
			return
		}
		reply(w, struct{}{}, s.SetKey(r.Context(), k))
	})
	mux.HandleFunc("POST /uploads", func(w http.ResponseWriter, r *http.Request) {
		var req Request
		if !decode(w, r, &req) {
			return
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), shipTimeout)
		defer cancel()
		up, err := s.Ship(ctx, req)
		if s.Log != nil {
			if err != nil {
				s.Log.Warn("upload refused or failed", "app", req.App, "job", req.Job, "err", err)
			} else {
				s.Log.Info("uploaded", "app", up.App, "version", up.Version, "build", up.Build, "commit", up.Commit, "job", req.Job)
			}
		}
		reply(w, up, err)
	})
	return mux
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		http.Error(w, "signer: the request is not valid", http.StatusBadRequest) // never its text
		return false
	}
	return true
}

func reply(w http.ResponseWriter, v any, err error) {
	if err != nil {
		code := http.StatusUnprocessableEntity
		if errors.Is(err, ErrBusy) {
			code = http.StatusConflict
		}
		http.Error(w, redact(err.Error()), code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// Client talks to the signer over its socket.
type Client struct{ Socket string }

// Status asks the signer about itself.
func (c Client) Status(ctx context.Context) (Status, error) {
	var st Status
	err := c.do(ctx, http.MethodGet, "/status", nil, &st)
	return st, err
}

// SetKey hands the signer its key.
func (c Client) SetKey(ctx context.Context, k Key) error {
	return c.do(ctx, http.MethodPut, "/key", k, nil)
}

// Ship asks for an upload and waits for it to end.
func (c Client) Ship(ctx context.Context, req Request) (Upload, error) {
	var up Upload
	err := c.do(ctx, http.MethodPost, "/uploads", req, &up)
	return up, err
}

func (c Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://signer"+path, body)
	if err != nil {
		return err
	}
	t := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", c.Socket)
	}}
	defer t.CloseIdleConnections()
	resp, err := (&http.Client{Transport: t}).Do(req)
	if err != nil {
		return fmt.Errorf("reach the signer on %s: %w", c.Socket, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return errors.New(strings.TrimSpace(string(b)))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}
