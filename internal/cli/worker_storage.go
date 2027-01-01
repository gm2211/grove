package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/gm2211/grove/internal/install"
	"github.com/gm2211/grove/internal/server"
)

// workerStorageDefault is the word for going back to ~/.tart.
const workerStorageDefault = "default"

func init() {
	var wait time.Duration
	cmd := &cobra.Command{
		Use:   "storage [<folder> | default]",
		Short: "Show or change where this Mac keeps its VMs and their images, e.g. on an external drive.",
		Long: `Without an argument, show the folder this Mac's VMs and images are in and the space left there.

With a folder, move this Mac's worker to it: grove snoozes the worker, waits for its running jobs to
finish and its VMs to go, switches, restarts the worker and wakes it. Images are pulled again into the
new folder, and the old folder's cached images are deleted. "default" goes back to ~/.tart.

The drive must be APFS. While it is disconnected this Mac takes no work; it starts again by itself
once the drive is back.`,
		Example: "  grove worker storage /Volumes/Fast/grove-vms\n  grove worker storage default",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts := install.Options{GroveVersion: Version}
			if len(args) == 0 {
				return showWorkerStorage(cmd.Context(), doctorRunner, opts, cmd.OutOrStdout())
			}
			client, err := newAPIClient()
			if err != nil {
				return err
			}
			worker, err := workerArgOrDefault(cmd.Context(), client, nil)
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return moveWorkerStorage(ctx, doctorRunner, client, opts, worker, args[0], wait, 10*time.Second, cmd.OutOrStdout())
		},
	}
	cmd.Flags().DurationVar(&wait, "wait", 2*time.Hour, "how long to wait for this Mac's running jobs to finish")
	workerCmd.AddCommand(cmd)
}

func showWorkerStorage(ctx context.Context, r install.Runner, opts install.Options, out io.Writer) error {
	if _, err := install.VMStorage(opts); err != nil {
		return err
	}
	dir := install.TartHome(opts)
	fmt.Fprintf(out, "VMs and images are kept in %s\n", dir)
	free, err := install.FreeGiB(dir)
	if err != nil {
		fmt.Fprintln(out, "that folder is missing, so this Mac takes no work: connect its drive")
		return nil
	}
	fmt.Fprintf(out, "%.0f GiB free there\n", free)
	return nil
}

// snoozer is the part of the API client a move needs.
type snoozer interface {
	WorkerSnooze(ctx context.Context, name string) (*server.SnoozeStatus, error)
	SnoozeWorker(ctx context.Context, name string, req server.SnoozeRequest) (*server.SnoozeResponse, error)
	WakeWorker(ctx context.Context, name string) (*server.WakeResponse, error)
}

// moveWorkerStorage switches this Mac's worker to folder once none of its VMs run. Whatever goes
// wrong, a snooze it started is ended and the worker is left on one folder, the old or the new.
func moveWorkerStorage(ctx context.Context, r install.Runner, c snoozer, opts install.Options, worker, folder string, wait, poll time.Duration, out io.Writer) (err error) {
	old := install.TartHome(opts)
	dir := ""
	if folder != workerStorageDefault {
		if dir, err = filepath.Abs(folder); err != nil {
			return err
		}
		if dir, err = install.PrepareVMStorage(ctx, r, dir); err != nil {
			return err
		}
	}
	current, err := install.VMStorage(opts)
	if err == nil && current == dir {
		fmt.Fprintf(out, "already there: VMs are kept in %s\n", old)
		return nil
	}

	status, err := c.WorkerSnooze(ctx, worker)
	if err != nil {
		return err
	}
	if !status.Snoozed {
		if _, err := c.SnoozeWorker(ctx, worker, server.SnoozeRequest{For: (wait + 30*time.Minute).String(), Note: "moving its VMs to another folder"}); err != nil {
			return snoozeAPIError(err, worker)
		}
		defer func() {
			// Its own context: an interrupted move must still wake the worker.
			wakeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			if _, werr := c.WakeWorker(wakeCtx, worker); werr != nil {
				err = errors.Join(err, fmt.Errorf("end the snooze: %w; run `grove worker wake %s`", werr, worker))
			}
		}()
	}

	var own []string
	if _, serr := os.Stat(old); serr == nil { // a folder on a drive that is gone has no running VM
		if own, err = waitForNoVMs(ctx, r, opts, wait, poll, out); err != nil {
			return err
		}
	}
	if err := install.SetVMStorage(ctx, r, opts, dir); err != nil {
		return err
	}
	now := install.TartHome(opts)
	fmt.Fprintf(out, "VMs are now kept in %s\n", now)
	switch state := waitForStorageState(ctx, opts, poll); state {
	case "ok":
	case "":
		fmt.Fprintln(out, "the worker has not reported on the new folder yet; check with `grove doctor`")
		return nil
	default:
		return fmt.Errorf("the worker can't use %s (%s), so this Mac takes no work: see `grove doctor`, or go back with `grove worker storage default`", now, state)
	}
	if len(own) > 0 {
		fmt.Fprintf(out, "left in %s, because grove didn't make them: %s\n", old, strings.Join(own, ", "))
	}
	if _, serr := os.Stat(old); serr == nil {
		if cerr := install.ClearVMStorageCache(ctx, r, opts, old); cerr != nil {
			fmt.Fprintf(out, "could not delete the old cached images in %s: %v\n", old, cerr)
		} else {
			fmt.Fprintf(out, "deleted the old cached images in %s\n", old)
		}
	}
	return nil
}

func waitForNoVMs(ctx context.Context, r install.Runner, opts install.Options, wait, poll time.Duration, out io.Writer) ([]string, error) {
	deadline := time.Now().Add(wait)
	said := -1
	for {
		running, own, err := install.LocalVMs(ctx, r, opts)
		if err != nil {
			return nil, err
		}
		if running == 0 {
			return own, nil
		}
		if running != said {
			fmt.Fprintf(out, "waiting for %d running VM(s) to finish their jobs\n", running)
			said = running
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%d VM(s) still run after %s; nothing was changed", running, wait)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("stopped while waiting; nothing was changed: %w", ctx.Err())
		case <-time.After(poll):
		}
	}
}

// waitForStorageState waits for the restarted worker's own answer about the folder, for at most
// twelve polls.
func waitForStorageState(ctx context.Context, opts install.Options, poll time.Duration) string {
	for range 12 {
		if s := install.VMStorageState(opts); s != "" {
			return s
		}
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(poll):
		}
	}
	return ""
}
