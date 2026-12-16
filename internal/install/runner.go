// Package install implements `grove install`'s role bootstrap planner and the checks behind
// `grove doctor`. Every command that could touch the host (brew, launchctl, sudo, tailscale, …)
// goes through the Runner interface so the planner can be exercised in tests (FakeRunner) and so
// --dry-run never executes anything.
package install

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Runner executes external commands. The real implementation shells out; tests use FakeRunner.
type Runner interface {
	// Run executes name with args and returns captured stdout/stderr. err is non-nil on a
	// non-zero exit or if the command could not be started.
	Run(ctx context.Context, name string, args ...string) (stdout string, stderr string, err error)
	// RunWithStdin is like Run but feeds stdin to the process's standard input, for commands that
	// read a secret from stdin rather than accept it as an argument (e.g. `tart login <registry>
	// --password-stdin`) so the secret never lands in argv, a process listing, or a shell history —
	// and, by construction, never in the *args passed to a logged/rendered command line either.
	RunWithStdin(ctx context.Context, stdin string, name string, args ...string) (stdout string, stderr string, err error)
	// RunWithStdinAttached is reserved for a trusted terminal bridge that must remain in the
	// caller's macOS authorization session. The bridge must prevent stdin from reaching or being
	// echoed by the child command directly. StoreKeychainSecret supplies that bridge with expect.
	RunWithStdinAttached(ctx context.Context, stdin string, name string, args ...string) (stdout string, stderr string, err error)
	// RunAttached runs name with the process's own stdin, stdout and stderr, so a child such as
	// sudo can prompt on the terminal. Nothing is captured.
	RunAttached(ctx context.Context, name string, args ...string) error
	// RunStreaming feeds stdin (a secret, say) to the process and passes its stdout and stderr
	// straight through to this process's, for a long child whose progress the operator should
	// watch. Nothing is captured.
	RunStreaming(ctx context.Context, stdin string, name string, args ...string) error
}

// ExecRunner is the real Runner, shelling out via os/exec. In a test binary it refuses the
// programs in hostControl, so a test that reaches it can't touch the machine it runs on.
type ExecRunner struct{}

// hostControl is what starts, stops or reconfigures this machine's own services. A developer's Mac
// is often a live worker too: on 2026-12-15 `go test ./internal/cli ./internal/install` sent its
// Orchard worker a SIGTERM through restartDaemon on every run, which lost that Mac's VMs.
var hostControl = map[string]bool{
	"launchctl": true, "systemctl": true, "kill": true, "pkill": true, "killall": true,
	"sudo": true, "su": true, "pmset": true, "pfctl": true, "brew": true,
}

// refuseInTest is the error for a hostControl program asked for from a test binary, else nil.
func refuseInTest(name string) error {
	if testing.Testing() && hostControl[filepath.Base(name)] {
		return fmt.Errorf("%s: refused, a test must not control this machine's services (use FakeRunner)", name)
	}
	return nil
}

var _ Runner = ExecRunner{}

func (ExecRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	return execRun(ctx, "", false, name, args...)
}

func (ExecRunner) RunWithStdin(ctx context.Context, stdin string, name string, args ...string) (string, string, error) {
	return execRun(ctx, stdin, true, name, args...)
}

func (ExecRunner) RunWithStdinAttached(ctx context.Context, stdin string, name string, args ...string) (string, string, error) {
	if err := refuseInTest(name); err != nil {
		return "", "", err
	}
	// Keychain Authorization Services requires the child to remain attached to a real terminal.
	// expect disables child output before receiving stdin, so attaching its output to /dev/tty
	// cannot echo the supplied secret. This path is intentionally separate from captured runners.
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return "", "", fmt.Errorf("open interactive terminal for Keychain authorization: %w", err)
	}
	defer tty.Close()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Stdout = tty
	cmd.Stderr = tty
	if err := cmd.Run(); err != nil {
		return "", "", fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return "", "", nil
}

func (ExecRunner) RunAttached(ctx context.Context, name string, args ...string) error {
	if err := refuseInTest(name); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func (ExecRunner) RunStreaming(ctx context.Context, stdin string, name string, args ...string) error {
	if err := refuseInTest(name); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func execRun(ctx context.Context, stdin string, detach bool, name string, args ...string) (string, string, error) {
	if err := refuseInTest(name); err != nil {
		return "", "", err
	}
	cmd := exec.CommandContext(ctx, name, args...)
	if env, ok := tailscaleCLIEnv(runtime.GOOS, name, os.Environ()); ok {
		cmd.Env = env
	}
	if stdin != "" {
		// Some macOS tools (notably `security ... -w`) prefer the controlling terminal over
		// cmd.Stdin. Detach secret-consuming children from that terminal so they must consume the
		// provided pipe. This also prevents interactive prompts from hanging unattended setup.
		if detach {
			configureSecretProcess(cmd)
		}
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		err = fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), stderr.String(), err
}

// Call records one Run/RunWithStdin invocation, for assertions in tests. Stdin is empty for a
// plain Run call. String() (and so FakeRunner's Script/CalledWith keying) deliberately ignores
// Stdin, so a secret fed via RunWithStdin never needs to appear in a scripted command line.
type Call struct {
	Name  string
	Args  []string
	Stdin string
	// Attached marks a RunAttached call.
	Attached bool
	// Streamed marks a RunStreaming call.
	Streamed bool
}

// String renders the call the way it would appear on a shell line, e.g. "brew install tart".
func (c Call) String() string {
	if len(c.Args) == 0 {
		return c.Name
	}
	return c.Name + " " + strings.Join(c.Args, " ")
}

// FakeResult is a canned response for one command (matched by name+args prefix, see FakeRunner).
type FakeResult struct {
	Stdout string
	Stderr string
	Err    error
}

// FakeRunner is a Runner for tests: it records every call and returns a scripted result, keyed by
// the command line joined with spaces. Unscripted commands succeed with empty output by default,
// unless NoDefault is set, in which case they return an error.
type FakeRunner struct {
	Calls     []Call
	Results   map[string]FakeResult
	NoDefault bool
}

var _ Runner = (*FakeRunner)(nil)

// NewFakeRunner returns an empty FakeRunner.
func NewFakeRunner() *FakeRunner {
	return &FakeRunner{Results: map[string]FakeResult{}}
}

// Script registers the result for an exact "name arg1 arg2 ..." command line.
func (f *FakeRunner) Script(cmdLine string, result FakeResult) {
	if f.Results == nil {
		f.Results = map[string]FakeResult{}
	}
	f.Results[cmdLine] = result
}

func (f *FakeRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	return f.run(Call{Name: name, Args: args})
}

func (f *FakeRunner) RunWithStdin(_ context.Context, stdin string, name string, args ...string) (string, string, error) {
	return f.run(Call{Name: name, Args: args, Stdin: stdin})
}

func (f *FakeRunner) RunWithStdinAttached(_ context.Context, stdin string, name string, args ...string) (string, string, error) {
	return f.run(Call{Name: name, Args: args, Stdin: stdin})
}

func (f *FakeRunner) RunAttached(_ context.Context, name string, args ...string) error {
	_, _, err := f.run(Call{Name: name, Args: args, Attached: true})
	return err
}

func (f *FakeRunner) RunStreaming(_ context.Context, stdin string, name string, args ...string) error {
	_, _, err := f.run(Call{Name: name, Args: args, Stdin: stdin, Streamed: true})
	return err
}

func (f *FakeRunner) run(call Call) (string, string, error) {
	f.Calls = append(f.Calls, call)
	if res, ok := f.Results[call.String()]; ok {
		return res.Stdout, res.Stderr, res.Err
	}
	if f.NoDefault {
		return "", "", fmt.Errorf("fake runner: no script for %q", call.String())
	}
	return "", "", nil
}

// CalledWith reports whether any recorded call's rendered command line equals cmdLine.
func (f *FakeRunner) CalledWith(cmdLine string) bool {
	for _, c := range f.Calls {
		if c.String() == cmdLine {
			return true
		}
	}
	return false
}

// StdinFor returns the stdin fed to the most recent recorded call whose rendered command line
// equals cmdLine, and whether any such call was recorded at all. Useful for asserting a secret
// went over stdin (RunWithStdin) rather than appearing in Call.Args.
func (f *FakeRunner) StdinFor(cmdLine string) (string, bool) {
	for i := len(f.Calls) - 1; i >= 0; i-- {
		if f.Calls[i].String() == cmdLine {
			return f.Calls[i].Stdin, true
		}
	}
	return "", false
}

// tailscaleCLIEnv returns the environment to run the macOS Tailscale app's binary in as a CLI.
// That binary (/Applications/Tailscale.app/Contents/MacOS/Tailscale) acts as the CLI only when
// it looks started from a shell, which it judges by SHLVL; under launchd (the broker and the
// worker install its self-update runs) there is none, so it tries to start the GUI, prints
// "The Tailscale GUI failed to start" and every `tailscale status --json` fails to parse.
// ok is false when nothing needs changing.
func tailscaleCLIEnv(goos, name string, environ []string) (env []string, ok bool) {
	if goos != "darwin" || !strings.EqualFold(filepath.Base(name), "tailscale") {
		return nil, false
	}
	for _, kv := range environ {
		if strings.HasPrefix(kv, "SHLVL=") {
			return nil, false
		}
	}
	return append(append([]string(nil), environ...), "SHLVL=1"), true
}
