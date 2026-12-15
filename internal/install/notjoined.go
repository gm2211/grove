package install

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/nomadprobe"
	"github.com/gm2211/grove/internal/secfile"
	"github.com/gm2211/grove/internal/sshprobe"
)

// notJoinedName is the non-secret file the worker's broker writes after every successful sync:
// this Mac's own VMs the control plane saw run for fleet.NotJoinedAfter with no ready Nomad node
// (names, times and Nomad's error text, never a credential). `grove doctor` reads it, because a
// worker's credential can't read /fleet.
const notJoinedName = "not-joined.json"

// notJoinedStale is how old the control plane's last report may be before doctor says so.
const notJoinedStale = 10 * time.Minute

// NotJoinedPath is where the broker writes its report, beside the registry-source marker.
func NotJoinedPath(opts Options) string {
	return filepath.Join(opts.ConfigDir(), notJoinedName)
}

// NotJoinedReport is not-joined.json.
type NotJoinedReport struct {
	At       time.Time       `json:"at"`
	Problems []fleet.Problem `json:"problems"`
	// VMs is every VM of this Mac with whether it is a ready Nomad node, and Rejoin the control
	// plane's answer to this Mac's request to rebuild its not-joined VMs (only on the poll that
	// carried the answer). Both are absent from a report an older control plane produced.
	VMs    []fleet.WorkerVM    `json:"vms,omitempty"`
	Rejoin *fleet.RejoinAnswer `json:"rejoin,omitempty"`
	// Probe is the control plane's last answer to this Mac's request for a test job on each of
	// its VMs (progress, then the result per VM).
	Probe *nomadprobe.Result `json:"probe,omitempty"`
	// SSH is the control plane's last answer to this Mac's request to prove it can `tailscale ssh`
	// here (progress, then the verdict). It never holds a link.
	SSH *sshprobe.Result `json:"ssh,omitempty"`
}

// WriteNotJoinedReport writes the report to path atomically (temp file, rename; mode 0644). An
// empty problems list is written too, so a recovered Mac's earlier report is cleared.
func WriteNotJoinedReport(path string, problems []fleet.Problem, vms []fleet.WorkerVM, rejoin *fleet.RejoinAnswer, probe *nomadprobe.Result, ssh *sshprobe.Result, now time.Time) error {
	if problems == nil {
		problems = []fleet.Problem{}
	}
	data, err := json.Marshal(NotJoinedReport{At: now.UTC(), Problems: problems, VMs: vms, Rejoin: rejoin, Probe: probe, SSH: ssh})
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, notJoinedName+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// checkWorkerVMsJoined says whether this Mac's own VMs have joined Nomad, from the report the
// control plane last handed its broker (path).
func checkWorkerVMsJoined(path string, now time.Time) CheckResult {
	const name = "vms-joined"
	data, err := os.ReadFile(path)
	if err != nil {
		return CheckResult{Name: name, OK: true, Detail: "skipped: no report from the control plane yet"}
	}
	var rep NotJoinedReport
	if err := json.Unmarshal(data, &rep); err != nil || rep.At.IsZero() {
		return CheckResult{Name: name, OK: true, Warn: true, Detail: "skipped: the control plane's report is unreadable"}
	}
	if age := now.Sub(rep.At); age > notJoinedStale {
		return CheckResult{Name: name, OK: true, Warn: true,
			Detail: fmt.Sprintf("the control plane's last report is %s old", age.Round(time.Minute))}
	}
	stuck := fleet.NotJoinedByWorker(rep.Problems, nil)
	if len(stuck) == 0 {
		return CheckResult{Name: name, OK: true, Detail: "this Mac's VMs have joined Nomad"}
	}
	var lines []string
	for _, w := range stuck {
		lines = append(lines, w.Describe(now))
	}
	return CheckResult{Name: name, OK: false, Detail: strings.Join(lines, "; "),
		Remediation: "run `grove doctor --fix` on this Mac (it repairs the broker's Nomad relay, then has the control plane rebuild the VMs that still never join); " +
			"if that doesn't clear it, share this line with whoever runs the control plane"}
}

// workerRequestName is the file `grove doctor --fix` writes to ask the control plane for
// something about this worker; only the broker reads it and sends it as the Grove-Worker-Request
// header on its next sync. It lives with the credentials: 0600, in a 0700 directory.
const workerRequestName = "worker-request.json"

// WorkerRequestPath is where the request file is.
func WorkerRequestPath(opts Options) string { return credentialPath(opts, workerRequestName) }

// WorkerRequestMax caps the request file.
const WorkerRequestMax = 4096

// WorkerRequest is worker-request.json. ID is 32 lowercase hex. Rejoin asks the control plane to
// rebuild this Mac's VMs that never joined Nomad. Probe asks it to run a test job on each of this
// Mac's VMs. SSH asks it to try `tailscale ssh` to this Mac (an additive field: an older broker
// ignoring it is why the request file is strict only about its own version's fields).
type WorkerRequest struct {
	ID     string `json:"id"`
	Rejoin bool   `json:"rejoin,omitempty"`
	Probe  bool   `json:"probe,omitempty"`
	SSH    bool   `json:"ssh,omitempty"`
}

var workerRequestID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Valid reports whether the request is one the broker may send.
func (w WorkerRequest) Valid() bool {
	return workerRequestID.MatchString(w.ID) && (w.Rejoin || w.Probe || w.SSH)
}

// HeaderValue is the Grove-Worker-Request header value for w, "" when it asks for nothing.
func (w WorkerRequest) HeaderValue() string {
	if !w.Valid() {
		return ""
	}
	var parts []string
	if w.Rejoin {
		parts = append(parts, "rejoin="+w.ID)
	}
	if w.Probe {
		parts = append(parts, "probe="+w.ID)
	}
	if w.SSH {
		parts = append(parts, "ssh="+w.ID)
	}
	return strings.Join(parts, ",")
}

// NewWorkerRequestID is a fresh random request id.
func NewWorkerRequestID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// WriteWorkerRequest writes the request atomically (0600; symlinks and foreign files refused).
func WriteWorkerRequest(path string, req WorkerRequest) error {
	data, err := json.Marshal(req)
	if err != nil {
		return err
	}
	return secfile.WriteCredential(path, string(data))
}

// ReadWorkerRequest reads the request file. A missing file is os.ErrNotExist; a symlink, a file
// another user owns, one over WorkerRequestMax or one that isn't strict JSON is an error.
func ReadWorkerRequest(path string) (WorkerRequest, error) {
	var req WorkerRequest
	if info, err := os.Lstat(path); err == nil && info.Size() > WorkerRequestMax {
		return req, fmt.Errorf("%s is too large", path)
	}
	data, err := secfile.ReadFile(path)
	if err != nil {
		return req, err
	}
	if len(data) > WorkerRequestMax {
		return req, fmt.Errorf("%s is too large", path)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return WorkerRequest{}, fmt.Errorf("%s: %w", path, err)
	}
	return req, nil
}

// RemoveWorkerRequest deletes the request file; a missing one is not an error.
func RemoveWorkerRequest(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
