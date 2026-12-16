package broker

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path"
	"regexp"
	"strings"
)

// The request policy: what a real token is never sent with, even to its own kind's hosts.
//
// kindHosts keeps a token on its upstreams, and the stripper keeps the token itself out of every
// response. Neither stops a job (or root on the machine it runs on) from asking that upstream to do
// anything the token may do, and some of that hands back, or plants, a credential of its own: a new
// Terraform user token in a response body, a Cloudflare token, an SSH or deploy key, a webhook, a
// repository secret, a runner registration token, an Anthropic API key minted from an OAuth login.
// None of those is the original token, so the stripper passes it through, and it outlives the job.
//
// So before any swap, kindRouteRefused checks the request against a fixed list, in code, of the
// routes that mint, plant or reveal a credential, or change who may sign in. A request on the list is
// refused with nothing sent; a request that carries no placeholder is never checked (it has no
// token to misuse). It is a deny-list because the jobs that hold these tokens (coding agents, gh,
// git, terraform, wrangler) use more of each API than grove can enumerate without breaking them;
// an allow-list per kind is the next step, learned from what jobs actually send. The matcher is the
// part that must not be fooled, so it reads the request the way the most permissive upstream router
// would: decoded, case-folded, dot segments and doubled slashes resolved, a trailing slash or
// ".json" dropped, and it refuses a write whose path an upstream could read two ways at all.

// ErrCredentialRoute is returned for a request that carries a placeholder and is on the request
// policy's list.
var ErrCredentialRoute = errors.New("this request can mint, plant or reveal a credential, so the broker never sends a real token with it")

// maxPolicyBody bounds a request body the broker reads to check it (GitHub GraphQL).
const maxPolicyBody = 1 << 20

// methodOverrideHeaders are headers some upstream frameworks read as the request's real method.
// The broker removes them from every request it intercepts, so the method it checks is the one the
// upstream runs.
var methodOverrideHeaders = []string{"X-HTTP-Method-Override", "X-HTTP-Method", "X-Method-Override"}

// route is one refused route: methods ("*" for every method) and a path pattern of segments, where
// "*" is any one segment and a trailing "**" is any rest, including none.
type route struct {
	methods string
	pattern string
}

// writes is every method that changes something.
const writes = "POST PUT PATCH DELETE"

// kindRoutes is the request policy, per kind. Fixed in code like kindHosts, never configured.
var kindRoutes = map[Kind][]route{
	KindGitHub: {
		// Keys and signing keys: lasting access that outlives any token.
		{writes, "/user/keys/**"},
		{writes, "/user/gpg_keys/**"},
		{writes, "/user/ssh_signing_keys/**"},
		{writes, "/repos/*/*/keys/**"},
		{writes, "/user/emails/**"},
		// Webhooks: every later event (and its payload) sent wherever the job says.
		{writes, "/repos/*/*/hooks/**"},
		{writes, "/orgs/*/hooks/**"},
		// Minted tokens: runner registration and removal, JIT runner configs, app tokens.
		{writes, "/repos/*/*/actions/runners/**"},
		{writes, "/orgs/*/actions/runners/**"},
		{writes, "/orgs/*/actions/runner-groups/**"},
		{"*", "/app/installations/*/access_tokens"},
		{"*", "/applications/**"},
		{"*", "/app-manifests/**"},
		{"*", "/authorizations/**"},
		// Secrets, variables and OIDC trust that workflows read.
		{writes, "/repos/*/*/actions/secrets/**"},
		{writes, "/repos/*/*/actions/variables/**"},
		{writes, "/repos/*/*/actions/oidc/**"},
		{writes, "/repos/*/*/actions/permissions/**"},
		{writes, "/repos/*/*/dependabot/secrets/**"},
		{writes, "/repos/*/*/codespaces/secrets/**"},
		{writes, "/repos/*/*/environments/**"},
		{writes, "/orgs/*/actions/secrets/**"},
		{writes, "/orgs/*/actions/variables/**"},
		{writes, "/orgs/*/actions/oidc/**"},
		{writes, "/orgs/*/actions/permissions/**"},
		{writes, "/orgs/*/dependabot/secrets/**"},
		{writes, "/orgs/*/codespaces/**"},
		{writes, "/user/codespaces/**"},
		// Running workflows (which hold the repository's secrets) on demand.
		{writes, "/repos/*/*/dispatches"},
		{writes, "/repos/*/*/actions/workflows/*/dispatches"},
		// Who may get in, and the rules that protect a branch.
		{writes, "/repos/*/*/collaborators/**"},
		{writes, "/repos/*/*/invitations/**"},
		{writes, "/user/repository_invitations/**"},
		{writes, "/orgs/*/memberships/**"},
		{writes, "/orgs/*/members/**"},
		{writes, "/orgs/*/invitations/**"},
		{writes, "/orgs/*/outside_collaborators/**"},
		{writes, "/orgs/*/personal-access-token-requests/**"},
		{writes, "/orgs/*/personal-access-tokens/**"},
		{writes, "/repos/*/*/branches/**"},
		{writes, "/repos/*/*/rulesets/**"},
		{writes, "/orgs/*/rulesets/**"},
		{writes, "/repos/*/*/pages/**"},
		{writes, "/repos/*/*/transfer"},
		{"PATCH DELETE", "/repos/*/*"},
		{"PATCH DELETE", "/orgs/*"},
	},
	KindAnthropic: {
		// The Admin API (members, invites, workspaces, keys, service accounts, federation rules).
		{"*", "/v1/organizations/**"},
		// An API key minted from a Claude Code OAuth login.
		{"*", "/api/oauth/claude_cli/create_api_key"},
	},
	KindOpenAI: {
		// Admin and project keys, service accounts (their creation returns a key), users, invites.
		{"*", "/v1/organization/**"},
		// Ephemeral client secrets returned in the body.
		{"*", "/v1/realtime/client_secrets/**"},
		{"*", "/v1/realtime/sessions/**"},
		{"*", "/v1/realtime/transcription_sessions/**"},
		{"*", "/v1/chatkit/sessions/**"},
	},
	KindTerraform: {
		// Every token kind HCP Terraform mints (user, team, organization, agent, audit trail).
		{"*", "/api/v2/users/*/authentication-tokens/**"},
		{"*", "/api/v2/authentication-tokens/**"},
		{"*", "/api/v2/teams/*/authentication-token/**"},
		{"*", "/api/v2/teams/*/authentication-tokens/**"},
		{"*", "/api/v2/organizations/*/authentication-token/**"},
		{"*", "/api/v2/agent-pools/*/authentication-tokens/**"},
		{"*", "/api/v2/agent-pools/*/agent-tokens/**"},
		// SSH keys, VCS connections, notification targets, run tasks.
		{writes, "/api/v2/organizations/*/ssh-keys/**"},
		{writes, "/api/v2/ssh-keys/**"},
		{writes, "/api/v2/organizations/*/oauth-clients/**"},
		{writes, "/api/v2/oauth-clients/**"},
		{writes, "/api/v2/oauth-tokens/**"},
		{writes, "/api/v2/workspaces/*/notification-configurations/**"},
		{writes, "/api/v2/notification-configurations/**"},
		{writes, "/api/v2/organizations/*/tasks/**"},
		{writes, "/api/v2/tasks/**"},
		// Variables a run reads, memberships, team access, organization and workspace settings.
		{writes, "/api/v2/workspaces/*/vars/**"},
		{writes, "/api/v2/vars/**"},
		{writes, "/api/v2/varsets/**"},
		{writes, "/api/v2/organizations/*/varsets/**"},
		{writes, "/api/v2/organizations/*/organization-memberships/**"},
		{writes, "/api/v2/organization-memberships/**"},
		{writes, "/api/v2/teams/**"},
		{writes, "/api/v2/organizations/*/teams/**"},
		{writes, "/api/v2/team-workspaces/**"},
		{writes, "/api/v2/organizations/*/agent-pools/**"},
		{"PATCH DELETE", "/api/v2/organizations/*"},
		{"PATCH DELETE", "/api/v2/workspaces/*"},
		{"PATCH DELETE", "/api/v2/organizations/*/workspaces/*"},
		{writes, "/api/v2/account/**"},
	},
	KindRender: {
		// Secret values in response bodies.
		{"*", "/v1/services/*/env-vars/**"},
		{"*", "/v1/services/*/secret-files/**"},
		{"*", "/v1/env-groups/**"},
		{"*", "/v1/postgres/*/connection-info"},
		{"*", "/v1/redis/*/connection-info"},
		{"*", "/v1/key-value/*/connection-info"},
		// Code run with a service's environment, or a service re-pointed at other code.
		{writes, "/v1/services/*/jobs/**"},
		{"PATCH", "/v1/services/*"},
		// Webhooks, log and metric streams, registry credentials, members.
		{writes, "/v1/webhooks/**"},
		{writes, "/v1/logs/streams/**"},
		{writes, "/v1/metrics-stream/**"},
		{"*", "/v1/registrycredentials/**"},
		{writes, "/v1/owners/*/members/**"},
	},
	KindCloudflare: {
		// API tokens: create, update, roll (PUT .../value).
		{writes, "/client/v4/user/tokens/**"},
		{writes, "/client/v4/accounts/*/tokens/**"},
		// Members and roles; the user's own profile.
		{writes, "/client/v4/accounts/*/members/**"},
		{writes, "/client/v4/accounts/*/roles/**"},
		{writes, "/client/v4/user"},
		{writes, "/client/v4/user/invites/**"},
		// Access (service tokens return a client secret), tunnels (GET .../token returns one).
		{writes, "/client/v4/accounts/*/access/**"},
		{writes, "/client/v4/zones/*/access/**"},
		{"*", "/client/v4/accounts/*/cfd_tunnel/**"},
		{"*", "/client/v4/accounts/*/tunnels/**"},
		{"*", "/client/v4/accounts/*/warp_connector/**"},
		// Minted credentials: R2 temporary credentials, Stream keys, Calls/TURN keys, origin CA.
		{"*", "/client/v4/accounts/*/r2/temp-access-credentials"},
		{writes, "/client/v4/accounts/*/stream/keys/**"},
		{writes, "/client/v4/accounts/*/calls/**"},
		{writes, "/client/v4/certificates/**"},
		{writes, "/client/v4/zones/*/ssl/**"},
		{writes, "/client/v4/zones/*/origin_tls_client_auth/**"},
		// Somewhere to send logs, alerts and mail; a live tail of a Worker; the secrets store.
		{writes, "/client/v4/accounts/*/logpush/**"},
		{writes, "/client/v4/zones/*/logpush/**"},
		{writes, "/client/v4/accounts/*/alerting/**"},
		{"*", "/client/v4/accounts/*/workers/scripts/*/tails/**"},
		{"*", "/client/v4/accounts/*/secrets_store/**"},
		{writes, "/client/v4/zones/*/email/routing/**"},
		{writes, "/client/v4/accounts/*/email/routing/**"},
	},
	KindGoogle: {
		// A batch carries inner requests the matcher can't see.
		{"*", "/batch/**"},
	},
}

// graphQLDenied matches the GitHub GraphQL mutations that change who may get in or the rules that
// protect a repository: the GraphQL routes to what kindRoutes refuses over REST.
var graphQLDenied = regexp.MustCompile(`^(?:` +
	`(?:create|update|delete)(?:BranchProtectionRule|RepositoryRuleset|IpAllowListEntry|Environment|DeploymentProtectionRule)` +
	`|updateIpAllowList\w*|updateEnterprise\w*|updateOrganization\w*|setEnterprise\w*|setOrganization\w*` +
	`|(?:add|invite|remove|accept)Enterprise\w*|inviteEnterpriseAdmin|regenerate\w*|revoke\w*` +
	`|updateRepository|archiveRepository|transferRepository|updateTeamsRepository` +
	`|(?:add|update|remove)\w*Member\w*|createSponsors\w*|grant\w*|updateRepositoryWebCommitSignoffSetting` +
	`)$`)

var graphQLName = regexp.MustCompile(`[_A-Za-z][_0-9A-Za-z]*`)

// stripMethodOverrides removes the headers an upstream could read as another method.
func stripMethodOverrides(h http.Header) {
	for _, name := range methodOverrideHeaders {
		h.Del(name)
	}
}

// kindRouteRefused reports whether req, sent to host with a placeholder of kind k, is on the
// request policy's list (ErrCredentialRoute) or can't be read unambiguously enough to tell. It may
// read (and puts back) the body of a GitHub GraphQL request.
func kindRouteRefused(req *http.Request, k Kind, host string) error {
	if req.URL.Query().Has("_method") {
		return ErrCredentialRoute
	}
	method := strings.ToUpper(req.Method)
	safe := method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
	raw := req.URL.EscapedPath()
	if hasControl(req.URL.Path) || strings.ContainsAny(req.URL.Path, "\\;") {
		return ErrCredentialRoute
	}
	if !safe && (ambiguousPath(raw) || !cleanASCII(req.URL.Path)) {
		// A write whose path an upstream could read two ways (double escapes, dot segments,
		// doubled slashes) is refused outright: no legitimate client sends one.
		return ErrCredentialRoute
	}
	p := canonicalPath(req.URL.Path)
	for _, r := range kindRoutes[k] {
		if methodMatches(r.methods, method) && pathMatches(r.pattern, p) {
			return ErrCredentialRoute
		}
	}
	if k == KindGitHub && host == "api.github.com" && p == "/graphql" {
		return graphQLRefused(req)
	}
	return nil
}

// hasControl reports whether s holds a control byte.
func hasControl(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// cleanASCII reports whether s is printable ASCII.
func cleanASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// ambiguousPath reports whether an escaped path holds anything two routers might read differently.
func ambiguousPath(raw string) bool {
	// Single escapes are fine (the matcher reads the decoded path, so "%6Beys" is "keys" to it as
	// to a decoding router), but a double one ("%252e") decodes to something else a second time.
	if strings.Contains(strings.ToLower(raw), "%25") || strings.Contains(raw, "//") {
		return true
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// canonicalPath is p as the most permissive router reads it: lower-cased, dot segments and doubled
// slashes resolved, no trailing slash, and no ".json" or ".xml" format suffix.
func canonicalPath(p string) string {
	p = path.Clean("/" + strings.ToLower(p))
	for _, suffix := range []string{".json", ".xml"} {
		p = strings.TrimSuffix(p, suffix)
	}
	return p
}

func methodMatches(methods, method string) bool {
	if methods == "*" {
		return true
	}
	for _, m := range strings.Fields(methods) {
		if m == method {
			return true
		}
	}
	return false
}

// pathMatches reports whether a canonical path matches pattern ("*" one segment, a trailing "**"
// any rest including none).
func pathMatches(pattern, p string) bool {
	ps := strings.Split(strings.Trim(pattern, "/"), "/")
	ss := strings.Split(strings.Trim(p, "/"), "/")
	for i, seg := range ps {
		if seg == "**" && i == len(ps)-1 {
			return len(ss) >= i
		}
		if i >= len(ss) || (seg != "*" && seg != ss[i]) {
			return false
		}
	}
	return len(ss) == len(ps)
}

// graphQLRefused reads a GitHub GraphQL request (a JSON object, or ?query=) and
// refuses one that runs a mutation graphQLDenied names, or one it can't read. The body is put back.
func graphQLRefused(req *http.Request) error {
	var docs []string
	docs = append(docs, req.URL.Query()["query"]...)
	if req.Body != nil && req.Body != http.NoBody {
		if req.Header.Get("Content-Encoding") != "" {
			return ErrCredentialRoute
		}
		body, err := io.ReadAll(io.LimitReader(req.Body, maxPolicyBody+1))
		req.Body.Close()
		if err != nil || len(body) > maxPolicyBody {
			return ErrCredentialRoute
		}
		if len(bytes.TrimSpace(body)) > 0 {
			// One JSON object only (GitHub runs no batches). It is decoded and re-encoded, so
			// the upstream reads exactly the query checked here: a duplicate "query" key or any
			// other trick two JSON parsers read differently is gone before it leaves.
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(body, &fields); err != nil {
				return ErrCredentialRoute
			}
			var query string
			if q, ok := fields["query"]; ok {
				if err := json.Unmarshal(q, &query); err != nil {
					return ErrCredentialRoute
				}
			}
			docs = append(docs, query)
			if body, err = json.Marshal(fields); err != nil {
				return ErrCredentialRoute
			}
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		req.ContentLength = int64(len(body))
		req.TransferEncoding = nil
		req.Header.Del("Content-Length")
	}
	for _, doc := range docs {
		names := graphQLName.FindAllString(doc, -1)
		if !containsName(names, "mutation") {
			continue
		}
		for _, n := range names {
			if graphQLDenied.MatchString(n) {
				return ErrCredentialRoute
			}
		}
	}
	return nil
}

func containsName(names []string, want string) bool {
	for _, n := range names {
		if n == want {
			return true
		}
	}
	return false
}
