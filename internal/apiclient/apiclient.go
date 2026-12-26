// Package apiclient is a small HTTP client for grove's /api/v1 API, shared by the CLI and the
// MCP server so both talk to `grove serve` the same way.
package apiclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gm2211/grove/internal/broker"
	"github.com/gm2211/grove/internal/compute"
	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/gitauth"
	"github.com/gm2211/grove/internal/ownerkey"
	"github.com/gm2211/grove/internal/registryauth"
	"github.com/gm2211/grove/internal/secrets"
	"github.com/gm2211/grove/internal/server"
)

// Client talks to a running grove server over HTTP.
type Client struct {
	baseURL string
	token   string
	http    *http.Client
	// streamHTTP is used for /logs requests. It has no overall Timeout: net/http.Client.Timeout
	// bounds the *entire* round trip including reading the response body, which is wrong for a
	// potentially long-lived log stream (--follow keeps the connection open for as long as the job
	// runs, and the server itself may now hold the connection open for up to ~10 minutes just
	// waiting for an allocation — see internal/server/handlers_jobs.go's `?wait=`). doJSON's calls
	// stay on the bounded http client; only streaming reads use this one.
	streamHTTP *http.Client
}

// New builds a Client pointed at baseURL (e.g. config.Config.Server.URL), authenticating with
// token (config.Config.Server.Token; empty is fine if the server has no token configured).
func New(baseURL, token string) *Client {
	return &Client{
		baseURL:    strings.TrimRight(baseURL, "/"),
		token:      token,
		http:       &http.Client{Timeout: 30 * time.Second},
		streamHTTP: &http.Client{},
	}
}

func (c *Client) url(path string) string {
	return c.baseURL + "/api/v1" + path
}

func (c *Client) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.url(path), body)
	if err != nil {
		return nil, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	return req, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, reqBody, respBody any) error {
	return c.doJSONHeader(ctx, method, path, nil, reqBody, respBody)
}

func (c *Client) doJSONHeader(ctx context.Context, method, path string, header http.Header, reqBody, respBody any) error {
	var body io.Reader
	if reqBody != nil {
		data, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := c.newRequest(ctx, method, path, body)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("grove api: %s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(data)))
	}
	if respBody == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(respBody)
}

// BrokerEntries returns every live credential-broker entry for the worker this client's
// credential is named after. Only a broker-scoped credential may call it.
func (c *Client) BrokerEntries(ctx context.Context) ([]broker.Entry, error) {
	var out server.BrokerEntriesResponse
	if err := c.doJSON(ctx, http.MethodGet, "/broker/entries", nil, &out); err != nil {
		return nil, err
	}
	return out.Entries, nil
}

// BrokerSync is BrokerEntries plus the rest of the answer: a login password an operator typed
// into the control panel for this worker, handed over once.
func (c *Client) BrokerSync(ctx context.Context) (*server.BrokerEntriesResponse, error) {
	return c.BrokerSyncCA(ctx, time.Time{})
}

// BrokerSyncCA is BrokerSync that also tells the control plane when this broker made the CA it
// serves (server.BrokerCAMadeHeader), so it can rebuild the VMs that booted trusting an older one.
// A zero caMade sends nothing.
func (c *Client) BrokerSyncCA(ctx context.Context, caMade time.Time) (*server.BrokerEntriesResponse, error) {
	return c.BrokerSyncReport(ctx, caMade, nil)
}

// BrokerSyncReport is BrokerSyncCA that also reports this grove's version and self-update state
// (server.GroveReport, as headers); the answer's UpdateGrove says an operator asked it to update.
// A nil report sends none.
func (c *Client) BrokerSyncReport(ctx context.Context, caMade time.Time, report *server.GroveReport) (*server.BrokerEntriesResponse, error) {
	return c.BrokerSyncReports(ctx, caMade, report, nil)
}

// BrokerSyncReports is BrokerSyncReport that also reports this Mac's Tailscale
// (server.TailscaleReport, as headers); the answer's UpdateTailscale says an operator asked it to
// update Tailscale. A nil report sends none.
func (c *Client) BrokerSyncReports(ctx context.Context, caMade time.Time, report *server.GroveReport, tailscale *server.TailscaleReport) (*server.BrokerEntriesResponse, error) {
	return c.BrokerSyncRequest(ctx, caMade, report, tailscale, "")
}

// BrokerSyncRequest is BrokerSyncReports that also sends request, a server.WorkerRequestHeader
// value (such as "rejoin=<id>"), when not empty.
func (c *Client) BrokerSyncRequest(ctx context.Context, caMade time.Time, report *server.GroveReport, tailscale *server.TailscaleReport, request string) (*server.BrokerEntriesResponse, error) {
	var out server.BrokerEntriesResponse
	header := http.Header{}
	if !caMade.IsZero() {
		header.Set(server.BrokerCAMadeHeader, caMade.UTC().Format(time.RFC3339))
	}
	if report != nil {
		report.SetHeaders(header)
	}
	if tailscale != nil {
		tailscale.SetHeaders(header)
	}
	if request != "" {
		header.Set(server.WorkerRequestHeader, request)
	}
	if err := c.doJSONHeader(ctx, http.MethodGet, "/broker/entries", header, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GPUNodePoll is an approved GPU node's broker poll: it reports the node's GPU
// (server.GPUReportHeader) and grove (GroveReport), and with wantIdentity asks for its Nomad
// identity (?nomadNode=1). Nil reports send nothing.
func (c *Client) GPUNodePoll(ctx context.Context, gpus []compute.GPU, report *server.GroveReport, wantIdentity bool) (*server.BrokerEntriesResponse, error) {
	var out server.BrokerEntriesResponse
	header := http.Header{}
	if len(gpus) > 0 {
		server.SetGPUReport(header, gpus)
	}
	if report != nil {
		report.SetHeaders(header)
	}
	path := "/broker/entries"
	if wantIdentity {
		path += "?nomadNode=1"
	}
	if err := c.doJSONHeader(ctx, http.MethodGet, path, header, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// BrokerVMImagePull asks for the registry login covering the VM images of the pools that select
// this worker (GET /broker/entries?vmImagePull=1): nil when nothing is armed or in scope.
func (c *Client) BrokerVMImagePull(ctx context.Context) (*server.VMImagePullLogin, error) {
	var out server.BrokerEntriesResponse
	if err := c.doJSON(ctx, http.MethodGet, "/broker/entries?vmImagePull=1", nil, &out); err != nil {
		return nil, err
	}
	return out.VMImagePull, nil
}

// UpdateWorker asks worker to update grove to the latest verified release once it is idle
// (POST /workers/{name}/update).
func (c *Client) UpdateWorker(ctx context.Context, worker string) (*server.WorkerUpdateResponse, error) {
	var out server.WorkerUpdateResponse
	if err := c.doJSON(ctx, http.MethodPost, "/workers/"+url.PathEscape(worker)+"/update", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SendOwnerOrder hands worker an order the fleet owner signed (POST /workers/{name}/owner-order).
func (c *Client) SendOwnerOrder(ctx context.Context, worker string, order ownerkey.Signed) (*server.WorkerOrderResponse, error) {
	var out server.WorkerOrderResponse
	if err := c.doJSON(ctx, http.MethodPost, "/workers/"+url.PathEscape(worker)+"/owner-order", order, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateFleet asks every worker and the control plane to update grove (POST /fleet/update).
func (c *Client) UpdateFleet(ctx context.Context) (*server.FleetUpdateResponse, error) {
	var out server.FleetUpdateResponse
	if err := c.doJSON(ctx, http.MethodPost, "/fleet/update", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateWorkerTailscale asks worker's Mac to update Tailscale to the latest release once it is idle
// (POST /workers/{name}/tailscale/update). A worker grove can't update answers 409 with a note.
func (c *Client) UpdateWorkerTailscale(ctx context.Context, worker string) (*server.TailscaleUpdateResponse, error) {
	var out server.TailscaleUpdateResponse
	if err := c.doJSON(ctx, http.MethodPost, "/workers/"+url.PathEscape(worker)+"/tailscale/update", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateFleetTailscale asks every worker and the control plane to update Tailscale
// (POST /fleet/tailscale/update).
func (c *Client) UpdateFleetTailscale(ctx context.Context) (*server.FleetTailscaleUpdateResponse, error) {
	var out server.FleetTailscaleUpdateResponse
	if err := c.doJSON(ctx, http.MethodPost, "/fleet/tailscale/update", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Fleet returns the normalised fleet view: {workers, vms, nodes}.
func (c *Client) Fleet(ctx context.Context) (*server.FleetResponse, error) {
	var out server.FleetResponse
	if err := c.doJSON(ctx, http.MethodGet, "/fleet", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// FleetReconcile returns the state of the server's background fleet reconciler loop (see
// internal/cli/serve.go's runFleetReconciler): when it last ran, what it planned, and its last
// error, if any. Used by `grove fleet status` to show "last reconcile: …".
func (c *Client) FleetReconcile(ctx context.Context) (*server.FleetReconcileResponse, error) {
	var out server.FleetReconcileResponse
	if err := c.doJSON(ctx, http.MethodGet, "/fleet/reconcile", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RecycleVM starts a drain-then-delete cycle for the named VM. The server does the actual delete
// asynchronously once the underlying Nomad node is drained (or the deadline passes); this just
// reports whether the drain was accepted.
func (c *Client) RecycleVM(ctx context.Context, name string) (bool, error) {
	var out struct {
		DrainStarted bool `json:"drainStarted"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/vms/"+url.PathEscape(name)+"/recycle", nil, &out); err != nil {
		return false, err
	}
	return out.DrainStarted, nil
}

// PauseWorker cordons a worker (Orchard scheduling pause).
func (c *Client) PauseWorker(ctx context.Context, name string) error {
	return c.doJSON(ctx, http.MethodPost, "/workers/"+url.PathEscape(name)+"/pause", nil, nil)
}

// ResumeWorker un-cordons a worker.
func (c *Client) ResumeWorker(ctx context.Context, name string) error {
	return c.doJSON(ctx, http.MethodPost, "/workers/"+url.PathEscape(name)+"/resume", nil, nil)
}

// SnoozeWorker snoozes a worker (POST /workers/{name}/snooze).
func (c *Client) SnoozeWorker(ctx context.Context, name string, req server.SnoozeRequest) (*server.SnoozeResponse, error) {
	var out server.SnoozeResponse
	if err := c.doJSON(ctx, http.MethodPost, "/workers/"+url.PathEscape(name)+"/snooze", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// WakeWorker ends a worker's snooze (POST /workers/{name}/wake).
func (c *Client) WakeWorker(ctx context.Context, name string) (*server.WakeResponse, error) {
	var out server.WakeResponse
	if err := c.doJSON(ctx, http.MethodPost, "/workers/"+url.PathEscape(name)+"/wake", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// WorkerSnooze reads a worker's snooze state (GET /workers/{name}/snooze).
func (c *Client) WorkerSnooze(ctx context.Context, name string) (*server.SnoozeStatus, error) {
	var out server.SnoozeStatus
	if err := c.doJSON(ctx, http.MethodGet, "/workers/"+url.PathEscape(name)+"/snooze", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// WhoAmI returns the principal the server sees for this client's credential.
func (c *Client) WhoAmI(ctx context.Context) (*server.Principal, error) {
	var out server.Principal
	if err := c.doJSON(ctx, http.MethodGet, "/whoami", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Devices lists enrolled device credentials without exposing token hashes or raw tokens.
func (c *Client) Devices(ctx context.Context) ([]server.DeviceCredential, error) {
	var out []server.DeviceCredential
	if err := c.doJSON(ctx, http.MethodGet, "/access/devices", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// IssueDevice mints a new device credential with the given scopes (operator only) and returns
// its raw token, which the server never discloses again, alongside the device's public identity.
func (c *Client) IssueDevice(ctx context.Context, name string, scopes []string, expiresIn time.Duration) (string, server.Principal, error) {
	req := server.IssueDeviceRequest{Name: name, Scopes: scopes}
	if expiresIn > 0 {
		req.ExpiresIn = expiresIn.String()
	}
	var out server.IssueDeviceResponse
	if err := c.doJSON(ctx, http.MethodPost, "/access/devices", req, &out); err != nil {
		return "", server.Principal{}, err
	}
	return out.Token, out.Device, nil
}

// RevokeDevice disables one enrolled device credential.
func (c *Client) RevokeDevice(ctx context.Context, id string) error {
	return c.doJSON(ctx, http.MethodDelete, "/access/devices/"+url.PathEscape(id), nil, nil)
}

// GitHubSourcing reports whether the control plane currently has a credential armed for cloning
// private repositories, and what it is scoped to. The token itself is never returned.
func (c *Client) GitHubSourcing(ctx context.Context) (*gitauth.Status, error) {
	var out gitauth.Status
	if err := c.doJSON(ctx, http.MethodGet, "/github/sourcing", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// EnableGitHubSourcing arms req.Token for private-repo clones, replacing whatever was armed
// before. Operator credential only.
func (c *Client) EnableGitHubSourcing(ctx context.Context, req gitauth.EnableRequest) (*gitauth.Status, error) {
	var out gitauth.Status
	if err := c.doJSON(ctx, http.MethodPut, "/github/sourcing", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DisableGitHubSourcing disarms private-repo sourcing and wipes the stored token.
func (c *Client) DisableGitHubSourcing(ctx context.Context) (*gitauth.Status, error) {
	var out gitauth.Status
	if err := c.doJSON(ctx, http.MethodDelete, "/github/sourcing", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RegistryPull reports the registry pull credential the control plane has armed, if any. The
// token itself is never returned.
func (c *Client) RegistryPull(ctx context.Context) (*registryauth.Status, error) {
	var out registryauth.Status
	if err := c.doJSON(ctx, http.MethodGet, "/registry/pull", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// EnableRegistryPull arms a registry credential for pulling job images, replacing whatever was
// armed. Operator credential only.
func (c *Client) EnableRegistryPull(ctx context.Context, req registryauth.EnableRequest) (*registryauth.Status, error) {
	var out registryauth.Status
	if err := c.doJSON(ctx, http.MethodPut, "/registry/pull", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateRegistryPullScope adds and removes repositories on the armed credential's scope without
// re-sending the token.
func (c *Client) UpdateRegistryPullScope(ctx context.Context, req registryauth.ScopeRequest) (*registryauth.Status, error) {
	var out registryauth.Status
	if err := c.doJSON(ctx, http.MethodPatch, "/registry/pull", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DisableRegistryPull disarms the registry pull credential and wipes the stored token.
func (c *Client) DisableRegistryPull(ctx context.Context) (*registryauth.Status, error) {
	var out registryauth.Status
	if err := c.doJSON(ctx, http.MethodDelete, "/registry/pull", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Secrets lists the control plane's named job secrets. Values are never returned.
func (c *Client) Secrets(ctx context.Context) ([]secrets.Secret, error) {
	var out []secrets.Secret
	if err := c.doJSON(ctx, http.MethodGet, "/secrets", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// SetSecret creates or replaces the named secret. Operator credential only.
func (c *Client) SetSecret(ctx context.Context, name string, req secrets.SetRequest) (*secrets.Secret, error) {
	var out secrets.Secret
	if err := c.doJSON(ctx, http.MethodPut, "/secrets/"+url.PathEscape(name), req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteSecret deletes the named secret, wiping its value.
func (c *Client) DeleteSecret(ctx context.Context, name string) error {
	return c.doJSON(ctx, http.MethodDelete, "/secrets/"+url.PathEscape(name), nil, nil)
}

// SubmitJob dispatches req and returns the new job's id.
func (c *Client) SubmitJob(ctx context.Context, req dispatch.JobRequest) (string, error) {
	var out struct {
		ID string `json:"id"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/jobs", req, &out); err != nil {
		return "", err
	}
	return out.ID, nil
}

// ListJobs lists all known jobs.
func (c *Client) ListJobs(ctx context.Context) ([]dispatch.Job, error) {
	var out []dispatch.Job
	if err := c.doJSON(ctx, http.MethodGet, "/jobs", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetJob fetches one job's current status.
func (c *Client) GetJob(ctx context.Context, id string) (*dispatch.Job, error) {
	var out dispatch.Job
	if err := c.doJSON(ctx, http.MethodGet, "/jobs/"+url.PathEscape(id), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CancelJob stops a running (or pending) job.
func (c *Client) CancelJob(ctx context.Context, id string) error {
	return c.doJSON(ctx, http.MethodDelete, "/jobs/"+url.PathEscape(id), nil, nil)
}

// maxPendingLogRetries/pendingLogRetryBackoff bound JobLogs's client-side retry of a "not
// allocated yet" response — see JobLogs's doc comment.
const (
	maxPendingLogRetries   = 5
	pendingLogRetryBackoff = 500 * time.Millisecond
)

// JobLogs streams a job's combined stdout+stderr as plain text; follow keeps the connection open
// until the job ends.
//
// A job with no Nomad allocation yet is not an error server-side (see
// internal/server/handlers_jobs.go): the server responds 200 with an empty body and
// X-Grove-Job-Status: pending rather than failing the request. With follow=true, the server itself
// already waits (polling for an allocation up to its own bounded deadline) before responding, so
// by the time a response comes back there's nothing left for the client to retry. With
// follow=false (a one-shot `grove logs <id>`), the server does a single check and returns
// "pending" immediately if there's still no allocation — that's normal for a job that was just
// submitted, so JobLogs retries a few times with a short backoff before giving up and handing back
// the (still empty) pending response, rather than making every caller reimplement this.
func (c *Client) JobLogs(ctx context.Context, id string, follow bool) (io.ReadCloser, error) {
	path := "/jobs/" + url.PathEscape(id) + "/logs"
	if follow {
		path += "?follow=1"
	}

	for attempt := 0; ; attempt++ {
		req, err := c.newRequest(ctx, http.MethodGet, path, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "text/plain")
		resp, err := c.streamHTTP.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode >= 300 {
			data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			return nil, fmt.Errorf("grove api: GET %s: %s: %s", path, resp.Status, strings.TrimSpace(string(data)))
		}
		if !follow && resp.Header.Get("X-Grove-Job-Status") == "pending" && attempt < maxPendingLogRetries {
			resp.Body.Close()
			select {
			case <-time.After(pendingLogRetryBackoff):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			continue
		}
		return resp.Body, nil
	}
}

// LogLine mirrors one NDJSON record from GET /jobs/{id}/logs (Accept: application/x-ndjson) — see
// internal/server/handlers_jobs.go's handleJobLogsNDJSON. Offset is a running byte counter into the
// logical (server-replayed) log stream, used to resume a dropped connection via sinceOffset without
// re-printing already-seen lines.
type LogLine struct {
	Offset int64  `json:"offset"`
	Ts     string `json:"ts"`
	Stream string `json:"stream"`
	Line   string `json:"line"`
}

// JobLogsNDJSON opens a streaming NDJSON connection for a job's logs. follow keeps the connection
// open (bounded server-side by its own allocation-wait deadline, and now — see
// internal/dispatch/service.go's watchForTerminal — cut short shortly after the job goes terminal
// rather than staying open indefinitely). sinceOffset resumes after a previous disconnect,
// skipping bytes already delivered (0 replays from the start). jobStatus reports the
// X-Grove-Job-Status response header (e.g. "pending" for a not-yet-allocated job, or the job's
// current status once it has one; empty if the server didn't set it).
//
// This is what the CLI's --follow flag uses (see internal/cli/logs.go) instead of the older
// plain-text JobLogs: NDJSON gives per-line stream tagging (so stderr lines can be printed to
// stderr) and a resumable offset, matching what the UI already does in ui/src/api/client.ts.
func (c *Client) JobLogsNDJSON(ctx context.Context, id string, follow bool, sinceOffset int64) (body io.ReadCloser, jobStatus string, err error) {
	path := "/jobs/" + url.PathEscape(id) + "/logs"
	q := url.Values{}
	if follow {
		q.Set("follow", "1")
	}
	if sinceOffset > 0 {
		q.Set("sinceOffset", strconv.FormatInt(sinceOffset, 10))
	}
	if len(q) > 0 {
		path += "?" + q.Encode()
	}

	req, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Accept", "application/x-ndjson")
	resp, err := c.streamHTTP.Do(req)
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return nil, "", fmt.Errorf("grove api: GET %s: %s: %s", path, resp.Status, strings.TrimSpace(string(data)))
	}
	return resp.Body, resp.Header.Get("X-Grove-Job-Status"), nil
}

// Healthz reports control-plane health: {ok, version, orchard, nomad, serverTime}, orchard/nomad
// each "up" or "down".
func (c *Client) Healthz(ctx context.Context) (*server.HealthzResponse, error) {
	var out server.HealthzResponse
	if err := c.doJSON(ctx, http.MethodGet, "/healthz", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Cutoff returns the emergency cutoff record (GET /emergency/cutoff).
func (c *Client) Cutoff(ctx context.Context) (*server.CutoffStatus, error) {
	var out server.CutoffStatus
	if err := c.doJSON(ctx, http.MethodGet, "/emergency/cutoff", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// EngageCutoff pulls the emergency kill switch (POST /emergency/cutoff): every node's
// credentials are revoked and each must be enrolled again on the machine itself.
func (c *Client) EngageCutoff(ctx context.Context, reason string) (*server.CutoffReport, error) {
	var out server.CutoffReport
	req := server.CutoffRequest{Confirm: server.CutoffConfirmation, Reason: reason}
	if err := c.doJSON(ctx, http.MethodPost, "/emergency/cutoff", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Compute returns every GPU a job can ask for and how busy each GPU pool is (GET /compute).
func (c *Client) Compute(ctx context.Context) (*server.ComputeResponse, error) {
	var out server.ComputeResponse
	if err := c.doJSON(ctx, http.MethodGet, "/compute", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// TakePrivateKey takes a private job's key and sealed input from grove serve's memory, once
// (POST /private/take). Only the control plane's own runner calls it, with the operator token.
func (c *Client) TakePrivateKey(ctx context.Context, ticket string) (*server.PrivateTakeResponse, error) {
	var out server.PrivateTakeResponse
	if err := c.doJSON(ctx, http.MethodPost, "/private/take", server.PrivateTakeRequest{Ticket: ticket}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UnlockKeychain hands worker's broker its user's login password, held in the control plane's
// memory only until that broker's next poll (POST /workers/{name}/unlock-keychain).
func (c *Client) UnlockKeychain(ctx context.Context, worker, password string) (*server.KeychainUnlockStatus, error) {
	var out server.KeychainUnlockStatus
	body := server.KeychainUnlockRequest{Password: password}
	if err := c.doJSON(ctx, http.MethodPost, "/workers/"+url.PathEscape(worker)+"/unlock-keychain", body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// KeychainUnlockStatus says whether a password waits for worker's broker and what its broker last
// said of its login keychain (GET /workers/{name}/unlock-keychain).
func (c *Client) KeychainUnlockStatus(ctx context.Context, worker string) (*server.KeychainUnlockStatus, error) {
	var out server.KeychainUnlockStatus
	if err := c.doJSON(ctx, http.MethodGet, "/workers/"+url.PathEscape(worker)+"/unlock-keychain", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
