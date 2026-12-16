package sandbox

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"github.com/gm2211/grove/internal/broker"
)

// Clone exit codes, the same ones the regular templates' source task exits with. A failed checkout
// (1) is reported by the job's run.sh, which does the checkout.
const (
	cloneRefused = 2
	cloneFailed  = 128
)

// cloneToken picks the clone credential: the control plane's armed token from the payload, else a
// GH_TOKEN/GIT_TOKEN the caller put in its own env (the regular templates' precedence).
func cloneToken(req Request) string {
	if req.CloneToken != "" {
		return req.CloneToken
	}
	for _, key := range cloneCredentialEnv {
		if v := req.Env[key]; v != "" {
			return v
		}
	}
	return ""
}

// Clone fetches repo into dir on the control plane, the way the regular templates' source task
// does inside the job (https only, a shallow clone), but without checking out any file: dir ends
// up holding only .git. The job's run.sh checks out ref inside its container, so no file of the
// repository is ever written on the control plane, where a hostile one (a symlink pointing out of
// the checkout, names that collide on a case-insensitive Mac disk) could do harm or come out
// wrong. ref is only vetted here. It returns 0 on success, otherwise the code the source task
// would exit with: 2 for a refused repo or ref, 128 when the clone fails. Logs contain generic diagnostics only.
//
// The only source destination is GitHub HTTPS. Resolve it once, pin a public
// address for clone and fetch, and let Git verify the server name over TLS.
func Clone(ctx context.Context, git, repo, ref, token, dir string, log io.Writer) int {
	slug, ok := broker.CloneRepoOf(repo)
	if !ok || strings.HasPrefix(ref, "-") || strings.ContainsAny(ref, "\x00\r\n") {
		fmt.Fprintln(log, "grove: invalid GitHub repository or ref")
		return cloneRefused
	}
	if token != "" && broker.CheckToken(token) != nil {
		fmt.Fprintln(log, "grove: invalid clone credential")
		return cloneRefused
	}
	env := cloneEnv()
	// Unsupported Git versions silently ignore unknown -c keys.
	help := exec.CommandContext(ctx, git, "help", "--config")
	help.Env = env
	config, err := help.Output()
	if err != nil || !strings.Contains("\n"+string(config)+"\n", "\nhttp.curloptResolve\n") {
		fmt.Fprintln(log, "grove: Git with http.curloptResolve is required")
		return cloneFailed
	}
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", "github.com.")
	if err == nil {
		for _, addr := range addrs {
			if addr.Is4() && broker.Public(addr) {
				return clonePinned(ctx, git, slug, ref, token, dir, log, addr)
			}
		}
	}
	fmt.Fprintln(log, "grove: no public address for GitHub")
	return cloneFailed
}

func cloneEnv() []string {
	// No proxy, URL rewrite, trace settings, ambient helper, global git
	// config or inherited environment from the Nomad allocation.
	return []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL=https", "GIT_ASKPASS=", "SSH_ASKPASS="}
}

func clonePinned(ctx context.Context, git, slug, ref, token, dir string, log io.Writer, addr netip.Addr) int {
	if !addr.Is4() || !broker.Public(addr) {
		return cloneRefused
	}
	env := cloneEnv()
	args := []string{"-c", "credential.helper=", "-c", "core.hooksPath=/dev/null",
		"-c", "http.followRedirects=false", "-c", "http.proxy=", "-c", "http.sslVerify=true",
		"-c", "http.curloptResolve=github.com:443:" + addr.String()}
	if token != "" {
		const helper = `!f() { test "$1" = get || exit 0; IFS= read -r password <&3 || exit 1; echo username=x-access-token; printf "password=%s\n" "$password"; }; f`
		args = append(args, "-c", "credential.https://github.com.helper="+helper)
	}
	repo := "https://github.com/" + slug + ".git"
	cmd := exec.CommandContext(ctx, git, append(args, "clone", "--no-checkout", "--depth", "50", "--", repo, dir)...)
	cmd.Env = env
	if err := runGit(cmd, token); err != nil {
		fmt.Fprintln(log, "grove: GitHub clone failed")
		return cloneFailed
	}
	fetchRef(ctx, git, args, env, dir, ref, token, log)
	return 0
}

// runGit passes the credential through a one-use anonymous pipe. Neither Git's
// argv nor its environment contains the credential. Local ref checks get no FD.
func runGit(cmd *exec.Cmd, token string) error {
	if token == "" {
		return cmd.Run()
	}
	read, write, err := os.Pipe()
	if err != nil {
		return err
	}
	defer read.Close()
	cmd.ExtraFiles = []*os.File{read}
	go func() {
		defer write.Close()
		_, _ = io.WriteString(write, token+"\n")
	}()
	return cmd.Run()
}

// fullSHA is a whole commit id, which a server can be asked for directly.
var fullSHA = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// fetchRef makes ref checkout-able in the clone at dir when the clone didn't bring it: a shallow
// clone has only the default branch, so a pull request's commit or another branch needs one more
// fetch. A commit id is fetched as itself; any other ref as the branch of that name, into a local
// branch, since run.sh's `git checkout <ref> --` doesn't guess one from a remote-tracking ref. A ref the clone already has costs no
// fetch, and one that can't be fetched is left for the checkout in the VM to report.
func fetchRef(ctx context.Context, git string, args, env []string, dir, ref, token string, log io.Writer) {
	if ref == "" || ref == "HEAD" {
		return
	}
	verify := exec.CommandContext(ctx, git, "-C", dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	verify.Env = env
	if verify.Run() == nil {
		return
	}
	spec := ref
	if !fullSHA.MatchString(ref) {
		spec = "+refs/heads/" + ref + ":refs/heads/" + ref
	}
	cmd := exec.CommandContext(ctx, git, append(args, "-C", dir, "fetch", "--quiet", "--depth", "50", "origin", spec)...)
	cmd.Env = env
	if err := runGit(cmd, token); err != nil {
		fmt.Fprintf(log, "grove: could not fetch %s\n", ref)
	}
}

// gitBinary finds git for Clone. Nomad's raw_exec tasks inherit the control plane agent's PATH,
// which under launchd is only the system directories, so fall back to /usr/bin/git.
func gitBinary() string {
	if path, err := exec.LookPath("git"); err == nil {
		return path
	}
	return "/usr/bin/git"
}
