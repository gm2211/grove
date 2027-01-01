package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/gm2211/grove/internal/dispatch"
)

func init() {
	var (
		pool    string
		kind    string
		repo    string
		ref     string
		envs    []string
		timeout time.Duration
		follow  bool
		xcode   bool
		gpu     string
		gpuMem  float64
		gpuPref string
		image   string
	)
	cmd := &cobra.Command{
		Use:   "dispatch --pool <pool> [flags] -- <script...>",
		Short: "Submit a job to the fleet via the grove server.",
		Long: `Submit a job to the fleet via the grove server.

The script (everything after "--") runs with bash -eo pipefail in the checkout (build/agent) or
the task's working directory (shell). Example:

  grove dispatch --pool linux --repo https://github.com/acme/widget --ref main -- make test
  grove dispatch --gpu metal --gpu-memory 48 -- python train.py
  grove dispatch --pool linux --kind build --repo https://github.com/acme/widget --ref main \
    --image ghcr.io/acme/widget-ci:v3 -- make test`,
		RunE: func(cmd *cobra.Command, args []string) error {
			script := strings.Join(args, " ")
			if strings.TrimSpace(script) == "" {
				return fmt.Errorf("dispatch: a script is required after --")
			}

			env := map[string]string{}
			for _, kv := range envs {
				k, v, ok := strings.Cut(kv, "=")
				if !ok {
					return fmt.Errorf("dispatch: --env %q must be KEY=VALUE", kv)
				}
				env[k] = v
			}

			k := dispatch.Kind(kind)
			switch k {
			case dispatch.KindBuild, dispatch.KindAgent, dispatch.KindShell:
			default:
				return fmt.Errorf("dispatch: --kind must be build|agent|shell, got %q", kind)
			}

			gpuReq, err := gpuRequest(gpu, gpuMem, gpuPref)
			if err != nil {
				return fmt.Errorf("dispatch: %w", err)
			}

			client, err := newAPIClient()
			if err != nil {
				return err
			}

			req := dispatch.JobRequest{
				Kind:      k,
				Pool:      pool,
				Repo:      repo,
				Ref:       ref,
				Script:    script,
				Env:       env,
				Timeout:   dispatch.Duration(timeout),
				Requester: "cli",
				Xcode:     xcode,
				GPU:       gpuReq,
			}
			if image != "" {
				// The control plane checks the pool allows it and pins a tag to its digest.
				req.Environment = &dispatch.Environment{Image: image}
			}
			id, err := client.SubmitJob(cmd.Context(), req)
			if err != nil {
				return fmt.Errorf("dispatch: submit: %w", err)
			}
			fmt.Fprintln(cmd.OutOrStdout(), id)

			if follow {
				return streamLogsToStdout(cmd, client, id, true)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&pool, "pool", "", "pool to run in; leave it out and grove places the job from its description")
	cmd.Flags().StringVar(&kind, "kind", string(dispatch.KindShell), "job kind: build|agent|shell")
	cmd.Flags().StringVar(&repo, "repo", "", "git repo URL (required for build/agent)")
	cmd.Flags().StringVar(&ref, "ref", "", "git ref: branch, tag or commit SHA")
	cmd.Flags().StringArrayVar(&envs, "env", nil, "environment variable KEY=VALUE (repeatable)")
	cmd.Flags().DurationVar(&timeout, "timeout", 0, "job timeout, e.g. 30m")
	cmd.Flags().BoolVar(&xcode, "xcode", false, "run in a macOS VM that has Xcode (pools with hostXcode only)")
	cmd.Flags().StringVar(&image, "image", "", "container image a Linux job runs in, by tag or digest; its pool must allow it (default: the pool's own image)")
	cmd.Flags().StringVar(&gpu, "gpu", "", "run on a GPU: cuda|metal|any (see `grove compute`)")
	cmd.Flags().Float64Var(&gpuMem, "gpu-memory", 0, "least GPU memory the job needs, GiB (implies --gpu any)")
	cmd.Flags().StringVar(&gpuPref, "gpu-prefer", "", "when several GPUs fit: fast (default) or big")
	cmd.Flags().BoolVar(&follow, "follow", false, "stream logs until the job finishes")
	Root.AddCommand(cmd)
}
