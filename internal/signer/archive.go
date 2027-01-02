package signer

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Limits on an unpacked archive. Its bytes come from a job.
const (
	maxArchiveBytes   = 512 << 20 // packed; also what grove keeps of one job's artifacts
	maxUnpackedBytes  = 4 << 30
	maxArchiveEntries = 100_000
)

// unpack extracts a gzipped tar into dir, which must be new and empty, and returns the one
// .xcarchive in it. Every write goes through an os.Root, so no name or link can leave dir; only
// directories, regular files and symlinks that stay inside dir are accepted.
func unpack(r io.Reader, dir string) (string, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return "", fmt.Errorf("signer: archive: %w", err)
	}
	defer gz.Close()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	t := tar.NewReader(gz)
	var total int64
	var links [][2]string
	tops := map[string]bool{}
	for n := 0; ; n++ {
		h, err := t.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("signer: archive: %w", err)
		}
		if n >= maxArchiveEntries {
			return "", fmt.Errorf("signer: archive holds more than %d files", maxArchiveEntries)
		}
		name := path.Clean(strings.TrimPrefix(h.Name, "./"))
		if name == "." {
			continue
		}
		if !filepath.IsLocal(name) || strings.ContainsAny(name, "\\\x00") {
			return "", fmt.Errorf("signer: archive names %q, outside itself", h.Name)
		}
		if strings.HasPrefix(path.Base(name), "._") {
			continue // macOS's tar keeps a file's extended attributes beside it, in a file so named
		}
		top, _, _ := strings.Cut(name, "/")
		tops[top] = true
		if h.Typeflag != tar.TypeDir {
			if err := root.MkdirAll(path.Dir(name), 0o700); err != nil {
				return "", err
			}
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0o700); err != nil {
				return "", err
			}
		case tar.TypeReg:
			total += h.Size
			if h.Size < 0 || total > maxUnpackedBytes {
				return "", fmt.Errorf("signer: archive unpacks to more than %d bytes", int64(maxUnpackedBytes))
			}
			mode := fs.FileMode(0o600)
			if h.Mode&0o100 != 0 {
				mode = 0o700
			}
			f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
			if err != nil {
				return "", err
			}
			_, err = io.Copy(f, t)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return "", err
			}
		case tar.TypeSymlink:
			if path.IsAbs(h.Linkname) || !filepath.IsLocal(path.Join(path.Dir(name), h.Linkname)) {
				return "", fmt.Errorf("signer: archive link %q points outside it", h.Name)
			}
			links = append(links, [2]string{h.Linkname, name})
		default:
			return "", fmt.Errorf("signer: archive entry %q is not a file, directory or link", h.Name)
		}
	}
	// Links last, so no file is ever written through one. Each must lead to something inside dir.
	for _, l := range links {
		if err := root.Symlink(l[0], l[1]); err != nil {
			return "", err
		}
	}
	for _, l := range links {
		if _, err := root.Stat(l[1]); err != nil {
			return "", fmt.Errorf("signer: archive link %q leads nowhere inside it", l[1])
		}
	}
	if len(tops) != 1 {
		return "", errors.New("signer: the tar must hold exactly one .xcarchive")
	}
	for top := range tops {
		if !strings.HasSuffix(top, ".xcarchive") {
			return "", fmt.Errorf("signer: the tar holds %q, not an .xcarchive", top)
		}
		return filepath.Join(dir, top), nil
	}
	panic("unreachable")
}

// bundleInfo is what the signer reads from an Info.plist.
type bundleInfo struct{ ID, Version, Build string }

// checkArchive refuses an archive that isn't app at build (and version, when the job's script named
// one): exactly one
// app under Products/Applications, its ids the listed one, and every bundle nested in it that has
// an app id of its own (an extension, a watch app) under that id. It returns what the app says it is.
func checkArchive(ctx context.Context, run Runner, archive string, app App, version, build string) (bundleInfo, error) {
	products, err := os.ReadDir(filepath.Join(archive, "Products"))
	if err != nil {
		return bundleInfo{}, fmt.Errorf("signer: the archive has no Products: %w", err)
	}
	if len(products) != 1 || products[0].Name() != "Applications" {
		return bundleInfo{}, errors.New("signer: the archive's Products must hold Applications and nothing else")
	}
	dir := filepath.Join(archive, "Products", "Applications")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return bundleInfo{}, err
	}
	if len(entries) != 1 || !entries[0].IsDir() || !strings.HasSuffix(entries[0].Name(), ".app") {
		return bundleInfo{}, errors.New("signer: the archive must hold exactly one app")
	}
	bundle := filepath.Join(dir, entries[0].Name())
	info, err := readInfo(ctx, run, infoPath(bundle, app.Platform))
	if err != nil {
		return bundleInfo{}, err
	}
	if info.ID != app.BundleID {
		return bundleInfo{}, fmt.Errorf("signer: the archive is %s, but %s must be %s", info.ID, app.Name, app.BundleID)
	}
	if !versionRe.MatchString(info.Version) || info.Build != build || (version != "" && info.Version != version) {
		return bundleInfo{}, fmt.Errorf("signer: the archive is %s (%s), but the job was to build %s (%s)", info.Version, info.Build, version, build)
	}
	err = filepath.WalkDir(bundle, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == bundle {
			return err
		}
		if ext := filepath.Ext(p); ext != ".app" && ext != ".appex" && ext != ".xpc" {
			return nil
		}
		if !d.IsDir() {
			return fmt.Errorf("signer: %s inside the app is a link or file, not a bundle", filepath.Base(p))
		}
		nested, err := readInfo(ctx, run, infoPath(p, app.Platform))
		if err != nil {
			return err
		}
		if !strings.HasPrefix(nested.ID, app.BundleID+".") {
			return fmt.Errorf("signer: %s inside the app is %s, not under %s", filepath.Base(p), nested.ID, app.BundleID)
		}
		return nil
	})
	if err != nil {
		return bundleInfo{}, err
	}
	return info, nil
}

func infoPath(bundle string, p Platform) string {
	if p == MacOS {
		return filepath.Join(bundle, "Contents", "Info.plist")
	}
	return filepath.Join(bundle, "Info.plist")
}

// readInfo reads an Info.plist, binary or XML, through plutil, one key at a time: a plist may hold
// dates and data, which plutil can't turn into JSON as a whole.
func readInfo(ctx context.Context, run Runner, file string) (bundleInfo, error) {
	var info bundleInfo
	for _, f := range []struct {
		key string
		to  *string
	}{
		{"CFBundleIdentifier", &info.ID},
		{"CFBundleShortVersionString", &info.Version},
		{"CFBundleVersion", &info.Build},
	} {
		out, err := run.Run(ctx, Command{Name: "/usr/bin/plutil", Args: []string{"-extract", f.key, "raw", "-o", "-", "--", file}})
		if err != nil {
			return bundleInfo{}, fmt.Errorf("signer: read %s of %s: %w", f.key, filepath.Base(filepath.Dir(file)), err)
		}
		*f.to = strings.TrimSuffix(out, "\n")
	}
	return info, nil
}
