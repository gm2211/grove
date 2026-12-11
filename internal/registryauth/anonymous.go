package registryauth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// PullAccess is what an anonymous client gets when it asks a registry for an image.
type PullAccess int

const (
	// PullUnknown: the registry couldn't be asked (network, an odd answer). Say nothing either way.
	PullUnknown PullAccess = iota
	// PullPublic: the manifest answered with no credential at all.
	PullPublic
	// PullDenied: the registry wants a login for it (private, or a name it won't confirm exists:
	// ghcr.io answers both the same way).
	PullDenied
	// PullMissing: the repository is readable but this tag or digest isn't there.
	PullMissing
)

func (a PullAccess) String() string {
	switch a {
	case PullPublic:
		return "public"
	case PullDenied:
		return "needs a login"
	case PullMissing:
		return "tag not found"
	}
	return "unknown"
}

// AnonymousPull asks image's registry, with no credential, whether the image's manifest can be
// read. It never sends a credential anywhere: it is how `grove doctor` tells a public image (no
// login needed) from a private one. A tag-less, digest-less reference means ":latest", as for
// Tart and docker. A token realm on another host or over plain http is not followed, and neither
// are redirects. client may be nil (a 10 second timeout).
func AnonymousPull(ctx context.Context, client *http.Client, image string) (PullAccess, error) {
	host, path, ok := SplitImage(image)
	if !ok {
		return PullUnknown, fmt.Errorf("%q has no explicit registry host", image)
	}
	reference := "latest"
	if at := strings.Index(image, "@"); at >= 0 {
		reference = image[at+1:]
	} else if i := strings.LastIndex(image, ":"); i >= 0 && !strings.Contains(image[i:], "/") {
		reference = image[i+1:]
	}
	if !digestPattern.MatchString(reference) && !tagPattern.MatchString(reference) {
		return PullUnknown, fmt.Errorf("%q: %q is not a tag or digest", image, reference)
	}

	base := http.Client{Timeout: 10 * time.Second}
	if client != nil {
		base = *client
	}
	base.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	manifestURL := "https://" + host + "/v2/" + path + "/manifests/" + url.PathEscape(reference)
	resp, err := head(ctx, &base, manifestURL, "")
	if err != nil {
		return PullUnknown, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		scheme, params := parseChallenge(resp.Header.Get("WWW-Authenticate"))
		if !strings.EqualFold(scheme, "bearer") {
			return PullDenied, nil // Basic (or nothing usable): only a login gets in
		}
		auth, access, err := anonymousToken(ctx, &base, host, path, params)
		if access != PullUnknown || err != nil {
			return access, err
		}
		if resp, err = head(ctx, &base, manifestURL, auth); err != nil {
			return PullUnknown, err
		}
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return PullPublic, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return PullDenied, nil
	case http.StatusNotFound:
		return PullMissing, nil
	}
	return PullUnknown, fmt.Errorf("registry %s answered %d for the manifest", host, resp.StatusCode)
}

// anonymousToken asks the challenge's realm for a pull token with no credential. A refusal
// (401/403) means the image needs a login; access is PullUnknown when a token came back.
func anonymousToken(ctx context.Context, client *http.Client, host, path string, params map[string]string) (auth string, access PullAccess, err error) {
	realm, err := url.Parse(params["realm"])
	if err != nil || realm.Scheme != "https" || !strings.EqualFold(realm.Host, host) {
		return "", PullUnknown, fmt.Errorf("registry %s sent a token realm outside itself", host)
	}
	query := realm.Query()
	if service := params["service"]; service != "" {
		query.Set("service", service)
	}
	scope := params["scope"]
	if scope == "" {
		scope = "repository:" + path + ":pull"
	}
	query.Set("scope", scope)
	realm.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return "", PullUnknown, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", PullUnknown, fmt.Errorf("registry token request failed: %w", scrubURLError(err))
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return "", PullDenied, nil
	default:
		return "", PullUnknown, fmt.Errorf("registry %s answered %d for an anonymous pull token", host, resp.StatusCode)
	}
	var body struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxTokenResponse)).Decode(&body); err != nil {
		return "", PullUnknown, fmt.Errorf("registry %s sent an unreadable token response", host)
	}
	token := body.Token
	if token == "" {
		token = body.AccessToken
	}
	if token == "" {
		return "", PullUnknown, fmt.Errorf("registry %s sent no token", host)
	}
	auth = "Bearer " + token
	return auth, PullUnknown, nil
}
