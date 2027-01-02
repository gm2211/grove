package signer

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// Store answers the one question the signer asks App Store Connect itself: is this build already
// there?
type Store interface {
	HasBuild(ctx context.Context, k Key, app App, version, build string) (bool, error)
}

// AppStoreConnect is the real Store.
type AppStoreConnect struct {
	Base string // "" means Apple's
	HTTP *http.Client
	Now  func() time.Time
}

const appleAPI = "https://api.appstoreconnect.apple.com"

// token signs a request token that lasts five minutes.
func token(k Key, now time.Time) (string, error) {
	priv, err := k.private()
	if err != nil {
		return "", err
	}
	part := func(v any) (string, error) {
		b, err := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b), err
	}
	head, err := part(map[string]string{"alg": "ES256", "kid": k.KeyID, "typ": "JWT"})
	if err != nil {
		return "", err
	}
	body, err := part(map[string]any{"iss": k.IssuerID, "iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(), "aud": "appstoreconnect-v1"})
	if err != nil {
		return "", err
	}
	signed := head + "." + body
	sum := sha256.Sum256([]byte(signed))
	r, s, err := ecdsa.Sign(rand.Reader, priv, sum[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signed + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// HasBuild implements Store.
func (a AppStoreConnect) HasBuild(ctx context.Context, k Key, app App, version, build string) (bool, error) {
	apps, err := a.ids(ctx, k, "/v1/apps", url.Values{"filter[bundleId]": {app.BundleID}, "fields[apps]": {"bundleId"}, "limit": {"200"}}, app.BundleID)
	if err != nil {
		return false, err
	}
	if len(apps) != 1 {
		return false, fmt.Errorf("signer: App Store Connect has no app %s this key can see", app.BundleID)
	}
	platform := "IOS"
	if app.Platform == MacOS {
		platform = "MAC_OS"
	}
	builds, err := a.ids(ctx, k, "/v1/builds", url.Values{
		"filter[app]":                        {apps[0]},
		"filter[version]":                    {build},
		"filter[preReleaseVersion.version]":  {version},
		"filter[preReleaseVersion.platform]": {platform},
		"fields[builds]":                     {"version"},
		"limit":                              {"1"},
	}, "")
	return len(builds) > 0, err
}

// ids lists the ids of a collection, only of the entries with bundle id bundle when it is set:
// Apple's filter also matches ids that merely start with it.
func (a AppStoreConnect) ids(ctx context.Context, k Key, path string, q url.Values, bundle string) ([]string, error) {
	now, client, base := time.Now, a.HTTP, a.Base
	if a.Now != nil {
		now = a.Now
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	if base == "" {
		base = appleAPI
	}
	tok, err := token(k, now())
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("signer: ask App Store Connect: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("signer: App Store Connect answered %s", resp.Status)
	}
	var page struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				BundleID string `json:"bundleId"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&page); err != nil {
		return nil, fmt.Errorf("signer: read App Store Connect's answer: %w", err)
	}
	var ids []string
	for _, d := range page.Data {
		if bundle == "" || d.Attributes.BundleID == bundle {
			ids = append(ids, d.ID)
		}
	}
	return ids, nil
}
