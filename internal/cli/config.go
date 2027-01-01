package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/gm2211/grove/internal/config"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

func init() {
	Root.AddCommand(configCmd)
	configCmd.AddCommand(configInitCmd)
	configCmd.AddCommand(configShowCmd)
	configCmd.AddCommand(configSetCmd)
}

var configCmd = &cobra.Command{
	Use:   "config",
	Short: "Manage grove's configuration (~/.config/grove/config.yaml).",
}

var configInitCmd = &cobra.Command{
	Use:   "init",
	Short: "Write a starter config file if none exists yet.",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := config.DefaultPath()
		if err != nil {
			return err
		}

		if _, err := os.Stat(path); err == nil {
			return fmt.Errorf("config already exists at %s (edit it directly, or `grove config set`)", path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}

		if err := config.Save(path, &config.Config{}); err != nil {
			return err
		}

		fmt.Fprintf(cmd.OutOrStdout(), "wrote %s\n", path)

		return nil
	},
}

var configShowCmd = &cobra.Command{
	Use:   "show",
	Short: "Print the resolved configuration, with secrets redacted.",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, path, err := loadConfig()
		if err != nil {
			return err
		}

		// Secrets are never printed (they would land in terminal scrollback, CI logs and chat
		// pastes); the shape and each secret's length are enough to see what is configured.
		out, err := yaml.Marshal(config.Redacted(cfg))
		if err != nil {
			return err
		}

		fmt.Fprintf(cmd.OutOrStdout(), "# %s\n%s", path, out)

		return nil
	},
}

var configSetCmd = &cobra.Command{
	Use:   "set <key> <value>",
	Short: "Set a single configuration key (dotted path, e.g. orchard.url) and save.",
	Long: "Set a single configuration key (dotted path, e.g. orchard.url) and save.\n\n" +
		"A value of - reads the value from standard input instead, so a secret such as\n" +
		"nomad.token or server.token never appears in the process list or shell history\n" +
		"(setting a secret key with the value on the command line prints a warning).",
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := config.DefaultPath()
		if err != nil {
			return err
		}

		cfg, err := config.LoadFrom(path)
		if err != nil {
			if !errors.Is(err, config.ErrNotFound) {
				return err
			}
			cfg = &config.Config{}
		}

		value := args[1]
		if value != "-" && config.IsSecretKey(args[0]) {
			fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s is a secret and a value on the command line shows in the process list and shell history; "+
				"use `grove config set %s -` and pipe the value on stdin instead\n", args[0], args[0])
		}
		if value == "-" {
			if value, err = readConfigValue(cmd.InOrStdin()); err != nil {
				return err
			}
		}

		if err := setConfigKey(cfg, args[0], value); err != nil {
			return err
		}

		if err := config.Save(path, cfg); err != nil {
			return err
		}

		fmt.Fprintf(cmd.OutOrStdout(), "set %s in %s\n", args[0], path)

		return nil
	},
}

// setConfigKey applies value to the field named by a dotted key path (e.g. "orchard.url").
func setConfigKey(cfg *config.Config, key, value string) error {
	switch key {
	case "orchard.url":
		cfg.Orchard.URL = value
	case "orchard.token":
		cfg.Orchard.Token = value
	case "nomad.url":
		cfg.Nomad.URL = value
	case "nomad.token":
		cfg.Nomad.Token = value
	case "server.listen":
		cfg.Server.Listen = value
	case "server.url":
		cfg.Server.URL = value
	case "server.token":
		cfg.Server.Token = value
	case "server.socket":
		cfg.Server.Socket = value
	case "server.socketUsers":
		// Comma-separated macOS user names or uids, e.g. "giulio" or "giulio,argos".
		cfg.Server.SocketUsers = nil
		for _, u := range strings.Split(value, ",") {
			if u = strings.TrimSpace(u); u != "" {
				cfg.Server.SocketUsers = append(cfg.Server.SocketUsers, u)
			}
		}
	case "artifacts.dir":
		cfg.Artifacts.Dir = value
	case "artifacts.endpoint", "artifacts.bucket", "artifacts.accessKey", "artifacts.secretKey":
		return fmt.Errorf("config key %q is no longer used: artifacts are kept on the control plane's disk (set artifacts.dir to move them)", key)
	case "worker.vmStorage":
		return fmt.Errorf("config key %q is set with `grove worker storage <folder>`, which first waits until this Mac runs no VM", key)
	case "fleet":
		cfg.Fleet = value
	case "tailscale.authKey":
		return fmt.Errorf("config key %q is no longer used: worker VMs no longer join the tailnet, they reach Nomad through their host Mac", key)
	default:
		return fmt.Errorf("unknown config key %q", key)
	}

	return nil
}

// readConfigValue reads one value from r for `grove config set <key> -`: everything up to EOF,
// minus the trailing newline a pipe or `echo` adds. An empty value is refused rather than
// silently clearing the key.
func readConfigValue(r io.Reader) (string, error) {
	data, err := io.ReadAll(io.LimitReader(r, 64<<10))
	if err != nil {
		return "", fmt.Errorf("read value from stdin: %w", err)
	}
	value := strings.TrimRight(string(data), "\r\n")
	if value == "" {
		return "", errors.New("no value on stdin")
	}
	return value, nil
}
