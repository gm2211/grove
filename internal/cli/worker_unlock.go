package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/gm2211/grove/internal/server"
	"github.com/gm2211/grove/internal/tui"
)

var workerUnlockPasswordStdin bool

var workerUnlockCmd = &cobra.Command{
	Use:   "unlock-keychain <worker>",
	Short: "Unlock a worker user's login keychain so its macOS VMs can boot",
	Long: `A macOS VM boots only while the worker user's login keychain is unlocked, and after a reboot it is
locked until that user logs in or someone unlocks it. This asks for that user's login password
(nothing shows as you type; --password-stdin reads one line instead, for scripts) and hands it to
the control plane, which holds it in memory only until the worker's broker collects it (at most 10
minutes) and never writes it anywhere. The worker unlocks its keychain and the control plane
rebuilds the VMs that failed for it. It waits up to two minutes for the worker to say how it went.

Redo it after every reboot of that Mac: grove never stores the password.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		worker := args[0]
		password, err := readUnlockPassword(cmd.InOrStdin(), cmd.OutOrStdout(), worker, workerUnlockPasswordStdin)
		if err != nil {
			return err
		}
		if password == "" {
			return errors.New("no password given; nothing was sent")
		}
		api, err := newAPIClient()
		if err != nil {
			return err
		}
		ctx := cmd.Context()
		sent := time.Now()
		if _, err := api.UnlockKeychain(ctx, worker, password); err != nil {
			return err
		}
		password = ""
		p := tui.For(cmd.OutOrStdout())
		p.Println("Sent to the control plane for " + worker + "; waiting for its broker (it polls every 30 seconds)…")
		st, err := waitForUnlock(ctx, func(ctx context.Context) (*server.KeychainUnlockStatus, error) {
			return api.KeychainUnlockStatus(ctx, worker)
		}, sent, 2*time.Minute, 3*time.Second)
		if err != nil {
			return err
		}
		return reportUnlock(p, worker, st)
	},
}

func init() {
	workerUnlockCmd.Flags().BoolVar(&workerUnlockPasswordStdin, "password-stdin", false, "read the password as one line from stdin")
	workerCmd.AddCommand(workerUnlockCmd)
}

// readUnlockPassword asks for the password without echo, or reads one line from in.
func readUnlockPassword(in io.Reader, out io.Writer, worker string, fromStdin bool) (string, error) {
	if fromStdin {
		line, err := bufio.NewReader(in).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
		return strings.TrimRight(line, "\r\n"), nil
	}
	return tui.Prompts(in, out).Secret("Login password of " + worker + "'s worker user")
}

// waitForUnlock polls until the broker took the password and reported its keychain after sent, or
// until wait passes; it returns the last status it read.
func waitForUnlock(ctx context.Context, status func(context.Context) (*server.KeychainUnlockStatus, error), sent time.Time, wait, every time.Duration) (*server.KeychainUnlockStatus, error) {
	deadline := time.Now().Add(wait)
	var last *server.KeychainUnlockStatus
	for {
		st, err := status(ctx)
		if err != nil {
			return last, err
		}
		last = st
		if !st.Pending && st.KeychainAt != nil && st.KeychainAt.After(sent) && st.Keychain != "" {
			return st, nil
		}
		if time.Now().After(deadline) {
			return st, nil
		}
		select {
		case <-ctx.Done():
			return st, ctx.Err()
		case <-time.After(every):
		}
	}
}

func reportUnlock(p tui.Printer, worker string, st *server.KeychainUnlockStatus) error {
	fresh := st != nil && !st.Pending && st.Keychain != ""
	switch {
	case fresh && st.Keychain == "unlocked":
		p.Println(p.Color(tui.ToneGood, "Unlocked.") + " Its macOS VMs that failed for the keychain are rebuilt within a minute; `grove worker ls` shows them.")
		return nil
	case fresh && st.Keychain == "unlock-failed":
		return fmt.Errorf("%s could not unlock its keychain with that password; check it is the login password of its worker user and run this again", worker)
	case st != nil && st.Pending:
		p.Println(p.Color(tui.ToneWait, "Still waiting.") + " Its broker hasn't collected the password yet; the control plane drops it after 10 minutes. `grove worker ls` shows the keychain once it reports.")
		return nil
	default:
		p.Println("Its broker collected the password but hasn't reported its keychain yet; `grove worker ls` shows it once it does.")
		return nil
	}
}
