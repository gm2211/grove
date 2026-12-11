package broker

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// A clone-only entry: a GitHub token that stands behind a placeholder for one purpose, reading one
// repository with git.
//
// The clone credential an operator arms (internal/gitauth) is whatever token they hold, often one
// that can write every repository they own, this one included, and grove installs what this
// repository's main releases on every machine by itself. A placeholder for that token must
// therefore not be a way to push, merge or call the API, even for a process that learned it. An
// entry with CloneRepo set is swapped in only for git's smart-HTTP fetch of that repository on
// github.com (and its Git LFS download batch); every other request carrying its placeholder is
// refused before anything is sent.
//
// It is an allow-list of read-only requests, never a list of forbidden ones: git-receive-pack, the
// REST and GraphQL APIs and every other path are simply not on it.

// cloneHost is the one host a clone-only entry's token goes to.
const cloneHost = "github.com"

// maxLFSBatch bounds the Git LFS batch request the broker reads to check its operation.
const maxLFSBatch = 1 << 20

// cloneRepoRE is "owner/name" as GitHub allows them.
var cloneRepoRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9._-]{1,100}$`)

// ErrCloneOnly is returned for a request that carries a clone-only placeholder and is not a fetch
// of its repository.
var ErrCloneOnly = errors.New("placeholder is only for cloning its job's repository")

// CloneRepoOf returns the "owner/name" of an https://github.com/owner/name[.git] URL, lower-cased;
// ok is false for anything else (another host, a port, a path that is not a repository).
func CloneRepoOf(repoURL string) (string, bool) {
	u, err := url.Parse(repoURL)
	if err != nil || u.Scheme != "https" || u.Port() != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	if !strings.EqualFold(u.Hostname(), cloneHost) || u.RawPath != "" {
		return "", false
	}
	repo := strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), "/"), ".git")
	if !cloneRepoRE.MatchString(repo) || strings.HasSuffix(repo, "/.") || strings.HasSuffix(repo, "/..") {
		return "", false
	}
	return strings.ToLower(repo), true
}

// cloneRequestAllowed reports whether req, sent to host, is one of the requests a clone of repo
// makes: the ref advertisement and the pack request of git-upload-pack, or a Git LFS batch that
// downloads. It may read (and puts back) the body of an LFS batch.
func cloneRequestAllowed(req *http.Request, host, repo string) bool {
	if host != cloneHost || repo == "" || req.URL.RawPath != "" {
		return false
	}
	rest, ok := cutRepoPrefix(req.URL.Path, repo)
	if !ok {
		return false
	}
	switch {
	case rest == "/info/refs" && req.Method == http.MethodGet:
		return req.URL.RawQuery == "service=git-upload-pack"
	case rest == "/git-upload-pack" && req.Method == http.MethodPost:
		return req.URL.RawQuery == ""
	case rest == "/info/lfs/objects/batch" && req.Method == http.MethodPost:
		return req.URL.RawQuery == "" && lfsBatchDownloads(req)
	}
	return false
}

// cutRepoPrefix strips "/owner/name" or "/owner/name.git" (case-insensitively, as GitHub reads
// them) from path and returns what follows.
func cutRepoPrefix(path, repo string) (string, bool) {
	for _, prefix := range []string{"/" + repo + ".git", "/" + repo} {
		if len(path) > len(prefix) && strings.EqualFold(path[:len(prefix)], prefix) && path[len(prefix)] == '/' {
			return path[len(prefix):], true
		}
	}
	return "", false
}

// lfsBatchDownloads reads an LFS batch request's body and reports whether it asks to download. The
// body is put back for the upstream. A body it can't read, or over maxLFSBatch, is not a download.
func lfsBatchDownloads(req *http.Request) bool {
	if req.Body == nil {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, maxLFSBatch+1))
	req.Body.Close()
	if err != nil || len(body) > maxLFSBatch {
		return false
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	req.TransferEncoding = nil
	var batch struct {
		Operation string `json:"operation"`
	}
	return json.Unmarshal(body, &batch) == nil && batch.Operation == "download"
}
