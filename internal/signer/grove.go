package signer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Source is where a build is checked: grove's record of the job, and GitHub's of the commit.
type Source interface {
	Job(ctx context.Context, token, id string) (Job, error)
	// Artifact copies one of the job's files to w.
	Artifact(ctx context.Context, token, id, name string, w io.Writer) error
	// OnBranch reports whether commit is on branch of repo.
	OnBranch(ctx context.Context, token, repo, branch, commit string) (bool, error)
}

// Job is what the signer reads of grove's job record (dispatch.Job).
type Job struct {
	ID        string     `json:"id"`
	Status    string     `json:"status"`
	Untrusted bool       `json:"untrusted"`
	Request   JobRequest `json:"request"`
}

// JobRequest is the part of dispatch.JobRequest that decides what a job built. Everything in it
// that could change the build besides the script has to be absent (checkJob).
type JobRequest struct {
	Kind        string            `json:"kind"`
	Repo        string            `json:"repo"`
	Ref         string            `json:"ref"`
	Script      string            `json:"script"`
	Env         map[string]string `json:"env"`
	Secrets     []string          `json:"secrets"`
	Credentials []json.RawMessage `json:"credentials"`
	Environment json.RawMessage   `json:"environment"`
	Private     json.RawMessage   `json:"private"`
}

// checkJob refuses a job that is not exactly app's build of one commit, and returns the version
// ("" when the script names none) and build number it was told to build.
func checkJob(app App, id string, j Job) (version, build string, err error) {
	refuse := func(format string, args ...any) (string, string, error) {
		return "", "", fmt.Errorf("signer: job %s "+format, append([]any{id}, args...)...)
	}
	r := j.Request
	switch {
	case j.ID != id:
		return refuse("came back from grove as %q", j.ID)
	case j.Status != "success":
		return refuse("is %s, not a finished build", j.Status)
	case j.Untrusted:
		return refuse("ran on a machine grove does not trust")
	case r.Kind != "build":
		return refuse("is a %s job, not a build", r.Kind)
	case strings.TrimSuffix(r.Repo, ".git") != app.Repo:
		return refuse("built %s, but %s comes from %s", r.Repo, app.Name, app.Repo)
	case !commitRe.MatchString(r.Ref):
		return refuse("built %q, not a full commit id", r.Ref)
	case len(r.Env) > 0 || len(r.Secrets) > 0 || len(r.Credentials) > 0 || len(r.Environment) > 0 || len(r.Private) > 0:
		return refuse("was given environment variables, secrets or a toolchain of its own, which could change the build")
	}
	version, build, ok := app.matchScript(r.Script)
	if !ok {
		return refuse("did not run %s's own build script", app.Name)
	}
	return version, build, nil
}

// Web is the real Source: grove's API at Grove, and api.github.com.
type Web struct {
	Grove  string // e.g. http://127.0.0.1:7447
	GitHub string // "" means https://api.github.com
	HTTP   *http.Client
}

func (w Web) get(ctx context.Context, service, target, token string) (*http.Response, error) {
	client := w.HTTP
	if client == nil {
		client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("signer: ask %s: %w", service, err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("signer: %s answered %s", service, resp.Status)
	}
	return resp, nil
}

func (w Web) getJSON(ctx context.Context, service, target, token string, v any) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	resp, err := w.get(ctx, service, target, token)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(v); err != nil {
		return fmt.Errorf("signer: read %s's answer: %w", service, err)
	}
	return nil
}

// Job implements Source.
func (w Web) Job(ctx context.Context, token, id string) (Job, error) {
	var j Job
	err := w.getJSON(ctx, "grove", w.Grove+"/api/v1/jobs/"+url.PathEscape(id), token, &j)
	return j, err
}

// Artifact implements Source.
func (w Web) Artifact(ctx context.Context, token, id, name string, to io.Writer) error {
	resp, err := w.get(ctx, "grove", w.Grove+"/api/v1/jobs/"+url.PathEscape(id)+"/artifacts/"+url.PathEscape(name), token)
	if err != nil {
		return fmt.Errorf("%w (grove keeps a build's files for 15 minutes)", err)
	}
	defer resp.Body.Close()
	n, err := io.Copy(to, io.LimitReader(resp.Body, maxArchiveBytes+1))
	if err != nil {
		return fmt.Errorf("signer: copy %s from grove: %w", name, err)
	}
	if n > maxArchiveBytes {
		return fmt.Errorf("signer: %s is over %d bytes", name, maxArchiveBytes)
	}
	return nil
}

// OnBranch implements Source: seen from the branch, a commit already on it is the same or behind.
func (w Web) OnBranch(ctx context.Context, token, repo, branch, commit string) (bool, error) {
	base := w.GitHub
	if base == "" {
		base = "https://api.github.com"
	}
	path, ok := strings.CutPrefix(repo, "https://github.com/")
	if !ok || !commitRe.MatchString(commit) {
		return false, errors.New("signer: only a full commit of a github.com repository can be checked")
	}
	var c struct {
		Status string `json:"status"`
	}
	target := base + "/repos/" + path + "/compare/" + url.PathEscape(branch) + "..." + commit + "?per_page=1"
	if err := w.getJSON(ctx, "GitHub", target, token, &c); err != nil {
		return false, err
	}
	return c.Status == "identical" || c.Status == "behind", nil
}
