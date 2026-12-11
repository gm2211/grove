package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/gm2211/grove/internal/apiclient"
	"github.com/gm2211/grove/internal/install"
	"github.com/gm2211/grove/internal/registryauth"
)

// maxStepTries is how many times the walkthrough re-checks one step before moving on.
const maxStepTries = 3

// Seams for tests.
var (
	// doctorRecheck re-runs the checks and returns the named one (OK when it no longer appears).
	doctorRecheck = func(ctx context.Context, name string) install.CheckResult {
		results, err := doctorChecks(ctx)
		if err != nil {
			return install.CheckResult{Name: name, Detail: err.Error()}
		}
		for _, r := range results {
			if r.Name == name {
				return r
			}
		}
		return install.CheckResult{Name: name, OK: true}
	}
	// doctorRunGrove runs this grove with args, attached to the terminal.
	doctorRunGrove = func(ctx context.Context, args ...string) error {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		return doctorRunner.RunAttached(ctx, exe, args...)
	}
	// doctorReadSecret reads a line from the terminal without echoing it.
	doctorReadSecret = func() (string, error) {
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		return strings.TrimSpace(string(b)), err
	}
	// doctorRegistryAPI is the control plane's registry-pull API, as the operator.
	doctorRegistryAPI = func() (registryPullAPI, error) { return newOperatorAPIClient() }
	// doctorRegistryLocalLogin keeps a registry login on this Mac (`grove registry login`).
	doctorRegistryLocalLogin = func(ctx context.Context, user, token string) error {
		return install.RegistryLogin(ctx, doctorRunner, install.Options{
			Role: install.RoleWorker, Registry: "ghcr.io", RegistryUser: user, RegistryToken: token,
		})
	}
	// doctorOpenURL opens a page in the person's browser (macOS only; elsewhere they click it).
	doctorOpenURL = func(ctx context.Context, u string) {
		if runtime.GOOS == "darwin" {
			_, _, _ = doctorRunner.Run(ctx, "/usr/bin/open", u)
		}
	}
	// doctorWorkerPickupWait is how long the walkthrough waits for a restarted worker to report
	// where its login came from.
	doctorWorkerPickupWait = 30 * time.Second
)

type registryPullAPI interface {
	RegistryPull(context.Context) (*registryauth.Status, error)
	EnableRegistryPull(context.Context, registryauth.EnableRequest) (*registryauth.Status, error)
	UpdateRegistryPullScope(context.Context, registryauth.ScopeRequest) (*registryauth.Status, error)
}

var _ registryPullAPI = (*apiclient.Client)(nil)

// walkThrough takes the person through each failure only they can fix, one at a time: what is
// wrong in a line, what to do, and a re-check once they say it's done. It returns an error when
// anything is still failing at the end.
func walkThrough(ctx context.Context, in io.Reader, out io.Writer, person []install.CheckResult) error {
	if len(person) == 1 {
		fmt.Fprintf(out, "\nOne thing needs you. I'll walk you through it.\n")
	} else {
		fmt.Fprintf(out, "\n%d things need you. I'll take them one at a time.\n", len(person))
	}
	var fixed, left []string
	for i, r := range person {
		fmt.Fprintf(out, "\n[%d/%d] %s\n", i+1, len(person), r.Name)
		var ok, quit bool
		if r.Name == "registry-login" && len(r.Items) > 0 && strings.Contains(r.Detail, "without a login") {
			ok, quit = walkRegistryLogin(ctx, in, out, r)
		} else {
			ok, quit = walkGeneric(ctx, in, out, r)
		}
		if ok {
			fixed = append(fixed, r.Name)
		} else {
			left = append(left, r.Name)
		}
		if quit {
			for _, rest := range person[i+1:] {
				left = append(left, rest.Name)
			}
			break
		}
	}
	fmt.Fprintln(out)
	if len(left) == 0 {
		fmt.Fprintln(out, "✓ All fixed.")
		return nil
	}
	if len(fixed) > 0 {
		fmt.Fprintf(out, "Fixed: %s. ", strings.Join(fixed, ", "))
	}
	fmt.Fprintf(out, "Still to do: %s. Run `grove doctor` again whenever you're ready.\n", strings.Join(left, ", "))
	return errors.New("one or more checks failed")
}

// walkGeneric is one step for any check: the problem, the one thing to do (or an offer to run the
// grove command that does it), then a re-check.
func walkGeneric(ctx context.Context, in io.Reader, out io.Writer, r install.CheckResult) (ok, quit bool) {
	for try := 1; try <= maxStepTries; try++ {
		fmt.Fprintf(out, "  Problem: %s\n", r.Detail)
		if len(r.Run) > 0 {
			cmd := "grove " + strings.Join(r.Run, " ")
			fmt.Fprintf(out, "  I can fix it by running `%s`.\n", cmd)
			switch ask(in, out, "  Run it now? [Y]es / [s]kip / [q]uit: ") {
			case "s":
				return false, false
			case "q":
				return false, true
			}
			if err := doctorRunGrove(ctx, r.Run...); err != nil {
				fmt.Fprintf(out, "  `%s` failed: %v\n", cmd, err)
			}
		} else {
			if r.Remediation != "" {
				fmt.Fprintf(out, "  To do:   %s\n", r.Remediation)
			}
			switch ask(in, out, "  Press Enter when it's done and I'll check again ([s]kip, [q]uit): ") {
			case "s":
				return false, false
			case "q":
				return false, true
			}
		}
		if r = doctorRecheck(ctx, r.Name); r.OK {
			fmt.Fprintln(out, "  ✓ Fixed.")
			return true, false
		}
		fmt.Fprintln(out, "  ✗ Not yet.")
	}
	fmt.Fprintln(out, "  Moving on; this one is still open.")
	return false, false
}

// walkRegistryLogin gets this worker's VM images pullable: made public on GitHub, or a token the
// person types (hidden) that grove arms on the control plane, so no worker stores it.
func walkRegistryLogin(ctx context.Context, in io.Reader, out io.Writer, r install.CheckResult) (ok, quit bool) {
	fmt.Fprintf(out, "  This Mac's VMs come from %s, and ghcr.io won't hand %s over without a login.\n",
		strings.Join(r.Items, ", "), them(len(r.Items)))
	var armed *registryauth.Status
	api, apiErr := doctorRegistryAPI()
	if apiErr == nil {
		if st, err := api.RegistryPull(ctx); err == nil && st != nil && st.Enabled && strings.EqualFold(st.Registry, "ghcr.io") {
			armed = st
		}
	}
	for try := 1; try <= maxStepTries; try++ {
		fmt.Fprintf(out, "  How should this Mac get %s?\n", them(len(r.Items)))
		fmt.Fprintln(out, "    1  Make the package public on GitHub (no login needed anywhere; best for images with nothing secret in them)")
		if armed != nil {
			fmt.Fprintf(out, "    2  Let the control plane's ghcr.io login (%s) cover them too (no token to type)\n", armed.User)
			fmt.Fprintln(out, "    3  Type a new GitHub token with read:packages (hidden as you type)")
		} else {
			fmt.Fprintln(out, "    2  Type a GitHub token with read:packages (hidden as you type)")
		}
		fmt.Fprintln(out, "    s  Skip for now     q  Quit")
		choice := ask(in, out, "  Choice [1]: ")
		if choice == "" {
			choice = "1"
		}
		var err error
		switch {
		case choice == "s":
			return false, false
		case choice == "q":
			return false, true
		case choice == "1":
			err = makePublic(ctx, in, out, r.Items)
		case choice == "2" && armed != nil:
			err = widenArmedLogin(ctx, out, api, r.Items)
		case choice == "2" || (choice == "3" && armed != nil):
			err = armToken(ctx, in, out, api, apiErr, armed, r.Items)
		default:
			fmt.Fprintf(out, "  %q isn't one of the choices.\n", choice)
			continue
		}
		if err != nil {
			fmt.Fprintf(out, "  ✗ %v\n", err)
			continue
		}
		if res := waitForRegistryLogin(ctx, out, choice != "1"); res.OK {
			fmt.Fprintf(out, "  ✓ Fixed: %s\n", res.Detail)
			return true, false
		} else {
			fmt.Fprintf(out, "  ✗ Not yet: %s\n", res.Detail)
			if res.Name == "registry-login" && len(res.Items) > 0 {
				r.Items = res.Items
			}
		}
	}
	fmt.Fprintln(out, "  Moving on; this one is still open.")
	return false, false
}

func them(n int) string {
	if n == 1 {
		return "it"
	}
	return "them"
}

// makePublic sends the person to each package's settings page and waits for them.
func makePublic(ctx context.Context, in io.Reader, out io.Writer, images []string) error {
	fmt.Fprintln(out, "  On each page: scroll to \"Danger Zone\" -> Change visibility -> Public -> type the name to confirm.")
	for _, image := range images {
		u, ok := packageSettingsURL(image)
		if !ok {
			return fmt.Errorf("can't tell the GitHub package behind %s", image)
		}
		fmt.Fprintf(out, "    %s\n", u)
		doctorOpenURL(ctx, u)
	}
	fmt.Fprintln(out, "  (A 404 there means the image was never pushed: see docs/IMAGES.md.)")
	if a := ask(in, out, "  Press Enter once they say Public: "); a == "q" || a == "s" {
		return errors.New("skipped")
	}
	return nil
}

// packageSettingsURL is the GitHub settings page of a ghcr.io image's package. It names the
// owner as a user; GitHub forwards an organization's.
func packageSettingsURL(image string) (string, bool) {
	host, path, ok := registryauth.SplitImage(image)
	if !ok || host != "ghcr.io" {
		return "", false
	}
	owner, name, ok := strings.Cut(path, "/")
	if !ok || name == "" {
		return "", false
	}
	return "https://github.com/users/" + url.PathEscape(owner) + "/packages/container/" + url.PathEscape(name) + "/settings", true
}

func imageRepos(images []string) []string {
	var repos []string
	for _, image := range images {
		if _, path, ok := registryauth.SplitImage(image); ok {
			repos = append(repos, path)
		}
	}
	return repos
}

func widenArmedLogin(ctx context.Context, out io.Writer, api registryPullAPI, images []string) error {
	if _, err := api.UpdateRegistryPullScope(ctx, registryauth.ScopeRequest{Add: imageRepos(images)}); err != nil {
		return fmt.Errorf("the control plane refused: %w", err)
	}
	fmt.Fprintln(out, "  The control plane's login now covers them.")
	return nil
}

// armToken asks for a token without echoing it and arms it on the control plane, where every
// worker fetches it in memory. Only a machine with no operator access keeps it here instead.
func armToken(ctx context.Context, in io.Reader, out io.Writer, api registryPullAPI, apiErr error, armed *registryauth.Status, images []string) error {
	owner := ""
	if repos := imageRepos(images); len(repos) > 0 {
		owner, _, _ = strings.Cut(repos[0], "/")
	}
	fmt.Fprintln(out, "  Make a classic token with only read:packages: https://github.com/settings/tokens/new?scopes=read:packages&description=grove")
	user := ask(in, out, fmt.Sprintf("  GitHub login that owns the token [%s]: ", owner))
	if user == "" {
		user = owner
	}
	if user == "" {
		return errors.New("no GitHub login given")
	}
	fmt.Fprint(out, "  Paste the token (nothing shows as you type): ")
	token, err := doctorReadSecret()
	fmt.Fprintln(out)
	if err != nil {
		return fmt.Errorf("reading the token: %w", err)
	}
	if token == "" {
		return errors.New("no token given")
	}
	if apiErr == nil {
		repos := imageRepos(images)
		if armed != nil {
			repos = append(append([]string{}, armed.Repos...), repos...)
		}
		if _, err := api.EnableRegistryPull(ctx, registryauth.EnableRequest{Registry: "ghcr.io", User: user, Token: token, Repos: dedupe(repos)}); err != nil {
			return fmt.Errorf("the control plane refused the token: %w", err)
		}
		fmt.Fprintln(out, "  Armed on the control plane; workers fetch it in memory, nothing is stored on them.")
		return nil
	}
	fmt.Fprintf(out, "  This Mac can't manage the control plane (%v), so the login stays on this Mac (0600 file).\n", apiErr)
	return doctorRegistryLocalLogin(ctx, user, token)
}

func dedupe(xs []string) []string {
	seen := map[string]bool{}
	var outs []string
	for _, x := range xs {
		if !seen[x] {
			seen[x] = true
			outs = append(outs, x)
		}
	}
	return outs
}

// waitForRegistryLogin re-checks registry-login. After arming a login it first restarts this
// Mac's Orchard worker so its wrapper fetches it, then gives that a little while.
func waitForRegistryLogin(ctx context.Context, out io.Writer, restart bool) install.CheckResult {
	if !restart {
		return doctorRecheck(ctx, "registry-login")
	}
	if install.WorkerInstalledHere(install.Options{}) {
		fmt.Fprintln(out, "  Restarting this Mac's Orchard worker so it picks the login up…")
		install.RestartOrchardWorker(ctx, doctorRunner)
	}
	deadline := time.Now().Add(doctorWorkerPickupWait)
	for {
		res := doctorRecheck(ctx, "registry-login")
		if res.OK || !time.Now().Before(deadline) {
			return res
		}
		select {
		case <-ctx.Done():
			return res
		case <-time.After(3 * time.Second):
		}
	}
}

// ask prints prompt and returns the answer, lowercased.
func ask(in io.Reader, out io.Writer, prompt string) string {
	fmt.Fprint(out, prompt)
	return strings.ToLower(readLine(in))
}
