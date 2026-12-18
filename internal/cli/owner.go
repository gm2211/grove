package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/gm2211/grove/internal/install"
	"github.com/gm2211/grove/internal/ownerkey"
	"github.com/spf13/cobra"
	"golang.org/x/crypto/ssh"
)

// ownerKeysPath lists the owner's public keys this machine trusts. Written on this machine only
// (`grove owner trust`): no control plane can add one.
func ownerKeysPath(cfgDir string) string { return filepath.Join(cfgDir, "owner-keys") }

// ownerOrdersPath lists the orders this worker acted on, so that none is followed twice.
func ownerOrdersPath(cfgDir string) string {
	return filepath.Join(install.WorkerGuardDir(cfgDir), "owner-orders")
}

// installRelease is install.SelfUpdate; a var so tests download nothing.
var installRelease = install.SelfUpdate

// obeyOwner checks an order passed on as the owner's and goes to the older release it names, below
// the oldest safe version too: that is what the owner's key is for. The release is downloaded and
// verified like any update, so even the owner can't have a machine run what grove's own release
// workflow didn't build. It returns the release it went to; "" means it did nothing.
func (u *updater) obeyOwner(ctx context.Context, signed ownerkey.Signed, now time.Time, out io.Writer) (string, error) {
	keys, err := ownerkey.LoadKeys(ownerKeysPath(u.dir))
	if err != nil {
		return "", err
	}
	order, err := ownerkey.Verify(signed, keys, install.InstalledWorkerName(u.opts), now)
	if err != nil {
		return "", err
	}
	unlock, err := lockFile(filepath.Join(u.dir, "update.lock"))
	if err != nil {
		return "", err
	}
	defer unlock()
	done, err := os.ReadFile(ownerOrdersPath(u.dir))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if bytes.Contains(done, []byte(order.ID+"\n")) {
		return "", nil
	}
	if !install.NewerVersion(Version, order.Version) {
		return "", fmt.Errorf("the order names grove %s, which is not older than the %s running here", order.Version, Version)
	}
	guard := install.WorkerGuardDir(u.dir)
	if err := os.MkdirAll(guard, 0o700); err != nil {
		return "", err
	}
	if err := installRelease(ctx, u.runner, u.opts, u.exe, order.Version, out); err != nil {
		return "", fmt.Errorf("go to grove %s as the owner ordered: %w", order.Version, err)
	}
	// From here the older grove is on disk, so each failure is reported with the restart. First the
	// record that keeps the updater from bringing this version straight back.
	errs := []error{
		os.WriteFile(filepath.Join(guard, "refused"), []byte(strings.TrimPrefix(Version, "v")+"\n"), 0o600),
		os.WriteFile(ownerOrdersPath(u.dir), append(done, order.ID+"\n"...), 0o600),
		os.WriteFile(u.pendingPath(), []byte(order.Version+"\n"+u.exe+"\n"), 0o600),
		u.finishPendingLocked(ctx, out),
	}
	return order.Version, errors.Join(errs...)
}

var ownerCmd = &cobra.Command{
	Use:   "owner",
	Short: "Orders that need the fleet owner's fingerprint",
	Long: `A worker goes back by itself only one step, to its own last good grove, and never below the oldest
safe version. Sending workers further back, or several at once, takes an order signed with the
owner's key, which the Secure Enclave of the owner's Mac holds and uses only after a fingerprint.
See docs/OPERATIONS.md "The owner's key".`,
}

var ownerTrustCmd = &cobra.Command{
	Use:   "trust <public key>",
	Short: "Trust a key as the owner's on this machine",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		key, err := ownerkey.ParseKey(args[0])
		if err != nil {
			return err
		}
		u, err := newUpdater()
		if err != nil {
			return err
		}
		return trustOwner(ownerKeysPath(u.dir), key, cmd.OutOrStdout())
	},
}

func trustOwner(path string, key ssh.PublicKey, out io.Writer) error {
	keys, err := ownerkey.LoadKeys(path)
	if err != nil {
		return err
	}
	for _, k := range keys {
		if bytes.Equal(k.Marshal(), key.Marshal()) {
			fmt.Fprintln(out, "already trusted here")
			return nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(ssh.MarshalAuthorizedKey(key))
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	fmt.Fprintf(out, "trusted as the owner's key on this machine: %s\n", ssh.FingerprintSHA256(key))
	return nil
}

var (
	ownerGoBackTo  string
	ownerGoBackKey string
	ownerGoBackFor time.Duration
)

var ownerGoBackCmd = &cobra.Command{
	Use:   "go-back <worker>... --to <version> --key <file>",
	Short: "Send workers to an older release, with the owner's fingerprint",
	Long: `Signs an order for the named workers with the owner's key, which asks for a fingerprint once, and
hands it to the control plane for them to collect. Each worker checks the signature itself, waits
until no job runs on it, downloads that release with its checksum and build provenance verified,
and restarts. An order works once on each worker and expires.

--key is the file ssh-keygen wrote for the key. It is a reference to the key in the Secure Enclave,
not the key.`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if ownerGoBackTo == "" || ownerGoBackKey == "" {
			return errors.New("--to and --key are required")
		}
		order, err := ownerkey.NewGoBack(ownerGoBackTo, args, time.Now(), ownerGoBackFor)
		if err != nil {
			return err
		}
		api, err := newAPIClient()
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		fmt.Fprintf(out, "Order: %s go to grove %s. Touch the fingerprint reader to sign it.\n", strings.Join(args, ", "), order.Version)
		signed, err := signOrder(cmd.Context(), order, ownerGoBackKey, cmd.ErrOrStderr())
		if err != nil {
			return err
		}
		var errs []error
		for _, worker := range args {
			if _, err := api.SendOwnerOrder(cmd.Context(), worker, signed); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", worker, err))
				continue
			}
			fmt.Fprintf(out, "%s: collects the order within a minute and follows it once no job runs there\n", worker)
		}
		return errors.Join(errs...)
	},
}

// enclaveProvider lets ssh-keygen use keys in the Mac's Secure Enclave.
const enclaveProvider = "/usr/lib/ssh-keychain.dylib"

func signOrder(ctx context.Context, order ownerkey.Order, key string, stderr io.Writer) (ownerkey.Signed, error) {
	b, err := json.Marshal(order)
	if err != nil {
		return ownerkey.Signed{}, err
	}
	cmd := exec.CommandContext(ctx, "ssh-keygen", "-Y", "sign", "-n", ownerkey.Namespace, "-f", key)
	cmd.Env = os.Environ()
	if runtime.GOOS == "darwin" {
		cmd.Args[0], cmd.Path = "/usr/bin/ssh-keygen", "/usr/bin/ssh-keygen" // Homebrew's has no Secure Enclave
		cmd.Env = append(cmd.Env, "SSH_SK_PROVIDER="+enclaveProvider)
	}
	cmd.Stdin, cmd.Stderr = bytes.NewReader(b), stderr
	sig, err := cmd.Output()
	if err != nil {
		return ownerkey.Signed{}, fmt.Errorf("the order was not signed: %w", err)
	}
	return ownerkey.Signed{Order: string(b), Signature: string(sig)}, nil
}

func init() {
	f := ownerGoBackCmd.Flags()
	f.StringVar(&ownerGoBackTo, "to", "", "the older release to go to")
	f.StringVar(&ownerGoBackKey, "key", "", "the owner's key file, as ssh-keygen wrote it")
	f.DurationVar(&ownerGoBackFor, "for", 2*time.Hour, "how long the order is good for (at most 24h)")
	ownerCmd.AddCommand(ownerTrustCmd, ownerGoBackCmd)
	Root.AddCommand(ownerCmd)
}
