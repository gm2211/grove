package broker

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestKindRouteRefused(t *testing.T) {
	type tc struct {
		kind                 Kind
		method, host, target string
		body                 string
		refused              bool
	}
	for name, c := range map[string]tc{
		// Ordinary work keeps its token.
		"gh: read a repo":             {KindGitHub, "GET", "api.github.com", "/repos/gm2211/grove", "", false},
		"gh: open a PR":               {KindGitHub, "POST", "api.github.com", "/repos/gm2211/grove/pulls", `{}`, false},
		"gh: comment":                 {KindGitHub, "POST", "api.github.com", "/repos/gm2211/grove/issues/1/comments", `{}`, false},
		"gh: push":                    {KindGitHub, "POST", "github.com", "/gm2211/grove.git/git-receive-pack", "0000", false},
		"gh: list keys":               {KindGitHub, "GET", "api.github.com", "/user/keys", "", false},
		"gh: branch with an escape":   {KindGitHub, "GET", "api.github.com", "/repos/gm2211/grove/branches/feature%2Fx", "", false},
		"gh: graphql query":           {KindGitHub, "POST", "api.github.com", "/graphql", `{"query":"query { viewer { login } }"}`, false},
		"gh: graphql create PR":       {KindGitHub, "POST", "api.github.com", "/graphql", `{"query":"mutation { createPullRequest(input:{}) { clientMutationId } }"}`, false},
		"anthropic: messages":         {KindAnthropic, "POST", "api.anthropic.com", "/v1/messages", `{}`, false},
		"openai: responses":           {KindOpenAI, "POST", "api.openai.com", "/v1/responses", `{}`, false},
		"terraform: state":            {KindTerraform, "POST", "app.terraform.io", "/api/v2/workspaces/ws-1/state-versions", `{}`, false},
		"render: deploy":              {KindRender, "POST", "api.render.com", "/v1/services/srv-1/deploys", `{}`, false},
		"cloudflare: verify":          {KindCloudflare, "GET", "api.cloudflare.com", "/client/v4/user/tokens/verify", "", false},
		"cloudflare: worker":          {KindCloudflare, "PUT", "api.cloudflare.com", "/client/v4/accounts/a1/workers/scripts/w1", `{}`, false},
		"cloudflare: kv key, escaped": {KindCloudflare, "PUT", "api.cloudflare.com", "/client/v4/accounts/a1/storage/kv/namespaces/n1/values/a%3Ab", `x`, false},
		"google: generate":            {KindGoogle, "POST", "cloudcode-pa.googleapis.com", "/v1internal:generateContent", `{}`, false},

		// Minting, planting or revealing a credential.
		"gh: add ssh key":           {KindGitHub, "POST", "api.github.com", "/user/keys", `{}`, true},
		"gh: deploy key":            {KindGitHub, "POST", "api.github.com", "/repos/gm2211/grove/keys", `{}`, true},
		"gh: webhook":               {KindGitHub, "POST", "api.github.com", "/repos/gm2211/grove/hooks", `{}`, true},
		"gh: runner token":          {KindGitHub, "POST", "api.github.com", "/repos/gm2211/grove/actions/runners/registration-token", "", true},
		"gh: repo secret":           {KindGitHub, "PUT", "api.github.com", "/repos/gm2211/grove/actions/secrets/X", `{}`, true},
		"gh: dispatch workflow":     {KindGitHub, "POST", "api.github.com", "/repos/gm2211/grove/actions/workflows/ci.yml/dispatches", `{}`, true},
		"gh: add collaborator":      {KindGitHub, "PUT", "api.github.com", "/repos/gm2211/grove/collaborators/evil", `{}`, true},
		"gh: branch protection":     {KindGitHub, "DELETE", "api.github.com", "/repos/gm2211/grove/branches/main/protection", "", true},
		"gh: repo settings":         {KindGitHub, "PATCH", "api.github.com", "/repos/gm2211/grove", `{}`, true},
		"gh: graphql ruleset":       {KindGitHub, "POST", "api.github.com", "/graphql", `{"query":"mutation { deleteRepositoryRuleset(input:{}) { clientMutationId } }"}`, true},
		"gh: graphql via fragment":  {KindGitHub, "POST", "api.github.com", "/graphql", `{"query":"mutation { ...F } fragment F on Mutation { updateBranchProtectionRule(input:{}) { clientMutationId } }"}`, true},
		"gh: graphql json escape":   {KindGitHub, "POST", "api.github.com", "/graphql", `{"query":"mutation { updateRepository(input:{}) { clientMutationId } }"}`, true},
		"gh: graphql duplicate key": {KindGitHub, "POST", "api.github.com", "/graphql", `{"query":"query { viewer { login } }","query":"mutation { updateRepository(input:{}) { clientMutationId } }"}`, true},
		"gh: graphql batch":         {KindGitHub, "POST", "api.github.com", "/graphql", `[{"query":"query { viewer { login } }"}]`, true},
		"gh: graphql not json":      {KindGitHub, "POST", "api.github.com", "/graphql", `mutation {}`, true},
		"anthropic: admin":          {KindAnthropic, "POST", "api.anthropic.com", "/v1/organizations/invites", `{}`, true},
		"anthropic: mint api key":   {KindAnthropic, "POST", "api.anthropic.com", "/api/oauth/claude_cli/create_api_key", `{}`, true},
		"openai: admin key":         {KindOpenAI, "POST", "api.openai.com", "/v1/organization/admin_api_keys", `{}`, true},
		"openai: realtime secret":   {KindOpenAI, "POST", "api.openai.com", "/v1/realtime/client_secrets", `{}`, true},
		"terraform: user token":     {KindTerraform, "POST", "app.terraform.io", "/api/v2/users/user-1/authentication-tokens", `{}`, true},
		"terraform: team token":     {KindTerraform, "POST", "app.terraform.io", "/api/v2/teams/team-1/authentication-token", "", true},
		"terraform: org token":      {KindTerraform, "POST", "app.terraform.io", "/api/v2/organizations/acme/authentication-token", "", true},
		"terraform: variable":       {KindTerraform, "POST", "app.terraform.io", "/api/v2/workspaces/ws-1/vars", `{}`, true},
		"render: env vars":          {KindRender, "GET", "api.render.com", "/v1/services/srv-1/env-vars", "", true},
		"render: db credentials":    {KindRender, "GET", "api.render.com", "/v1/postgres/db-1/connection-info", "", true},
		"cloudflare: new token":     {KindCloudflare, "POST", "api.cloudflare.com", "/client/v4/user/tokens", `{}`, true},
		"cloudflare: roll token":    {KindCloudflare, "PUT", "api.cloudflare.com", "/client/v4/accounts/a1/tokens/t1/value", `{}`, true},
		"cloudflare: tunnel token":  {KindCloudflare, "GET", "api.cloudflare.com", "/client/v4/accounts/a1/cfd_tunnel/t1/token", "", true},
		"google: batch":             {KindGoogle, "POST", "cloudcode-pa.googleapis.com", "/batch", `x`, true},

		// The matcher reads a path the way a permissive router does.
		"case":                {KindGitHub, "POST", "api.github.com", "/User/Keys", `{}`, true},
		"trailing slash":      {KindGitHub, "POST", "api.github.com", "/user/keys/", `{}`, true},
		"json suffix":         {KindTerraform, "POST", "app.terraform.io", "/api/v2/users/user-1/authentication-tokens.json", `{}`, true},
		"escaped letter":      {KindGitHub, "POST", "api.github.com", "/user/%6Beys", `{}`, true},
		"escaped slash":       {KindGitHub, "POST", "api.github.com", "/user%2Fkeys", `{}`, true},
		"double escape":       {KindGitHub, "POST", "api.github.com", "/user/%256Beys", `{}`, true},
		"dot segment":         {KindGitHub, "POST", "api.github.com", "/repos/a/b/../../user/keys", `{}`, true},
		"escaped dot segment": {KindGitHub, "POST", "api.github.com", "/repos/%2e%2e/user/keys", `{}`, true},
		"doubled slash":       {KindGitHub, "POST", "api.github.com", "//user/keys", `{}`, true},
		"matrix param":        {KindGitHub, "POST", "api.github.com", "/user/keys;x=1", `{}`, true},
		"backslash":           {KindGitHub, "POST", "api.github.com", "/user\\keys", `{}`, true},
		"rails _method":       {KindTerraform, "GET", "app.terraform.io", "/api/v2/ping?_method=POST", "", true},
		"lower-case method":   {KindGitHub, "post", "api.github.com", "/user/keys", `{}`, true},
		"non-ascii write":     {KindGitHub, "POST", "api.github.com", "/user/kKeys", `{}`, true},
	} {
		t.Run(name, func(t *testing.T) {
			var body io.Reader
			if c.body != "" {
				body = strings.NewReader(c.body)
			}
			req := httptest.NewRequest(c.method, "https://"+c.host+c.target, body)
			err := kindRouteRefused(req, c.kind, c.host)
			if (err != nil) != c.refused {
				t.Fatalf("kindRouteRefused = %v, want refused=%v", err, c.refused)
			}
			if !c.refused && c.body != "" {
				// The body the upstream gets is the one checked (re-encoded for GraphQL).
				got, _ := io.ReadAll(req.Body)
				if len(got) == 0 || int64(len(got)) != req.ContentLength {
					t.Fatalf("body after the check: %q (ContentLength %d)", got, req.ContentLength)
				}
			}
		})
	}
}

func TestPathMatches(t *testing.T) {
	for _, c := range []struct {
		pattern, path string
		want          bool
	}{
		{"/user/keys/**", "/user/keys", true},
		{"/user/keys/**", "/user/keys/1", true},
		{"/user/keys/**", "/user/keysx", false},
		{"/repos/*/*", "/repos/a/b", true},
		{"/repos/*/*", "/repos/a/b/pulls", false},
		{"/repos/*/*/hooks/**", "/repos/a/hooks", false},
	} {
		if got := pathMatches(c.pattern, c.path); got != c.want {
			t.Errorf("pathMatches(%q, %q) = %v, want %v", c.pattern, c.path, got, c.want)
		}
	}
}

// End to end: a placeholder sent to a minting route never reaches the upstream with the real
// token, a method override can't turn a GET into the route's POST, and ordinary requests still work.
func TestProxyRefusesCredentialRoutes(t *testing.T) {
	h := newHarness(t)
	auth := "Bearer " + h.gh.Placeholder
	send := func(method, target string, header http.Header) (*http.Response, string) {
		t.Helper()
		req, _ := http.NewRequest(method, target, strings.NewReader("{}"))
		req.Header.Set("Authorization", auth)
		for k, v := range header {
			req.Header[k] = v
		}
		resp, err := h.client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}

	resp, body := send(http.MethodPost, "https://api.github.com/user/keys", nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST /user/keys: %d %q, want 403", resp.StatusCode, body)
	}
	if got := h.upstreamSaw(); got != "<upstream not called>" {
		t.Fatalf("upstream was called with %q", got)
	}

	resp, body = send(http.MethodGet, "https://api.github.com/user/keys", http.Header{"X-Http-Method-Override": {"POST"}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /user/keys: %d %q", resp.StatusCode, body)
	}
	h.upstreamSaw()

	resp, body = send(http.MethodPost, "https://api.github.com/repos/gm2211/grove/pulls", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST pulls: %d %q", resp.StatusCode, body)
	}
	if got := h.upstreamSaw(); !strings.Contains(got, "REAL") && !strings.HasPrefix(got, "Bearer ") {
		t.Fatalf("upstream saw %q", got)
	}
}

func TestStripMethodOverrides(t *testing.T) {
	h := http.Header{}
	for _, n := range methodOverrideHeaders {
		h.Set(n, "POST")
	}
	stripMethodOverrides(h)
	if len(h) != 0 {
		t.Fatalf("left %v", h)
	}
}
