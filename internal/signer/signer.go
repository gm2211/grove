package signer

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Signer signs and uploads one app at a time.
type Signer struct {
	Apps   Apps
	Vault  Vault
	Ledger *Ledger
	Source Source
	Store  Store
	Run    Runner
	// Work holds one directory per run, deleted when it ends. Xcode is the developer directory.
	Work  string
	Xcode string
	// Sweep are directories emptied after every run: this user's temporary folder, where Xcode
	// leaves logs that hold tokens. Only ever directories that belong to the signer's own user.
	Sweep []string
	Log   *slog.Logger
	Now   func() time.Time

	mu sync.Mutex
}

// ErrBusy means another upload is running.
var ErrBusy = errors.New("signer: another upload is running; ask again when it has ended")

// Ship checks the job req names and, when it is its app's own build of a merged commit, signs and
// uploads it. A commit already uploaded is answered with that upload and nothing is done twice.
func (s *Signer) Ship(ctx context.Context, req Request) (Upload, error) {
	if err := req.validate(); err != nil {
		return Upload{}, err
	}
	app, ok := s.Apps.Find(req.App)
	if !ok {
		return Upload{}, fmt.Errorf("signer: %s is not on this Mac's list of apps", req.App)
	}
	if !s.mu.TryLock() {
		return Upload{}, ErrBusy
	}
	defer s.mu.Unlock()

	job, err := s.Source.Job(ctx, req.GroveToken, req.Job)
	if err != nil {
		return Upload{}, err
	}
	version, build, err := checkJob(app, req.Job, job)
	if err != nil {
		return Upload{}, err
	}
	commit := job.Request.Ref
	onBranch, err := s.Source.OnBranch(ctx, req.GitHubToken, app.Repo, app.Branch, commit)
	if err != nil {
		return Upload{}, err
	}
	if !onBranch {
		return Upload{}, fmt.Errorf("signer: commit %s is not on %s of %s", commit, app.Branch, app.Repo)
	}
	earlier, tried := s.Ledger.Find(app.Name, commit)
	if tried && earlier.State == Uploaded {
		return earlier, nil
	}
	key, err := s.Vault.Open(ctx)
	if err != nil {
		return Upload{}, err
	}

	defer s.sweep()
	if err := os.MkdirAll(s.Work, 0o700); err != nil {
		return Upload{}, err
	}
	dir, err := os.MkdirTemp(s.Work, "run-")
	if err != nil {
		return Upload{}, err
	}
	defer os.RemoveAll(dir)
	archive, info, err := s.fetch(ctx, app, req, dir, version, build)
	if err != nil {
		return Upload{}, err
	}

	up := Upload{App: app.Name, BundleID: app.BundleID, Version: info.Version, Build: info.Build, Commit: commit, Job: req.Job, State: Started, At: s.now()}
	there, err := s.Store.HasBuild(ctx, key, app, up.Version, up.Build)
	if err != nil {
		return Upload{}, err
	}
	if there {
		// Ours when an earlier run of this very build was cut short after Apple had it.
		if tried && earlier.Version == up.Version && earlier.Build == up.Build {
			up.State = Uploaded
			return up, s.Ledger.Put(up)
		}
		return Upload{}, fmt.Errorf("signer: App Store Connect already has %s %s (%s); use a higher build number", app.Name, up.Version, up.Build)
	}
	if err := s.Ledger.Put(up); err != nil {
		return Upload{}, err
	}
	if err := s.upload(ctx, app, key, dir, archive); err != nil {
		up.State, up.Error, up.At = Failed, err.Error(), s.now()
		return Upload{}, errors.Join(err, s.Ledger.Put(up))
	}
	up.State, up.At = Uploaded, s.now()
	return up, s.Ledger.Put(up)
}

// SetKey seals k and keeps it in place of the one before. Apple has to accept it for every listed
// app first, so a mistyped key never replaces one that works.
func (s *Signer) SetKey(ctx context.Context, k Key) error {
	sealed, err := s.Vault.Seal(ctx, k)
	if err != nil {
		return err
	}
	for _, app := range s.Apps.Apps {
		if _, err := s.Store.HasBuild(ctx, k, app, "0", "1"); err != nil {
			return err
		}
	}
	return writeFile(s.Vault.File, sealed)
}

// fetch copies the job's archive from grove into dir, unpacks and checks it.
func (s *Signer) fetch(ctx context.Context, app App, req Request, dir, version, build string) (string, bundleInfo, error) {
	packed := filepath.Join(dir, "archive.tar.gz")
	f, err := os.OpenFile(packed, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", bundleInfo{}, err
	}
	defer f.Close()
	if err := s.Source.Artifact(ctx, req.GroveToken, req.Job, app.Artifact, f); err != nil {
		return "", bundleInfo{}, err
	}
	if _, err := f.Seek(0, 0); err != nil {
		return "", bundleInfo{}, err
	}
	in := filepath.Join(dir, "in")
	if err := os.Mkdir(in, 0o700); err != nil {
		return "", bundleInfo{}, err
	}
	archive, err := unpack(f, in)
	if err != nil {
		return "", bundleInfo{}, err
	}
	info, err := checkArchive(ctx, s.Run, archive, app, version, build)
	return archive, info, err
}

// upload has xcodebuild sign archive with Apple's cloud-held certificate and upload it. Xcode sees
// a home and a keychain made for this run, so nothing it writes outlives the run, and the key is a
// file only while xcodebuild runs: it accepts no other form.
func (s *Signer) upload(ctx context.Context, app App, key Key, dir, archive string) error {
	home, tmp, out := filepath.Join(dir, "home"), filepath.Join(dir, "tmp"), filepath.Join(dir, "out")
	for _, d := range []string{home, filepath.Join(home, "Library", "Preferences"), tmp, out} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	env := []string{
		"HOME=" + home, "CFFIXED_USER_HOME=" + home, "TMPDIR=" + tmp + "/",
		"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "DEVELOPER_DIR=" + s.Xcode, "LANG=en_US.UTF-8",
	}
	if err := s.makeKeychain(ctx, env, filepath.Join(dir, "run.keychain-db")); err != nil {
		return err
	}
	opts := filepath.Join(dir, "ExportOptions.plist")
	if err := writeFile(opts, exportOptions(app)); err != nil {
		return err
	}
	p8 := filepath.Join(dir, "AuthKey_"+key.KeyID+".p8")
	if err := writeFile(p8, []byte(key.P8)); err != nil {
		return err
	}
	defer os.Remove(p8)
	_, err := s.Run.Run(ctx, Command{Name: "/usr/bin/xcodebuild", Dir: dir, Env: env, Args: []string{
		"-exportArchive", "-archivePath", archive, "-exportPath", out, "-exportOptionsPlist", opts,
		"-allowProvisioningUpdates",
		"-authenticationKeyPath", p8, "-authenticationKeyID", key.KeyID, "-authenticationKeyIssuerID", key.IssuerID,
	}})
	if err != nil {
		return fmt.Errorf("signer: sign and upload %s: %w", app.Name, err)
	}
	return nil
}

// makeKeychain gives the run a default keychain of its own. Its password is random, goes to
// `security` on stdin and is then forgotten; the keychain is deleted with the run.
func (s *Signer) makeKeychain(ctx context.Context, env []string, path string) error {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	if strings.ContainsAny(path, "\"\\\n") {
		return fmt.Errorf("signer: work directory %q has a character `security` can't take", path)
	}
	pw := hex.EncodeToString(b)
	script := fmt.Sprintf("create-keychain -p %s \"%s\"\nset-keychain-settings \"%s\"\nunlock-keychain -p %s \"%s\"\nlist-keychains -d user -s \"%s\" /Library/Keychains/System.keychain\ndefault-keychain -d user -s \"%s\"\n",
		pw, path, path, pw, path, path, path)
	if _, err := s.Run.Run(ctx, Command{Name: "/usr/bin/security", Args: []string{"-i"}, Env: env, Stdin: []byte(script)}); err != nil {
		return errors.New("signer: could not make the run's keychain") // the error may quote the script
	}
	// `security -i` goes on after a failed line, so ask what came of it.
	out, err := s.Run.Run(ctx, Command{Name: "/usr/bin/security", Args: []string{"default-keychain", "-d", "user"}, Env: env})
	if err != nil || !strings.Contains(out, filepath.Base(path)) {
		return errors.New("signer: the run's keychain did not become the default one")
	}
	return nil
}

func exportOptions(app App) []byte {
	var team bytes.Buffer
	_ = xml.EscapeText(&team, []byte(app.TeamID))
	return []byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>destination</key><string>upload</string>
  <key>method</key><string>app-store-connect</string>
  <key>signingStyle</key><string>automatic</string>
  <key>teamID</key><string>` + team.String() + `</string>
  <key>manageAppVersionAndBuildNumber</key><false/>
  <key>uploadSymbols</key><true/>
</dict>
</plist>
`)
}

// Clean deletes what a run that was cut short left behind. Call it before serving.
func (s *Signer) Clean() error {
	s.sweep()
	return empty(s.Work)
}

func (s *Signer) sweep() {
	for _, d := range s.Sweep {
		if err := empty(d); err != nil && s.Log != nil {
			s.Log.Error("signer: could not empty a temporary folder", "dir", d, "err", err)
		}
	}
}

// empty deletes everything in dir, not dir itself.
func empty(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	errs := []error{err}
	for _, e := range entries {
		errs = append(errs, os.RemoveAll(filepath.Join(dir, e.Name())))
	}
	return errors.Join(errs...)
}

func (s *Signer) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now().UTC()
}

// writeFile writes a 0600 file in one step: no reader sees half of it.
func writeFile(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".new-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
