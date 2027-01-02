package install

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/gm2211/grove/internal/provenance"
)

// Pinned third-party downloads. grove never installs a "latest" binary it fetched with curl: each
// artifact is fetched at an explicit version, its SHA-256 is compared against the value embedded
// here, and only a match is installed. A mismatch deletes the download and fails the step.
//
// To bump a pin, change the version and every per-platform hash in the same commit:
//   - Nomad: https://releases.hashicorp.com/nomad/<v>/nomad_<v>_SHA256SUMS (the *.zip lines).
//   - Tart: the release's tart.tar.gz (github.com/openai/tart, Cirrus Labs' successor repo):
//     `shasum -a 256 tart.tar.gz`, or the release's tart_<v>_checksums.txt. Tart runs on Apple
//     silicon only, so there is one platform.
//   - Homebrew installer: the commit of github.com/Homebrew/install and `sha256sum install.sh`
//     at that commit (Homebrew/install publishes no tags).
const (
	// NomadVersion matches the upstream release the worker images' patched Nomad
	// (2.0.7+grove.1, see docs/IMAGES.md) is built from. Servers must not be older than clients.
	NomadVersion = "2.0.7"
	// TartVersion is the Tart release grove installs itself when Homebrew cannot (a worker user on
	// an admin's Homebrew); with Homebrew, `brew install` picks the version.
	TartVersion = "2.41.1"
	// HomebrewInstallCommit pins Homebrew's installer script (instead of its HEAD branch).
	HomebrewInstallCommit = "35da6871c4be7d7fdab2fd505fb7fa667926a2a5"
	// HomebrewInstallSHA256 is install.sh's digest at HomebrewInstallCommit.
	HomebrewInstallSHA256 = "5f333bbe53bc490e51e7ccb1df8779b3dd6ee73a1a7379efda216edb08ccb148"
	// OrchardForkCommit pins the github.com/gm2211/orchard commit the control plane and workers
	// build their Orchard from, so a push to the fork's main reaches neither until this pin moves.
	// It must carry the guest password fallback on every login path (gm2211/orchard#7, #8), the
	// controller's --host-dir-policies (#15) and the guest agent transport without "tart exec",
	// whose connection breaks 10 to 30 MB into a copy (#16): a private job's bundle is 30 MB.
	// grove's release workflow reads this constant to build the Orchard assets it attaches to every
	// release (orchardAssetName), so bumping the pin here is the whole change.
	OrchardForkCommit = "18ff488467b0b3d978e4ec9c312acb3da1afc932"
)

// nomadZipSHA256 is the SHA-256 of nomad_<NomadVersion>_<os>_<arch>.zip, keyed "os/arch".
var nomadZipSHA256 = map[string]string{
	"darwin/amd64": "085a1c11cd2de2e5be490cbcc4213b1faaa0af45a4e121a55b2340dcef0d6286",
	"darwin/arm64": "4ada34db43f8b75c80c4e09ce50f4753e661bcb4a3745f415dd4aa7d01483e58",
	"linux/amd64":  "4c9b8a0850d6fd9caadbbab09b3e6fdf8b77aa777729543c70c61b85acca68c1",
	"linux/arm64":  "19708097585efe0d60234f300b62892fa776ff93ca6ba5fb918360cbd118b71e",
}

// tartTarballSHA256 is the SHA-256 of the tart.tar.gz of TartVersion, keyed "os/arch".
var tartTarballSHA256 = map[string]string{
	"darwin/arm64": "e680a734febccfce7d4e910c1f7f13fc3b00f19a181c945e2d746de3214c32c2",
}

// pinnedDownload is one fetch-verify unit: a URL and the digest its bytes must have.
type pinnedDownload struct {
	URL    string
	SHA256 string
	// File is the staging file name under downloadDir.
	File string
}

func platformKey(opts Options) string { return opts.goos() + "/" + opts.goarch() }

func pinnedFor(table map[string]string, what string, opts Options) (string, error) {
	sum, ok := table[platformKey(opts)]
	if !ok {
		return "", fmt.Errorf("no pinned %s checksum for %s; refusing to install an unverified binary", what, platformKey(opts))
	}
	return sum, nil
}

func nomadDownload(opts Options) (pinnedDownload, error) {
	sum, err := pinnedFor(nomadZipSHA256, "Nomad "+NomadVersion, opts)
	if err != nil {
		return pinnedDownload{}, err
	}
	file := fmt.Sprintf("nomad_%s_%s_%s.zip", NomadVersion, opts.goos(), opts.goarch())
	return pinnedDownload{
		URL:    fmt.Sprintf("https://releases.hashicorp.com/nomad/%s/%s", NomadVersion, file),
		SHA256: sum,
		File:   file,
	}, nil
}

func tartDownload(opts Options) (pinnedDownload, error) {
	sum, err := pinnedFor(tartTarballSHA256, "Tart "+TartVersion, opts)
	if err != nil {
		return pinnedDownload{}, err
	}
	return pinnedDownload{
		URL:    "https://github.com/openai/tart/releases/download/" + TartVersion + "/tart.tar.gz",
		SHA256: sum,
		File:   "tart-" + TartVersion + ".tar.gz",
	}, nil
}

func homebrewInstallerDownload() pinnedDownload {
	return pinnedDownload{
		URL:    "https://raw.githubusercontent.com/Homebrew/install/" + HomebrewInstallCommit + "/install.sh",
		SHA256: HomebrewInstallSHA256,
		File:   "homebrew-install-" + HomebrewInstallCommit[:12] + ".sh",
	}
}

// downloadDir is where pinned artifacts are staged before verification. Deterministic (under the
// user's home, not os.TempDir) so a planner test can script the hash command for an exact path.
func downloadDir(opts Options) string {
	return filepath.Join(opts.homeDir(), ".cache", "grove", "downloads")
}

// sha256Command is the host tool that prints "<hex>  <file>": shasum ships with macOS,
// sha256sum with every coreutils Linux.
func sha256Command(opts Options, path string) (string, []string) {
	if opts.goos() == "darwin" {
		return "shasum", []string{"-a", "256", path}
	}
	return "sha256sum", []string{path}
}

// fetchVerified downloads d into downloadDir, hashes it through r, and returns the staged path
// only when the digest matches d.SHA256. On a mismatch (or an unreadable hash) the staged file is
// removed and an error returned: nothing is ever installed from an unverified download.
func fetchVerified(ctx context.Context, r Runner, opts Options, d pinnedDownload) (string, error) {
	dir := downloadDir(opts)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	staged := filepath.Join(dir, d.File)
	if _, _, err := r.Run(ctx, "curl", "-fsSL", "--proto", "=https", "--tlsv1.2", "-o", staged, d.URL); err != nil {
		return "", fmt.Errorf("download %s: %w", d.URL, err)
	}
	if err := verifySHA256(ctx, r, opts, staged, d.SHA256); err != nil {
		_, _, _ = r.Run(ctx, "rm", "-f", staged)
		return "", fmt.Errorf("verify %s: %w", d.URL, err)
	}
	return staged, nil
}

// verifySHA256 hashes path through r and compares it with want (lower-case hex).
func verifySHA256(ctx context.Context, r Runner, opts Options, path, want string) error {
	name, args := sha256Command(opts, path)
	stdout, _, err := r.Run(ctx, name, args...)
	if err != nil {
		return fmt.Errorf("hash: %w", err)
	}
	fields := strings.Fields(stdout)
	if len(fields) == 0 {
		return fmt.Errorf("checksum mismatch: %s printed no digest", name)
	}
	if got := strings.ToLower(fields[0]); got != want {
		return fmt.Errorf("checksum mismatch: got sha256 %s, want %s", got, want)
	}
	return nil
}

// orchardAssetName is the release asset holding the Orchard fork built at OrchardForkCommit for
// opts' platform: a tar.gz with a single `orchard` file. .github/workflows/release.yml builds it.
func orchardAssetName(opts Options) string {
	return fmt.Sprintf("orchard_%s_%s.tar.gz", opts.goos(), opts.goarch())
}

// groveReleaseURL is where grove's own release assets live. The version is grove's own, so an
// installer only ever fetches the Orchard that same release was built to carry.
func groveReleaseURL(opts Options, file string) string {
	return "https://github.com/gm2211/grove/releases/download/v" + strings.TrimPrefix(opts.GroveVersion, "v") + "/" + file
}

// hasReleaseVersion reports whether grove is a tagged build whose release could hold assets.
func hasReleaseVersion(opts Options) bool {
	v := strings.TrimPrefix(opts.GroveVersion, "v")
	return v != "" && v != "dev" && !strings.Contains(v, "-next")
}

// releaseDownload resolves one asset of grove's opts.GroveVersion release and its expected digest
// from that release's checksums.txt.
func releaseDownload(ctx context.Context, r Runner, opts Options, asset string) (pinnedDownload, error) {
	sums, _, err := r.Run(ctx, "curl", "-fsSL", "--proto", "=https", "--tlsv1.2", groveReleaseURL(opts, "checksums.txt"))
	if err != nil {
		return pinnedDownload{}, fmt.Errorf("fetch release checksums: %w", err)
	}
	for _, line := range strings.Split(sums, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == asset {
			sum := strings.ToLower(fields[0])
			if len(sum) != 64 {
				return pinnedDownload{}, fmt.Errorf("release checksums.txt has a malformed digest for %s", asset)
			}
			return pinnedDownload{URL: groveReleaseURL(opts, asset), SHA256: sum, File: "grove-" + opts.GroveVersion + "-" + asset}, nil
		}
	}
	return pinnedDownload{}, fmt.Errorf("release checksums.txt lists no %s", asset)
}

// fetchReleaseAsset downloads one asset of grove's opts.GroveVersion release and returns the
// staged path only when two independent things hold: its SHA-256 is the one that release's
// checksums.txt gives, and GitHub holds a build provenance attestation for that digest showing
// grove's release workflow built it (verifyReleaseProvenance). The checksum alone proves nothing
// about who made the release: checksums.txt is one more file in it.
func fetchReleaseAsset(ctx context.Context, r Runner, opts Options, asset string) (string, pinnedDownload, error) {
	d, err := releaseDownload(ctx, r, opts, asset)
	if err != nil {
		return "", d, err
	}
	staged, err := fetchVerified(ctx, r, opts, d)
	if err != nil {
		return "", d, err
	}
	if err := verifyReleaseProvenance(ctx, r, opts, d.SHA256); err != nil {
		_, _, _ = r.Run(ctx, "rm", "-f", staged)
		return "", d, fmt.Errorf("verify %s: %w", d.URL, err)
	}
	return staged, d, nil
}

// githubAPI fetches a GitHub REST API URL through r, like every other download: HTTPS only, and
// no token, since everything grove asks about is public.
func githubAPI(ctx context.Context, r Runner, url string) (string, error) {
	stdout, _, err := r.Run(ctx, "curl", "-fsSL", "--proto", "=https", "--tlsv1.2",
		"-H", "Accept: application/vnd.github+json", url)
	return stdout, err
}

// verifyReleaseProvenance checks that the release asset with this SHA-256 was built by grove's
// release workflow for the opts.GroveVersion release, and fails closed: no attestation, one that
// does not verify, or a GitHub that cannot be asked all refuse the asset.
//
// A release that workflow built from a hand-pushed tag (a new minor or major version) ran the
// release.yml of the tagged commit, and a tag can be pushed on any commit, so that commit must
// also be on main. A release autorelease.yml cut ran main's own workflow on main's tip.
func verifyReleaseProvenance(ctx context.Context, r Runner, opts Options, sha256hex string) error {
	verify := opts.provenanceVerify
	if verify == nil {
		verify = provenance.Verify
	}
	attestations, err := githubAPI(ctx, r, provenance.AttestationsURL(sha256hex))
	if err != nil {
		return fmt.Errorf("fetch the build attestation (grove installs no release it cannot trace to its release workflow): %w", err)
	}
	res, err := verify([]byte(attestations), sha256hex, opts.GroveVersion)
	if err != nil {
		return err
	}
	if !res.NeedsAncestryCheck() {
		return nil
	}
	compare, err := githubAPI(ctx, r, provenance.AncestryURL(res.Commit))
	if err != nil {
		return fmt.Errorf("check that the released commit %s is on main: %w", res.Commit, err)
	}
	onMain, err := provenance.OnMain([]byte(compare))
	if err != nil {
		return err
	}
	if !onMain {
		return fmt.Errorf("provenance: the release was built from commit %s (%s), which is not on main; refusing it", res.Commit, res.Ref)
	}
	return nil
}
