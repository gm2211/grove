// Package signer is the Grove signer: the one process that holds the App Store Connect key. It
// runs on the control plane's Mac as its own macOS user. A caller names an app and the Grove job
// that built it; the signer itself fetches the job and its archive from grove, checks them against
// a list of apps only root can change, and has Apple's own tools sign and upload the archive. Jobs,
// agents and `grove serve` can ask for an upload; none of them can read the key. Design and
// limits: docs/SIGNER.md.
//
// What may be signed is decided here and nowhere else, so it depends on no other grove package.
package signer

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strings"
)

// Platform is the kind of app, which fixes how the archive is laid out.
type Platform string

const (
	IOS   Platform = "ios"
	MacOS Platform = "macos"
)

// App is one entry of the app list: an app the signer may ship, and where it must come from.
type App struct {
	// Name is what a request calls the app, e.g. "skim-ios".
	Name     string   `json:"name"`
	Platform Platform `json:"platform"`
	// BundleID is the app's own id. Everything nested in it (extensions) must be under it.
	BundleID string `json:"bundleId"`
	TeamID   string `json:"teamId"`
	// Repo and Branch say whose code it must be: the build's commit has to be on Branch of Repo.
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
	// Build is the exact script the Grove job must have run. {build} stands for the build number
	// (required) and {version} for the version. Artifact is the file under ./artifacts the job must
	// have left: a gzipped tar holding one .xcarchive.
	Build    string `json:"build"`
	Artifact string `json:"artifact"`
}

// Apps is the app list.
type Apps struct {
	Version int   `json:"version"`
	Apps    []App `json:"apps"`
}

const appsVersion = 1

var (
	nameRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	bundleRe   = regexp.MustCompile(`^[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+$`)
	teamRe     = regexp.MustCompile(`^[A-Z0-9]{10}$`)
	repoRe     = regexp.MustCompile(`^https://github\.com/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	branchRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./-]{0,127}$`)
	artifactRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*\.tar\.gz$`)
	versionRe  = regexp.MustCompile(`^[0-9]{1,9}(\.[0-9]{1,9}){0,2}$`)
	buildRe    = regexp.MustCompile(`^[1-9][0-9]{0,8}$`)
	jobRe      = regexp.MustCompile(`^[0-9a-f]{16}$`)
	commitRe   = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// ParseApps reads an app list strictly: an unknown field or a second app of the same name is an
// error, so a typo never widens what may be signed.
func ParseApps(b []byte) (Apps, error) {
	var a Apps
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&a); err != nil {
		return Apps{}, fmt.Errorf("signer: app list: %w", err)
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return Apps{}, errors.New("signer: app list: something follows the list")
	}
	if a.Version != appsVersion {
		return Apps{}, fmt.Errorf("signer: app list version %d, this grove reads %d", a.Version, appsVersion)
	}
	seen := map[string]bool{}
	for _, app := range a.Apps {
		if err := app.validate(); err != nil {
			return Apps{}, err
		}
		if seen[app.Name] {
			return Apps{}, fmt.Errorf("signer: app %s is listed twice", app.Name)
		}
		seen[app.Name] = true
	}
	return a, nil
}

// Find returns the app called name.
func (a Apps) Find(name string) (App, bool) {
	for _, app := range a.Apps {
		if app.Name == name {
			return app, true
		}
	}
	return App{}, false
}

func (a App) validate() error {
	bad := func(field, value string) error {
		return fmt.Errorf("signer: app %q: %s %q is not valid", a.Name, field, value)
	}
	switch {
	case !nameRe.MatchString(a.Name):
		return bad("name", a.Name)
	case a.Platform != IOS && a.Platform != MacOS:
		return bad("platform", string(a.Platform))
	case !bundleRe.MatchString(a.BundleID):
		return bad("bundleId", a.BundleID)
	case !teamRe.MatchString(a.TeamID):
		return bad("teamId", a.TeamID)
	case !repoRe.MatchString(a.Repo) || strings.HasSuffix(a.Repo, ".git"):
		return bad("repo", a.Repo)
	case !branchRe.MatchString(a.Branch) || strings.Contains(a.Branch, ".."):
		return bad("branch", a.Branch)
	case strings.TrimSpace(a.Build) == "" || len(a.Build) > 512 || strings.ContainsAny(a.Build, "\n\r\x00"):
		return bad("build", a.Build)
	case strings.Count(a.Build, "{build}") != 1 || strings.Count(a.Build, "{version}") > 1:
		return bad("build (it needs {build} once, and {version} at most once)", a.Build)
	case !artifactRe.MatchString(a.Artifact):
		return bad("artifact", a.Artifact)
	}
	return nil
}

// Script is the job script that builds version and build. version may be "" when Build doesn't
// name it.
func (a App) Script(version, build string) (string, error) {
	if !buildRe.MatchString(build) {
		return "", fmt.Errorf("signer: build number %q is not valid", build)
	}
	if strings.Contains(a.Build, "{version}") != (version != "") {
		return "", fmt.Errorf("signer: %s's build script %s a version", a.Name, map[bool]string{true: "takes no", false: "needs"}[version != ""])
	}
	if version != "" && !versionRe.MatchString(version) {
		return "", fmt.Errorf("signer: version %q is not valid", version)
	}
	return strings.NewReplacer("{build}", build, "{version}", version).Replace(a.Build), nil
}

// matchScript reads the version ("" when Build doesn't name it) and build number back out of a
// job's script, which must otherwise be Build to the letter.
func (a App) matchScript(script string) (version, build string, ok bool) {
	p := regexp.QuoteMeta(a.Build)
	p = strings.Replace(p, regexp.QuoteMeta("{build}"), `(?P<build>[1-9][0-9]{0,8})`, 1)
	p = strings.Replace(p, regexp.QuoteMeta("{version}"), `(?P<version>[0-9]{1,9}(?:\.[0-9]{1,9}){0,2})`, 1)
	re := regexp.MustCompile(`\A` + p + `\z`)
	m := re.FindStringSubmatch(script)
	if m == nil {
		return "", "", false
	}
	if i := re.SubexpIndex("version"); i > 0 {
		version = m[i]
	}
	return version, m[re.SubexpIndex("build")], true
}

// Request asks for the app a job built to be signed and uploaded. The two tokens are the caller's
// own, used for this request and never kept: the signer reads the job and its archive from grove
// with one, and asks GitHub whether the commit is on the app's branch with the other.
type Request struct {
	App         string `json:"app"`
	Job         string `json:"job"`
	GroveToken  string `json:"groveToken"`
	GitHubToken string `json:"githubToken,omitempty"`
}

func (r Request) validate() error {
	if !nameRe.MatchString(r.App) {
		return fmt.Errorf("signer: app %q is not valid", r.App)
	}
	if !jobRe.MatchString(r.Job) {
		return fmt.Errorf("signer: job %q is not valid", r.Job)
	}
	for _, t := range []string{r.GroveToken, r.GitHubToken} {
		if strings.ContainsAny(t, " \t\r\n") || len(t) > 4096 {
			return errors.New("signer: a token is not valid")
		}
	}
	return nil
}

// Config is the signer's own configuration, written once by root (grove doctor --fix).
type Config struct {
	Version int `json:"version"`
	// Grove is the control plane whose job records and files count.
	Grove string `json:"grove"`
	// Clients are the uids that may connect to the signer's socket.
	Clients []uint32 `json:"clients"`
	Apps    Apps     `json:"apps"`
}

// ParseConfig reads a Config strictly.
func ParseConfig(b []byte) (Config, error) {
	var c Config
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		return Config{}, fmt.Errorf("signer: config: %w", err)
	}
	u, err := url.Parse(c.Grove)
	if c.Version != 1 || err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || strings.Trim(u.Path, "/") != "" {
		return Config{}, errors.New("signer: config: not a version 1 config with grove's URL")
	}
	c.Grove = strings.TrimRight(c.Grove, "/")
	list, err := json.Marshal(c.Apps)
	if err != nil {
		return Config{}, err
	}
	c.Apps, err = ParseApps(list)
	return c, err
}
