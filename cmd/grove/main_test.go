package main

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/gm2211/grove/internal/cli"
)

// The test binary doubles as grove: with GROVE_MAIN_HELPER set it runs main() on the given
// arguments, with two extra commands that fail the two ways a command can.
func TestMain(m *testing.M) {
	if os.Getenv("GROVE_MAIN_HELPER") == "1" {
		cli.Root.AddCommand(
			&cobra.Command{Use: "fail-plain", RunE: func(*cobra.Command, []string) error {
				return errors.New("the plain failure")
			}},
			&cobra.Command{Use: "fail-coded", RunE: func(*cobra.Command, []string) error {
				return &cli.ExitError{Code: 7}
			}},
		)
		os.Args = append([]string{"grove"}, strings.Fields(os.Getenv("GROVE_MAIN_ARGS"))...)
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runGrove(t *testing.T, args string) (stderr string, code int) {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "GROVE_MAIN_HELPER=1", "GROVE_MAIN_ARGS="+args)
	var errOut strings.Builder
	cmd.Stderr = &errOut
	err := cmd.Run()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return errOut.String(), 0
	case errors.As(err, &exitErr):
		return errOut.String(), exitErr.ExitCode()
	default:
		t.Fatalf("running grove %s: %v", args, err)
		return "", 0
	}
}

func TestMain_FailedCommandPrintsOneGroveLineAndExitsOne(t *testing.T) {
	stderr, code := runGrove(t, "fail-plain")
	if code != 1 {
		t.Fatalf("exit code %d, want 1; stderr:\n%s", code, stderr)
	}
	if !strings.Contains(stderr, "grove: the plain failure\n") {
		t.Fatalf("stderr has no grove: line:\n%s", stderr)
	}
}

func TestMain_ExitErrorExitsWithItsCodeAndNoGroveLine(t *testing.T) {
	stderr, code := runGrove(t, "fail-coded")
	if code != 7 {
		t.Fatalf("exit code %d, want 7; stderr:\n%s", code, stderr)
	}
	if strings.Contains(stderr, "grove:") {
		t.Fatalf("stderr repeats a grove: line for an ExitError:\n%s", stderr)
	}
}
