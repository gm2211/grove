package install

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Tart normally comes from Homebrew. A worker that runs as its own user on a Mac whose Homebrew
// belongs to an admin cannot install into it (and should not depend on it), so grove can instead
// install Tart's pinned release tarball under the user's own ~/.local: the bundle in
// lib/grove/tart.app, linked from bin/tart. Whichever way Tart got there, tartHeadlessStep makes
// its background-only copy from the genuine bundle (see findTartSource).

// groveManagedTartApp is where grove extracts the release tarball's tart.app.
func groveManagedTartApp(opts Options) string {
	return filepath.Join(opts.homeDir(), ".local", "lib", "grove", "tart.app")
}

func groveManagedTartExecutable(opts Options) string {
	return filepath.Join(groveManagedTartApp(opts), "Contents", "MacOS", "tart")
}

// groveManagedTartLink is the `tart` on the user's PATH that points into the managed bundle.
func groveManagedTartLink(opts Options) string { return filepath.Join(orchardBinDir(opts), "tart") }

// tartUsable reports whether there is a tart at all: one on PATH, or grove's own install.
func tartUsable(opts Options) bool {
	return onPath(opts.lookPath(), "tart") || isRegularFile(groveManagedTartExecutable(opts))
}

// outdatedManagedTart reports whether the tart in effect (installedTartSource) is grove's own bundle
// and it is older than TartVersion, or its version can't be read. Homebrew's tart, and any other,
// is not grove's to upgrade. A newer one is never downgraded.
func outdatedManagedTart(ctx context.Context, r Runner, opts Options) bool {
	managed := groveManagedTartApp(opts)
	if !isDir(managed) {
		return false
	}
	src, err := installedTartSource(ctx, r, opts, false)
	if src.App != resolvedPath(managed) {
		return false
	}
	older, ok := tartOlderThanPinned(src.Version)
	return err != nil || !ok || older
}

// tartOlderThanPinned compares a Tart version with TartVersion, number by number (2.9 is older than
// 2.41). ok is false when version isn't dot-separated numbers.
func tartOlderThanPinned(version string) (older, ok bool) {
	have := strings.Split(version, ".")
	want := strings.Split(TartVersion, ".")
	diff := 0
	for i := 0; i < max(len(have), len(want)); i++ {
		var h, w int
		var err error
		if i < len(have) {
			if h, err = strconv.Atoi(have[i]); err != nil {
				return false, false
			}
		}
		if i < len(want) {
			w, _ = strconv.Atoi(want[i])
		}
		if diff == 0 {
			diff = cmp.Compare(h, w)
		}
	}
	return diff < 0, true
}

// tartCommand is the `tart` grove runs for its own registry login: the one on PATH, else grove's
// managed link, else the managed bundle's executable, by absolute path. A shell with a bare PATH
// (ssh, `su - user`, launchd) doesn't have ~/.local/bin, which is where grove installs its own.
func tartCommand(opts Options) string {
	if onPath(opts.lookPath(), "tart") {
		return "tart"
	}
	for _, p := range []string{groveManagedTartLink(opts), groveManagedTartExecutable(opts)} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return "tart"
}

// tartBrewInstallPending reports whether the plan still has to install Tart through the
// openai/tools tap: Tart is missing and Homebrew is usable by this user. When Homebrew is another
// user's, the `tart` step installs the release tarball instead and the tap needs no trust.
func tartBrewInstallPending(ctx context.Context, r Runner, opts Options) bool {
	if tartUsable(opts) {
		return false
	}
	_, _, _, foreign := brewForeignOwner(ctx, r)
	return !foreign
}

func tartStep(r Runner, opts Options, out io.Writer) Step {
	return Step{
		Name: "tart",
		Description: fmt.Sprintf("Install Tart (`brew install openai/tools/tart`, falling back to `brew install cirruslabs/cli/tart` if that tap doesn't have it). If Homebrew belongs to another user, install Tart %s from its release tarball instead (pinned SHA-256; bundle id, signature and team checked) into %s, linked at %s. That copy of grove's is reinstalled when it is older than the pinned release; Homebrew's Tart is left to `brew upgrade`.",
			TartVersion, groveManagedTartApp(opts), groveManagedTartLink(opts)),
		Check: func(ctx context.Context) (bool, error) {
			return tartUsable(opts) && !outdatedManagedTart(ctx, r, opts), nil
		},
		Apply: func(ctx context.Context) error {
			if tartUsable(opts) && outdatedManagedTart(ctx, r, opts) {
				return installTartFromRelease(ctx, r, opts, out)
			}
			if _, _, _, foreign := brewForeignOwner(ctx, r); foreign {
				return installTartFromRelease(ctx, r, opts, out)
			}
			// Cirrus Labs joined OpenAI; the canonical tap moved to openai/homebrew-tools
			// (openai/tools/tart), trusted by the "brew-trust:openai/tools" step above. Fall
			// back to the original cirruslabs/cli/tart tap only if the new one fails, in case
			// a host's brew hasn't picked up the move yet — trusting that fallback tap only
			// when it's actually needed, rather than unconditionally on every install.
			if _, _, err := r.Run(ctx, "brew", "install", "openai/tools/tart"); err == nil {
				return nil
			}
			if err := trustTap(ctx, r, tapCirruslabsCLI, out); err != nil {
				return err
			}
			_, _, err := r.Run(ctx, "brew", "install", "cirruslabs/cli/tart")
			return err
		},
	}
}

// installTartFromRelease fetches the pinned tarball, extracts its tart.app next to the final
// location, verifies it is the genuine signed bundle, and only then swaps it in and links it.
func installTartFromRelease(ctx context.Context, r Runner, opts Options, out io.Writer) error {
	d, err := tartDownload(opts)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "        Installing Tart %s from its release tarball.\n", TartVersion)
	staged, err := fetchVerified(ctx, r, opts, d)
	if err != nil {
		return err
	}
	dest := groveManagedTartApp(opts)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	extract := dest + ".extract"
	_ = os.RemoveAll(extract)
	if err := os.MkdirAll(extract, 0o755); err != nil {
		return err
	}
	defer os.RemoveAll(extract)
	if _, _, err := r.Run(ctx, "/usr/bin/tar", "-xzf", staged, "-C", extract, "tart.app"); err != nil {
		return fmt.Errorf("extract %s: %w", d.File, err)
	}
	fresh := filepath.Join(extract, "tart.app")
	if _, err := inspectTartApp(ctx, r, fresh, true); err != nil {
		return err
	}
	old := dest + ".old"
	_ = os.RemoveAll(old)
	if _, err := os.Lstat(dest); err == nil {
		if err := os.Rename(dest, old); err != nil {
			return err
		}
	}
	if err := os.Rename(fresh, dest); err != nil {
		_ = os.Rename(old, dest)
		return fmt.Errorf("install Tart: %w", err)
	}
	_ = os.RemoveAll(old)
	return linkManagedTart(opts)
}

// linkManagedTart points ~/.local/bin/tart at the managed bundle's executable. It replaces its own
// earlier link, never a file or link it did not make.
func linkManagedTart(opts Options) error {
	link := groveManagedTartLink(opts)
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		return err
	}
	if info, err := os.Lstat(link); err == nil {
		if info.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("%s exists and is not a link; move it aside so grove can link Tart there", link)
		}
		if err := os.Remove(link); err != nil {
			return err
		}
	}
	return os.Symlink(groveManagedTartExecutable(opts), link)
}

func isDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func resolvedPath(p string) string {
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	return p
}

func isRegularFile(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.Mode().IsRegular()
}
