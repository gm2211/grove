package install

import (
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
)

// The grove shim: a root-owned /usr/local/bin/grove that lets every account on a worker Mac type
// plain `grove`. A non-admin worker user's grove lives in its own home (UserGroveBin, kept current
// by self-update), on no other account's PATH, and `sudo su <worker>` keeps the caller's HOME, so
// even the worker's own shell didn't find it.
//
// The shim never lets the worker user's code run as anyone else: the worker user can rewrite its
// grove, so the shim runs it as the worker user only. The worker user gets it directly; any other
// account, root included, goes through `sudo -u <worker> -H`, which drops root and asks an ordinary
// admin for their own password. Whatever needs root still goes the usual way (`grove doctor
// --fix` asking an admin's password through su, or the root helper). The shim's text is fixed and
// rendered by root (FixAsRoot); it names only the worker account, its home and the grove the
// worker's broker runs, so nothing the worker user writes reaches it.

// groveShimMarker opens every shim grove wrote, so a later install knows the file is its own and
// never replaces someone else's grove (Homebrew's on an Intel Mac lives at the same path).
const groveShimMarker = "# grove-shim/1"

// groveShimPath is where the shim goes: /usr/local/bin is on every macOS account's default PATH
// (/etc/paths). Tests point it elsewhere.
var groveShimPath = "/usr/local/bin/grove"

// renderGroveShim renders the shim for worker account u. fallback is the grove the worker's
// broker LaunchDaemon runs (a Homebrew link, say), used when the worker has no own copy; "" or
// the shim's own path means none.
func renderGroveShim(u *user.User, fallback string) string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString(groveShimMarker + " — installed by `grove doctor --fix` as root; do not edit.\n")
	b.WriteString("# Runs this Mac's worker grove as its own account, " + u.Username + ", and never as anyone else.\n")
	fmt.Fprintf(&b, "u=%s\nuid=%s\n", shQuote(u.Username), shQuote(u.Uid))
	fmt.Fprintf(&b, "g=%s\n", shQuote(filepath.Join(u.HomeDir, ".local", "bin", "grove")))
	if fallback != "" && fallback != groveShimPath {
		fmt.Fprintf(&b, "[ -x \"$g\" ] || g=%s\n", shQuote(fallback))
	}
	b.WriteString(`if [ ! -x "$g" ]; then
	echo "grove: $u has no grove at $g" >&2
	exit 127
fi
if [ "$(/usr/bin/id -u)" = "$uid" ]; then
	exec "$g" "$@"
fi
exec /usr/bin/sudo -u "$u" -H -- "$g" "$@"
`)
	return b.String()
}

// GroveShimServes reports whether the shim at /usr/local/bin/grove is grove's and runs account
// name's grove, so a hint can say plain `grove`.
func GroveShimServes(name string) bool {
	b, err := os.ReadFile(groveShimPath)
	if err != nil {
		return false
	}
	s := string(b)
	return strings.Contains(s, "\n"+groveShimMarker) && strings.Contains(s, "\nu="+shQuote(name)+"\n")
}

// installGroveShim writes the shim for u as root. It leaves alone a grove at that path that isn't
// its own and a directory root doesn't solely control, saying so; neither is an error, because
// the shim is a convenience and the worker runs without it.
func installGroveShim(u *user.User, fallback string, out io.Writer) error {
	dir := filepath.Dir(groveShimPath)
	info, err := os.Lstat(dir)
	switch {
	case os.IsNotExist(err):
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		st, ok := info.Sys().(*syscall.Stat_t)
		if !info.IsDir() || !ok || !rootHelperOwnerOK(st) || info.Mode().Perm()&0o022 != 0 {
			fmt.Fprintf(out, "Not adding `grove` to every account's PATH: %s is not a directory only root can change.\n", dir)
			return nil
		}
	}
	want := renderGroveShim(u, fallback)
	if fi, err := os.Lstat(groveShimPath); err == nil {
		have, rerr := os.ReadFile(groveShimPath)
		if !fi.Mode().IsRegular() || rerr != nil || !strings.Contains(string(have), "\n"+groveShimMarker) {
			fmt.Fprintf(out, "Leaving %s alone: it is another grove, not grove's shim.\n", groveShimPath)
			return nil
		}
		if string(have) == want {
			return nil
		}
	}
	if err := writeRootFile(groveShimPath, want, 0o755); err != nil {
		return err
	}
	fmt.Fprintf(out, "Installed %s: `grove` now works from every account on this Mac, running %s's grove as %s.\n", groveShimPath, u.Username, u.Username)
	return nil
}
