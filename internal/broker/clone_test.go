package broker

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestCloneRepoOf(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/gm2211/grove":       "gm2211/grove",
		"https://github.com/gm2211/grove.git":   "gm2211/grove",
		"https://GitHub.com/GM2211/Grove/":      "gm2211/grove",
		"https://github.com/a/b.c_d-e":          "a/b.c_d-e",
		"https://github.com/gm2211":             "",
		"https://github.com/gm2211/grove/extra": "",
		"https://github.com/gm2211/..":          "",
		"https://github.com/gm2211/%67rove":     "",
		"https://github.com/gm2211/grove?x=1":   "",
		"https://x@github.com/gm2211/grove":     "",
		"https://github.com:444/gm2211/grove":   "",
		"https://api.github.com/gm2211/grove":   "",
		"https://github.example.com/a/b":        "",
		"http://github.com/gm2211/grove":        "",
		"git@github.com:gm2211/grove.git":       "",
	} {
		got, ok := CloneRepoOf(in)
		if got != want || ok != (want != "") {
			t.Errorf("CloneRepoOf(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
}

func TestCloneRequestAllowed(t *testing.T) {
	const repo = "gm2211/grove"
	type tc struct {
		method, host, target, body string
		want                       bool
	}
	for name, c := range map[string]tc{
		"ref advertisement":            {"GET", "github.com", "/gm2211/grove/info/refs?service=git-upload-pack", "", true},
		"ref advertisement, .git":      {"GET", "github.com", "/gm2211/grove.git/info/refs?service=git-upload-pack", "", true},
		"ref advertisement, case":      {"GET", "github.com", "/GM2211/Grove.git/info/refs?service=git-upload-pack", "", true},
		"fetch":                        {"POST", "github.com", "/gm2211/grove.git/git-upload-pack", "0000", true},
		"lfs download":                 {"POST", "github.com", "/gm2211/grove.git/info/lfs/objects/batch", `{"operation":"download","objects":[]}`, true},
		"push advertisement":           {"GET", "github.com", "/gm2211/grove.git/info/refs?service=git-receive-pack", "", false},
		"push":                         {"POST", "github.com", "/gm2211/grove.git/git-receive-pack", "0000", false},
		"lfs upload":                   {"POST", "github.com", "/gm2211/grove.git/info/lfs/objects/batch", `{"operation":"upload","objects":[]}`, false},
		"lfs unreadable":               {"POST", "github.com", "/gm2211/grove.git/info/lfs/objects/batch", `not json`, false},
		"lfs locks":                    {"POST", "github.com", "/gm2211/grove.git/info/lfs/locks", `{}`, false},
		"another repository":           {"POST", "github.com", "/gm2211/argos.git/git-upload-pack", "0000", false},
		"a repository with our prefix": {"POST", "github.com", "/gm2211/grove2/git-upload-pack", "0000", false},
		"the api":                      {"GET", "api.github.com", "/repos/gm2211/grove", "", false},
		"the api, merge":               {"PUT", "api.github.com", "/repos/gm2211/grove/pulls/1/merge", "{}", false},
		"graphql":                      {"POST", "api.github.com", "/graphql", "{}", false},
		"web":                          {"GET", "github.com", "/gm2211/grove", "", false},
		"raw file":                     {"GET", "github.com", "/gm2211/grove/raw/main/go.mod", "", false},
		"dot segments":                 {"POST", "github.com", "/gm2211/grove/../argos.git/git-upload-pack", "0000", false},
		"escaped path":                 {"POST", "github.com", "/gm2211/grove%2Egit/git-upload-pack", "0000", false},
		"extra query":                  {"GET", "github.com", "/gm2211/grove/info/refs?service=git-upload-pack&service=git-receive-pack", "", false},
		"fetch with a query":           {"POST", "github.com", "/gm2211/grove/git-upload-pack?x=1", "0000", false},
		"fetch by GET":                 {"GET", "github.com", "/gm2211/grove/git-upload-pack", "", false},
	} {
		req, err := http.NewRequest(c.method, "https://"+c.host+c.target, strings.NewReader(c.body))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := cloneRequestAllowed(req, c.host, repo); got != c.want {
			t.Errorf("%s: allowed = %v, want %v", name, got, c.want)
		}
		if c.want && c.body != "" {
			// What the check read is what the upstream gets.
			if b, _ := io.ReadAll(req.Body); string(b) != c.body {
				t.Errorf("%s: body after the check = %q, want %q", name, b, c.body)
			}
		}
	}
}

func TestValidEntryCloneRepo(t *testing.T) {
	e := newEntry(t, "job-1", KindGitHub, "ghs_x")
	e.CloneRepo = "gm2211/grove"
	if err := validEntry(e); err != nil {
		t.Fatalf("a github clone entry: %v", err)
	}
	e.CloneRepo = "gm2211/grove/../x"
	if validEntry(e) == nil {
		t.Fatal("a malformed clone repository was accepted")
	}
	a := newEntry(t, "job-1", KindAnthropic, "sk-ant-x")
	a.CloneRepo = "gm2211/grove"
	if validEntry(a) == nil {
		t.Fatal("a clone repository on a kind other than github was accepted")
	}
}

// End to end: a clone-only placeholder fetches its repository and nothing else. The refusals never
// reach the upstream and never show the token.
func TestProxyCloneOnlyPlaceholder(t *testing.T) {
	h := newHarness(t)
	clone := newEntry(t, "job-1", KindGitHub, "ghp_REALCLONETOKEN0123456789")
	clone.CloneRepo = "gm2211/grove"
	if err := h.store.Replace([]Entry{h.gh, clone}); err != nil {
		t.Fatal(err)
	}
	auth := "Bearer " + clone.Placeholder

	resp, body := h.get("https://github.com/gm2211/grove.git/info/refs?service=git-upload-pack", auth)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("fetching the job's repository: %d %q", resp.StatusCode, body)
	}
	if got := h.upstreamSaw(); got != "Bearer ghp_REALCLONETOKEN0123456789" {
		t.Fatalf("upstream saw %q, want the real token", got)
	}

	for name, target := range map[string]string{
		"push advertisement": "https://github.com/gm2211/grove.git/info/refs?service=git-receive-pack",
		"another repository": "https://github.com/gm2211/argos.git/info/refs?service=git-upload-pack",
		"the api":            "https://api.github.com/repos/gm2211/grove",
		"the api, user":      "https://api.github.com/user",
	} {
		resp, body := h.get(target, auth)
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s: %d %q, want 403", name, resp.StatusCode, body)
		}
		if got := h.upstreamSaw(); got != "<upstream not called>" {
			t.Fatalf("%s: upstream was called with %q", name, got)
		}
		if strings.Contains(body, "REAL") {
			t.Fatalf("%s: refusal leaks the token: %q", name, body)
		}
	}

	// An ordinary github entry is not narrowed.
	if resp, body := h.get("https://api.github.com/user", "Bearer "+h.gh.Placeholder); resp.StatusCode != http.StatusOK {
		t.Fatalf("an ordinary github placeholder on the API: %d %q", resp.StatusCode, body)
	}
}
