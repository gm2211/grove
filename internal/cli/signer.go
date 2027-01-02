package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/gm2211/grove/internal/config"
	"github.com/gm2211/grove/internal/dispatch"
	"github.com/gm2211/grove/internal/install"
	"github.com/gm2211/grove/internal/localsock"
	"github.com/gm2211/grove/internal/signer"
	"github.com/gm2211/grove/internal/tui"
)

// `grove signer`: build an app in grove and have the signer, which alone holds the App Store
// Connect key, sign and upload it. See internal/signer and docs/SIGNER.md.

// Seams for tests.
var (
	signerClient = func() signer.Client { return signer.Client{Socket: install.SignerSocket()} }
	signerPoll   = 10 * time.Second
)

func init() {
	cmd := &cobra.Command{
		Use:   "signer",
		Short: "Sign and upload apps to App Store Connect with a key no job can read.",
		Long: "The signer runs on the control plane's Mac as a macOS user of its own and holds the App Store\n" +
			"Connect key, sealed by the Mac's Secure Enclave. It uploads only the apps an admin listed, and\n" +
			"only when a grove job built them from a commit on their branch with their own build script.",
	}

	cmd.AddCommand(&cobra.Command{
		Use: "apps FILE", Args: cobra.ExactArgs(1),
		Short: "Ask for the apps the signer may upload; `grove doctor --fix` then has an admin agree to them.",
		RunE: func(cmd *cobra.Command, args []string) error {
			b, err := os.ReadFile(args[0])
			if err != nil {
				return err
			}
			if _, err := signer.ParseApps(b); err != nil {
				return err
			}
			path := install.SignerWantedPath(install.Options{})
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				return err
			}
			if err := os.WriteFile(path, b, 0o600); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "Asked. `grove doctor --fix` shows the list to an admin and sets the signer up.")
			return nil
		},
	})

	var key signer.Key
	setKey := &cobra.Command{
		Use: "set-key", Args: cobra.NoArgs,
		Short: "Hand the signer its App Store Connect key; the .p8 file is read from stdin.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			b, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 16<<10))
			if err != nil {
				return err
			}
			key.P8 = string(b)
			if err := signerClient().SetKey(cmd.Context(), key); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "Apple accepts the key for every listed app, and the signer keeps it sealed.")
			return nil
		},
	}
	setKey.Flags().StringVar(&key.KeyID, "key-id", "", "the key's Key ID")
	setKey.Flags().StringVar(&key.IssuerID, "issuer-id", "", "the team's Issuer ID")
	cmd.AddCommand(setKey)

	cmd.AddCommand(&cobra.Command{
		Use: "status", Args: cobra.NoArgs, Short: "Show the signer's apps and its latest uploads.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := signerClient().Status(cmd.Context())
			if err != nil {
				return err
			}
			return printSigner(cmd.OutOrStdout(), st)
		},
	})

	var opts shipOptions
	ship := &cobra.Command{
		Use: "ship APP", Args: cobra.ExactArgs(1),
		Short: "Build a merged commit of an app in grove, then have the signer upload it.",
		Example: "  grove signer ship skim-ios --commit 4f0c… --build 293\n" +
			"  grove signer ship skim-ios --job 1a2b3c4d5e6f7081   # upload what this job built",
		RunE: func(cmd *cobra.Command, args []string) error { return runShip(cmd, args[0], opts) },
	}
	ship.Flags().StringVar(&opts.commit, "commit", "", "the full commit id to build")
	ship.Flags().StringVar(&opts.build, "build", "", "the build number")
	ship.Flags().StringVar(&opts.version, "version", "", "the version, for an app whose build script takes one")
	ship.Flags().StringVar(&opts.job, "job", "", "upload what this finished job built, instead of building")
	ship.Flags().DurationVar(&opts.timeout, "timeout", time.Hour, "how long the build may take")
	ship.MarkFlagsMutuallyExclusive("job", "commit")
	ship.MarkFlagsMutuallyExclusive("job", "build")
	ship.MarkFlagsMutuallyExclusive("job", "version")
	cmd.AddCommand(ship)

	cmd.AddCommand(&cobra.Command{
		Use: "serve", Args: cobra.NoArgs, Hidden: true, Short: "Run the signer (its LaunchDaemon does).",
		RunE: func(cmd *cobra.Command, _ []string) error { return serveSigner(cmd.Context()) },
	})
	Root.AddCommand(cmd)
}

type shipOptions struct {
	commit, build, version, job string
	timeout                     time.Duration
}

var fullCommit = regexp.MustCompile(`^[0-9a-f]{40}$`)

func runShip(cmd *cobra.Command, name string, opts shipOptions) error {
	ctx, out := cmd.Context(), cmd.OutOrStdout()
	// Before a build of many minutes: is there a signer, with a key, that knows the app?
	st, err := signerClient().Status(ctx)
	if err != nil {
		return err
	}
	app, ok := signer.Apps{Apps: st.Apps}.Find(name)
	if !ok {
		return fmt.Errorf("the signer has no app %q (see grove signer status)", name)
	}
	if !st.HasKey {
		return signer.ErrNoKey
	}
	for _, u := range st.Uploads {
		if opts.commit != "" && u.App == name && u.Commit == opts.commit && u.State == signer.Uploaded {
			fmt.Fprintf(out, "%s %s (%s) was already uploaded from this commit.\n", name, u.Version, u.Build)
			return nil
		}
	}
	client, err := newAPIClient()
	if err != nil {
		return err
	}
	job := opts.job
	if job == "" {
		if !fullCommit.MatchString(opts.commit) {
			return errors.New("--commit must be a full commit id")
		}
		script, err := app.Script(opts.version, opts.build)
		if err != nil {
			return err
		}
		job, err = client.SubmitJob(ctx, dispatch.JobRequest{
			Kind: dispatch.KindBuild, Repo: app.Repo, Ref: opts.commit, Script: script, Xcode: true,
			Timeout: dispatch.Duration(opts.timeout), Requester: "signer",
		})
		if err != nil {
			return fmt.Errorf("submit the build: %w", err)
		}
		fmt.Fprintf(out, "Job %s builds %s.\n", job, name)
		if err := waitForBuild(ctx, client, job, app.Artifact); err != nil {
			return err
		}
	}
	cfg, _, err := config.Load()
	if err != nil {
		return err
	}
	req := signer.Request{App: name, Job: job}
	if req.GroveToken, err = config.ResolveServerToken(ctx, cfg); err != nil {
		return err
	}
	// A public repository needs no token, so a missing gh login is the signer's to complain about.
	req.GitHubToken, _ = ghToken(ctx)
	fmt.Fprintln(out, "The signer checks, signs and uploads it.")
	up, err := signerClient().Ship(ctx, req)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Uploaded %s %s (%s) from %s.\n", name, up.Version, up.Build, up.Commit)
	return nil
}

// jobGetter is the part of the API client waitForBuild needs.
type jobGetter interface {
	GetJob(ctx context.Context, id string) (*dispatch.Job, error)
}

// waitForBuild returns once job succeeded and grove holds its artifact. Forty failed answers in a
// row are grove being down; fewer are a restart.
func waitForBuild(ctx context.Context, c jobGetter, id, artifact string) error {
	missed, uncopied := 0, 0
	for {
		j, err := c.GetJob(ctx, id)
		switch {
		case err != nil:
			if missed++; missed == 40 {
				return fmt.Errorf("job %s: %w", id, err)
			}
		case j.Status == dispatch.StatusSuccess:
			if slices.ContainsFunc(j.Artifacts, func(a dispatch.Artifact) bool { return strings.TrimPrefix(a.Path, "artifacts/") == artifact }) {
				return nil
			}
			// grove copies the files out just after the job ends.
			if uncopied++; j.ArtifactsError != "" || uncopied == 30 {
				return fmt.Errorf("job %s succeeded but left no %s: %s", id, artifact, j.ArtifactsError)
			}
			missed = 0
		case j.Status != dispatch.StatusPending && j.Status != dispatch.StatusRunning:
			why := ""
			if j.FailureReason != nil {
				why = ": " + *j.FailureReason
			}
			return fmt.Errorf("the build ended as %s%s (grove logs %s)", j.Status, why, id)
		default:
			missed = 0
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(signerPoll):
		}
	}
}

func printSigner(out io.Writer, st signer.Status) error {
	key := "no App Store Connect key yet"
	if st.HasKey {
		key = "holds its App Store Connect key"
	}
	fmt.Fprintf(out, "grove %s, %s\n\n", st.Version, key)
	t := tui.For(out)
	var rows [][]string
	for _, a := range st.Apps {
		rows = append(rows, []string{a.Name, string(a.Platform), a.BundleID, strings.TrimPrefix(a.Repo, "https://github.com/") + " " + a.Branch})
	}
	if err := t.Table([]string{"APP", "PLATFORM", "BUNDLE", "FROM"}, rows, tui.TableOpts{}); err != nil {
		return err
	}
	if len(st.Uploads) == 0 {
		fmt.Fprintln(out, "\nNothing uploaded yet.")
		return nil
	}
	fmt.Fprintln(out)
	rows = nil
	for _, u := range st.Uploads[:min(len(st.Uploads), 20)] {
		rows = append(rows, []string{u.App, u.Version + " (" + u.Build + ")", u.Commit[:min(len(u.Commit), 10)], u.State, u.At.Local().Format(time.DateTime)})
	}
	return t.Table([]string{"APP", "BUILD", "COMMIT", "STATE", "WHEN"}, rows, tui.TableOpts{})
}

// maxSignerLog caps the log launchd appends the signer's output to.
const maxSignerLog = 1 << 20

// serveSigner is the signer's own process.
func serveSigner(ctx context.Context) error {
	b, err := os.ReadFile(install.SignerConfigPath())
	if err != nil {
		return err
	}
	cfg, err := signer.ParseConfig(b)
	if err != nil {
		return err
	}
	// It empties its user's temporary folder and holds a key its clients must not read, so it is
	// never one of them, nor root.
	if uid := uint32(os.Geteuid()); uid == 0 || slices.Contains(cfg.Clients, uid) {
		return errors.New("the signer runs only as its own user, from " + install.SignerLabel)
	}
	state := install.SignerStateDir()
	temp, err := exec.CommandContext(ctx, "/usr/bin/getconf", "DARWIN_USER_TEMP_DIR").Output()
	if err != nil {
		return fmt.Errorf("find this user's temporary folder: %w", err)
	}
	ledger, err := signer.OpenLedger(filepath.Join(state, "uploads.json"))
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	s := &signer.Signer{
		Apps: cfg.Apps, Ledger: ledger, Run: signer.Exec{}, Log: log,
		Source: signer.Web{Grove: cfg.Grove}, Store: signer.AppStoreConnect{},
		Vault: signer.Vault{Tool: install.SignerSealTool(), File: filepath.Join(state, "key.sealed"), Run: signer.Exec{}},
		Work:  filepath.Join(state, "work"), Xcode: install.SignerXcode(),
		Sweep: []string{strings.TrimSpace(string(temp))},
	}
	if err := s.Clean(); err != nil {
		return err
	}
	l, err := localsock.Listen(install.SignerSocket(), cfg.Clients, log)
	if err != nil {
		return err
	}
	h := s.Handler(Version)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fi, err := os.Stderr.Stat(); err == nil && fi.Mode().IsRegular() && fi.Size() > maxSignerLog {
			_ = os.Stderr.Truncate(0)
		}
		h.ServeHTTP(w, r)
	})}
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, os.Interrupt)
	defer stop()
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	log.Info("the signer is listening", "socket", install.SignerSocket(), "apps", len(cfg.Apps.Apps), "version", Version)
	if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
