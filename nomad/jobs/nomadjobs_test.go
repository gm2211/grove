package nomadjobs

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"text/template"
	"time"

	nomadapi "github.com/hashicorp/nomad/api"
	"github.com/hashicorp/nomad/jobspec2"
)

// renderData mirrors the fields the grove server is expected to supply when rendering a job
// template (see README.md). CPU/Memory are optional — each template falls back to a default when
// they're zero.
type renderData struct {
	Kind        string
	Pool        string
	CPU         int
	Memory      int
	RunnerImage string
	GroveBin    string
	Slots       int
	OS          string
	NodePool    string
	Xcode       bool
	GPU         string
	Machines    bool
	GPUMinMiB   int
}

// MacOS mirrors internal/dispatch templateData.MacOS.
func (d renderData) MacOS() bool { return d.OS == "darwin" || d.Pool == "macos" }

func render(t *testing.T, file string, data renderData) string {
	t.Helper()
	if data.RunnerImage == "" {
		data.RunnerImage = "ghcr.io/gm2211/grove-runner:latest"
	}
	tmpl, err := template.New(file).ParseFS(FS, file)
	if err != nil {
		t.Fatalf("parse %s: %v", file, err)
	}
	var sb strings.Builder
	if err := tmpl.ExecuteTemplate(&sb, file, data); err != nil {
		t.Fatalf("execute %s: %v", file, err)
	}
	return sb.String()
}

func TestRenderAllKindsAndPools(t *testing.T) {
	files := map[string]string{
		"build": "build.nomad.hcl",
		"agent": "agent.nomad.hcl",
		"shell": "shell.nomad.hcl",
	}
	pools := []string{"linux", "macos"}

	for kind, file := range files {
		for _, pool := range pools {
			t.Run(kind+"/"+pool, func(t *testing.T) {
				out := render(t, file, renderData{Kind: kind, Pool: pool})

				wantJob := `job "grove-` + kind + `-` + pool + `"`
				if !strings.Contains(out, wantJob) {
					t.Errorf("rendered %s/%s missing job name %q\n---\n%s", kind, pool, wantJob, out)
				}

				if !strings.Contains(out, `${meta.pool}`) {
					t.Errorf("rendered %s/%s missing ${meta.pool} constraint attribute\n---\n%s", kind, pool, out)
				}
				if !strings.Contains(out, `value     = "`+pool+`"`) {
					t.Errorf("rendered %s/%s constraint value missing pool %q\n---\n%s", kind, pool, pool, out)
				}

				// Driver must match the pool: macos -> raw_exec, everything else -> docker.
				if pool == "macos" {
					if !strings.Contains(out, `driver = "raw_exec"`) {
						t.Errorf("rendered %s/%s expected raw_exec driver\n---\n%s", kind, pool, out)
					}
					if strings.Contains(out, `driver = "docker"`) {
						t.Errorf("rendered %s/%s unexpectedly contains docker driver\n---\n%s", kind, pool, out)
					}
				} else {
					if !strings.Contains(out, `driver = "docker"`) {
						t.Errorf("rendered %s/%s expected docker driver\n---\n%s", kind, pool, out)
					}
					if strings.Contains(out, `driver = "raw_exec"`) {
						t.Errorf("rendered %s/%s unexpectedly contains raw_exec driver\n---\n%s", kind, pool, out)
					}
				}

				// Shared dispatch contract, identical across kinds/pools.
				for _, want := range []string{
					`payload       = "required"`,
					`meta_required = ["requester"]`,
					`meta_optional = ["repo", "ref", "env_json", "timeout_seconds", "grove_meta_json", "artifact_prefix", "image", "task_image", "retry_lost", "toolchain_json", "toolchain_hash"]`,
					`attempts = 0`, // reschedule/restart
					`dispatch_payload`,
					`destination = "local/run.sh"`,
				} {
					if !strings.Contains(out, want) {
						t.Errorf("rendered %s/%s missing %q\n---\n%s", kind, pool, want, out)
					}
				}

				// The payload lands in the source task for kinds that clone, else in main.
				wantPayloadFile := `file = "request"`
				if kind == "shell" {
					wantPayloadFile = `file = "script.sh"`
				}
				if !strings.Contains(out, wantPayloadFile) {
					t.Errorf("rendered %s/%s missing %q", kind, pool, wantPayloadFile)
				}

				// kind-specific shape.
				switch kind {
				case "agent":
					if !strings.Contains(out, `kill_timeout = "10m"`) {
						t.Errorf("rendered agent/%s missing kill_timeout = \"10m\"", pool)
					}
				case "build":
					// Artifacts live on the control plane's disk; a shared VM never uploads
					// them and is never handed object-store credentials.
					for _, gone := range []string{"mc alias", "mc cp", "ARTIFACT_ENDPOINT", "ARTIFACT_SECRET_KEY"} {
						if strings.Contains(out, gone) {
							t.Errorf("rendered build/%s still uploads artifacts from the VM (%q)", pool, gone)
						}
					}
				case "shell":
					if strings.Contains(out, "git clone --depth") {
						t.Errorf("rendered shell/%s unexpectedly clones a repo", pool)
					}
				}
			})
		}
	}
}

func TestRenderRespectsCPUAndMemoryOverrides(t *testing.T) {
	out := render(t, "build.nomad.hcl", renderData{Kind: "build", Pool: "linux", CPU: 8000, Memory: 16384})
	if !strings.Contains(out, "cpu    = 8000") {
		t.Errorf("expected overridden cpu, got:\n%s", out)
	}
	if !strings.Contains(out, "memory = 16384") {
		t.Errorf("expected overridden memory, got:\n%s", out)
	}
}

func TestRenderDefaultsCPUAndMemoryWhenZero(t *testing.T) {
	out := render(t, "shell.nomad.hcl", renderData{Kind: "shell", Pool: "macos"})
	if !strings.Contains(out, "cpu    = 2000") {
		t.Errorf("expected default cpu 2000, got:\n%s", out)
	}
	if !strings.Contains(out, "memory = 4096") {
		t.Errorf("expected default memory 4096, got:\n%s", out)
	}
}

// dockerRunMarkers maps each kind to the nested-`docker run` invocation form it uses in run.sh
// ("build" uses plain `docker run --rm`, "agent"/"shell" use `exec docker run --rm` since their
// run.sh replaces the shell process instead of capturing an exit code).
var dockerRunMarkers = map[string]string{
	"build": "docker run --rm",
	"agent": "exec docker run --rm",
	"shell": "exec docker run --rm",
}

// TestRenderNeverMountsDockerSocket asserts that no kind's docker-driver ("linux") task mounts the
// VM's docker socket or attempts a nested `docker run`: the socket would give the job root on the
// guest, past the fence that keeps jobs off home networks.
func TestRenderNeverMountsDockerSocket(t *testing.T) {
	files := map[string]string{
		"build": "build.nomad.hcl",
		"agent": "agent.nomad.hcl",
		"shell": "shell.nomad.hcl",
	}
	for kind, file := range files {
		t.Run(kind, func(t *testing.T) {
			out := render(t, file, renderData{Kind: kind, Pool: "linux"})
			if strings.Contains(out, "/var/run/docker.sock") {
				t.Errorf("rendered %s/linux unexpectedly mounts the docker socket\n---\n%s", kind, out)
			}
			if strings.Contains(out, dockerRunMarkers[kind]) {
				t.Errorf("rendered %s/linux unexpectedly attempts a nested docker run\n---\n%s", kind, out)
			}
		})
	}
}

// TestRenderedHCLParsesWithJobspec2 is the real regression test for the bash-vs-HCL interpolation
// bug: `grove serve` calls EnsureJobs (internal/dispatch/nomadjobs.go), which renders each
// nomad/jobs/*.nomad.hcl template and registers it with Nomad. Every bash expansion inside the
// embedded run.sh `template { data = <<-EOF ... EOF }` heredoc (e.g. `${NOMAD_META_x:-default}`)
// is, syntactically, also valid Nomad HCL2 template interpolation — so an un-escaped `${` there
// breaks parsing at registration time (see docs/JOBS.md "HCL escaping"). This parses every
// rendered template with Nomad's own jobspec2 library (the same parser `nomad job validate`/
// `nomad job run` use) offline, so a future edit that reintroduces an unescaped `${` fails `go
// test` instead of only failing at `grove serve` runtime against a live Nomad cluster.
func TestRenderedHCLParsesWithJobspec2(t *testing.T) {
	files := map[string]string{
		"build": "build.nomad.hcl",
		"agent": "agent.nomad.hcl",
		"shell": "shell.nomad.hcl",
	}
	pools := []string{"linux", "macos"}

	for kind, file := range files {
		for _, pool := range pools {
			{
				name := kind + "/" + pool
				t.Run(name, func(t *testing.T) {
					hcl := render(t, file, renderData{
						Kind: kind,
						Pool: pool,
					})

					job, err := jobspec2.ParseWithConfig(&jobspec2.ParseConfig{
						Path:    "job.hcl",
						Body:    []byte(hcl),
						AllowFS: false,
					})
					if err != nil {
						t.Fatalf("jobspec2 failed to parse rendered %s (pool=%s): %v\n---\n%s", file, pool, err, hcl)
					}

					wantID := "grove-" + kind + "-" + pool
					if job.ID == nil || *job.ID != wantID {
						gotID := "<nil>"
						if job.ID != nil {
							gotID = *job.ID
						}
						t.Errorf("job.ID = %q, want %q", gotID, wantID)
					}

					if len(job.TaskGroups) != 1 {
						t.Fatalf("expected exactly one group, got %d", len(job.TaskGroups))
					}
					// Nomad must never replace a lost allocation itself: grove reruns lost jobs within
					// its budget and quarantine (internal/dispatch reschedule.go).
					if d := job.TaskGroups[0].Disconnect; d == nil || d.Replace == nil || *d.Replace || d.LostAfter == nil || *d.LostAfter < 12*time.Hour {
						t.Errorf("group disconnect = %+v, want replace = false and a lost_after of hours", d)
					}
					tasks := map[string]*nomadapi.Task{}
					var names []string
					for _, task := range job.TaskGroups[0].Tasks {
						tasks[task.Name] = task
						names = append(names, task.Name)
					}
					// A macOS job has a root task on each side of main: the one before it
					// (source, or a shell job's prepare) and cleanup after it. See macjobs_test.go.
					first := "source"
					if kind == "shell" {
						first = "prepare"
					}
					var wantNames []string
					if kind != "shell" || pool == "macos" {
						wantNames = append(wantNames, first)
					}
					wantNames = append(wantNames, "main")
					if pool == "macos" {
						wantNames = append(wantNames, "cleanup")
					}
					if strings.Join(names, ",") != strings.Join(wantNames, ",") {
						t.Fatalf("tasks = %v, want %v", names, wantNames)
					}

					wantDriver := "docker"
					if pool == "macos" {
						wantDriver = "raw_exec"
					}
					for _, task := range tasks {
						if task.Driver != wantDriver {
							t.Errorf("task %s driver = %q, want %q", task.Name, task.Driver, wantDriver)
						}
					}

					main := tasks["main"]
					// macOS jobs never run the caller's script as root, whatever the kind: with
					// no `user`, raw_exec runs the task as the VM's Nomad client, which is root.
					// A Linux build's main task is root in its container whatever its image's
					// USER says (job environments).
					wantUser := ""
					if pool == "macos" {
						wantUser = "_grovejob"
					} else if kind == "build" {
						wantUser = "root"
					}
					if main.User != wantUser {
						t.Errorf("main task user = %q, want %q", main.User, wantUser)
					}
					if kind == "shell" {
						// No source task: main takes the script itself.
						if main.DispatchPayload == nil || main.DispatchPayload.File != "script.sh" {
							t.Errorf("shell main dispatch_payload = %+v, want file \"script.sh\"", main.DispatchPayload)
						}
						return
					}
					// Only the source task may receive the payload (it carries the clone token),
					// and only it runs before main.
					if main.DispatchPayload != nil {
						t.Error("main task declares dispatch_payload; the clone token would reach the caller's script")
					}
					source := tasks["source"]
					if source.DispatchPayload == nil || source.DispatchPayload.File != "request" {
						t.Errorf("source task dispatch_payload = %+v, want file \"request\"", source.DispatchPayload)
					}
					if source.Lifecycle == nil || source.Lifecycle.Hook != "prestart" || source.Lifecycle.Sidecar {
						t.Errorf("source task lifecycle = %+v, want a non-sidecar prestart", source.Lifecycle)
					}
					if source.User != "" {
						t.Errorf("source task user = %q, want the agent's own (root) user", source.User)
					}
				})
			}
		}
	}
}

// runRunSH writes runSH and scriptBody to a fresh NOMAD_TASK_DIR-shaped temp dir and executes
// run.sh with /bin/bash, the same way raw_exec (macOS) and the docker driver's
// args = ["${NOMAD_TASK_DIR}/run.sh"] invoke it in production. It returns the process's real exit
// code (extracted from *exec.ExitError, not the Go-side error), combined stdout+stderr, and how
// long the run took.
func runRunSH(t *testing.T, runSH, scriptBody, timeoutSeconds string) (code int, output string, elapsed time.Duration) {
	t.Helper()
	// Nomad's layout: <task>/local is NOMAD_TASK_DIR and <task>/tmp the task's temp directory,
	// which the macOS run.sh exports as TMPDIR.
	root := t.TempDir()
	dir := filepath.Join(root, "main", "local")
	for _, d := range []string{dir, filepath.Join(root, "main", "tmp")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "script.sh"), []byte(scriptBody), 0o755); err != nil {
		t.Fatalf("write script.sh: %v", err)
	}
	runPath := filepath.Join(dir, "run.sh")
	if err := os.WriteFile(runPath, []byte(runSH), 0o755); err != nil {
		t.Fatalf("write run.sh: %v", err)
	}

	// The job's own home, which the macOS job's root prestart task makes.
	alloc := filepath.Join(root, "alloc")
	if err := os.MkdirAll(filepath.Join(alloc, "data", "grove", "home"), 0o700); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("/bin/bash", runPath)
	cmd.Env = append(os.Environ(),
		"NOMAD_TASK_DIR="+dir,
		"NOMAD_ALLOC_DIR="+alloc,
		"NOMAD_META_timeout_seconds="+timeoutSeconds,
	)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out

	start := time.Now()
	err := cmd.Run()
	elapsed = time.Since(start)

	if err == nil {
		return 0, out.String(), elapsed
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), out.String(), elapsed
	}
	t.Fatalf("run run.sh: %v\noutput:\n%s", err, out.String())
	return -1, out.String(), elapsed
}

// renderedRunSH renders file for (kind, pool) and returns the real, HCL-unescaped run.sh body —
// i.e. the same string Nomad would write to ${NOMAD_TASK_DIR}/run.sh at dispatch time. It goes
// through jobspec2 (not the raw Go-template output used elsewhere in this file) specifically
// because `$${...}` only collapses to `${...}` during HCL2 parsing (see docs/JOBS.md "HCL
// escaping") — executing the raw template output directly would leave literal `$${` sequences
// bash would misinterpret as `$$` (the shell's own PID) followed by stray `{...}` text.
func renderedRunSH(t *testing.T, file string, data renderData) string {
	t.Helper()
	hcl := render(t, file, data)
	job, err := jobspec2.ParseWithConfig(&jobspec2.ParseConfig{
		Path:    "job.hcl",
		Body:    []byte(hcl),
		AllowFS: false,
	})
	if err != nil {
		t.Fatalf("jobspec2 failed to parse rendered %s: %v", file, err)
	}
	return taskScript(t, job, file, "main")
}

// taskScript returns the single embedded template body of the named task in a parsed job.
func taskScript(t *testing.T, job *nomadapi.Job, file, name string) string {
	t.Helper()
	for _, task := range job.TaskGroups[0].Tasks {
		if task.Name != name {
			continue
		}
		if len(task.Templates) != 1 || task.Templates[0].EmbeddedTmpl == nil {
			t.Fatalf("rendered %s: expected exactly one template with embedded data on task %q", file, task.Name)
		}
		return *task.Templates[0].EmbeddedTmpl
	}
	t.Fatalf("rendered %s: no task %q", file, name)
	return ""
}

// TestRunSHPortableTimeout is the regression test for the live defect this fix addresses: a
// `shell` job dispatched to a macOS (raw_exec) node failed every time with exit 127
// ("…/run.sh: line N: exec: timeout: not found") because GNU coreutils' `timeout(1)` does not
// exist on stock macOS. run.sh's run_with_timeout() prefers the real `timeout` when the host has
// one, and otherwise runs the command in the background under a watchdog. This test extracts the
// real run.sh body (via renderedRunSH, so it exercises exactly what Nomad would run) and executes
// it directly with /bin/bash against a temp script — on a host with `timeout` on PATH this
// exercises run_with_timeout's fast path, and on one without it (e.g. a stock macOS runner, the
// scenario that was broken) it exercises the watchdog fallback. Both must satisfy the same
// contract: propagate the script's real exit code, and exit 124 on a timeout so
// internal/dispatch's 124 -> Job.TimedOut mapping keeps working regardless of which path ran.
func TestRunSHPortableTimeout(t *testing.T) {
	runSH := renderedRunSH(t, "shell.nomad.hcl", renderData{Kind: "shell", Pool: "macos"})

	t.Run("exits 0 and echoes", func(t *testing.T) {
		code, out, _ := runRunSH(t, runSH, "#!/bin/bash\necho hello-from-script\n", "60")
		if code != 0 {
			t.Fatalf("exit code = %d, want 0; output:\n%s", code, out)
		}
		if !strings.Contains(out, "hello-from-script") {
			t.Fatalf("output missing expected echo; output:\n%s", out)
		}
	})

	t.Run("propagates a non-timeout exit code", func(t *testing.T) {
		code, out, _ := runRunSH(t, runSH, "#!/bin/bash\nexit 3\n", "60")
		if code != 3 {
			t.Fatalf("exit code = %d, want 3; output:\n%s", code, out)
		}
	})

	t.Run("times out and exits 124", func(t *testing.T) {
		code, out, elapsed := runRunSH(t, runSH, "#!/bin/bash\nsleep 30\n", "1")
		if code != 124 {
			t.Fatalf("exit code = %d, want 124; output:\n%s", code, out)
		}
		if elapsed > 3*time.Second {
			t.Fatalf("timeout took %s, want well under the 30s sleep (watchdog fires ~1s after T, plus up to a 10s SIGKILL grace only if SIGTERM didn't work)", elapsed)
		}
	})
}

// TestRunSHWatchdogLetsGoOfTheOutput: killing the portable watchdog leaves its `sleep` running for the
// job's whole timeout. That sleep must not hold the job's output open, or whoever reads the output to
// its end waits an hour for a job that took a second. `timeout` is hidden, as on a macOS VM.
func TestRunSHWatchdogLetsGoOfTheOutput(t *testing.T) {
	bin := t.TempDir()
	for _, tool := range []string{"bash", "mktemp", "ps", "rm", "sleep"} {
		path := "/bin/" + tool // the system's own, whatever this PATH puts first
		if _, err := os.Stat(path); err != nil {
			path = "/usr/bin/" + tool
		}
		if err := os.Symlink(path, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	for _, kind := range []string{"build", "agent", "shell"} {
		t.Run(kind, func(t *testing.T) {
			runSH := renderedRunSH(t, kind+".nomad.hcl", renderData{Kind: kind, Pool: "macos"})
			from := strings.Index(runSH, "run_with_timeout() {")
			if from < 0 {
				t.Fatal("run.sh has no run_with_timeout")
			}
			length := strings.Index(runSH[from:], "\n}\n")
			if length < 0 {
				t.Fatal("run_with_timeout has no end")
			}
			// The command outlasts the watchdog's start, so its sleep is running when it is killed.
			script := "set -euo pipefail\n" + runSH[from:from+length] + "\n}\nrun_with_timeout 20 bash -c 'sleep 1; echo done'\n"
			start := time.Now()
			out, err := exec.Command("/bin/bash", "-c", script).CombinedOutput()
			if err != nil || strings.TrimSpace(string(out)) != "done" {
				t.Fatalf("%v\n%s", err, out)
			}
			if took := time.Since(start); took > 10*time.Second {
				t.Errorf("the output stayed open for %s after a 1s command", took)
			}
		})
	}
}

// fakeGit stands in for git in TestSourceTaskKeepsCloneTokenFromScript: `clone` records its argv,
// its GROVE_CLONE_TOKEN and what its credential helper answers, then creates the destination (or
// fails like a missing repository when FAKE_GIT_FAIL is set); every other subcommand succeeds.
const fakeGit = `#!/bin/bash
args=("$@")
helper=""
i=0
while [ $i -lt ${#args[@]} ]; do
  case "${args[$i]}" in
    -c) case "${args[$((i+1))]}" in credential.https://github.com.helper=?*) helper="${args[$((i+1))]#credential.https://github.com.helper=}" ;; esac; i=$((i+2)) ;;
    -C) i=$((i+2)) ;;
    *) break ;;
  esac
done
[ "${args[$i]}" = clone ] || exit 0
printf '%s\n' "$@" > "$FAKE_GIT_LOG.argv"
printf '%s' "${GROVE_CLONE_TOKEN:-}" > "$FAKE_GIT_LOG.env"
if [ -n "$helper" ]; then
  sh -c "${helper#!} get" > "$FAKE_GIT_LOG.helper"
fi
if [ -n "${FAKE_GIT_FAIL:-}" ]; then
  echo "fatal: repository not found" >&2
  exit 128
fi
mkdir -p "${@: -1}"
`

// TestSourceTaskKeepsCloneTokenFromScript runs the real source.sh and run.sh (as rendered for
// Nomad) back to back, the way a build allocation does: the clone gets the token, while the
// caller's script sees it in no environment variable, argv or file it can read.
func TestSourceTaskKeepsCloneTokenFromScript(t *testing.T) {
	const token = "ghp_armed_secret"
	job, err := jobspec2.ParseWithConfig(&jobspec2.ParseConfig{
		Path: "job.hcl", Body: []byte(render(t, "build.nomad.hcl", renderData{Kind: "build", Pool: "linux"})),
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	sourceSH := taskScript(t, job, "build.nomad.hcl", "source")
	runSH := taskScript(t, job, "build.nomad.hcl", "main")

	run := func(t *testing.T, payload string, extraEnv ...string) (alloc, gitLog string, code int, out string) {
		t.Helper()
		root := t.TempDir()
		alloc = filepath.Join(root, "alloc")
		sourceDir := filepath.Join(root, "source", "local")
		mainDir := filepath.Join(root, "main", "local")
		bin := filepath.Join(root, "bin")
		for _, dir := range []string{alloc, sourceDir, mainDir, bin} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		write := func(path, body string) {
			if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		write(filepath.Join(bin, "git"), fakeGit)
		write(filepath.Join(sourceDir, "request"), payload)
		write(filepath.Join(sourceDir, "source.sh"), sourceSH)
		write(filepath.Join(mainDir, "run.sh"), runSH)
		gitLog = filepath.Join(root, "git")

		env := append(os.Environ(),
			"PATH="+bin+":"+os.Getenv("PATH"),
			"NOMAD_ALLOC_DIR="+alloc,
			"NOMAD_META_repo=https://github.com/gm2211/private",
			"NOMAD_META_env_json={\"CI\":\"1\"}",
			"FAKE_GIT_LOG="+gitLog,
		)
		env = append(env, extraEnv...)

		source := exec.Command("/bin/bash", filepath.Join(sourceDir, "source.sh"))
		source.Env = append(env, "NOMAD_TASK_DIR="+sourceDir)
		if b, err := source.CombinedOutput(); err != nil {
			t.Fatalf("source.sh: %v\n%s", err, b)
		}
		if _, err := os.Stat(filepath.Join(sourceDir, "request")); !os.IsNotExist(err) {
			t.Fatalf("source.sh left the payload behind (stat err %v)", err)
		}

		main := exec.Command("/bin/bash", filepath.Join(mainDir, "run.sh"))
		main.Env = append(env, "NOMAD_TASK_DIR="+mainDir)
		// A file, not a pipe: where the host has no timeout(1) (macOS), run.sh's watchdog leaves a
		// `sleep` behind that would hold a pipe open, and Run would wait on it.
		outFile, err := os.Create(filepath.Join(root, "main.out"))
		if err != nil {
			t.Fatal(err)
		}
		defer outFile.Close()
		main.Stdout, main.Stderr = outFile, outFile
		err = main.Run()
		var exitErr *exec.ExitError
		switch {
		case err == nil:
		case errors.As(err, &exitErr):
			code = exitErr.ExitCode()
		default:
			t.Fatalf("run.sh: %v", err)
		}
		got, _ := os.ReadFile(outFile.Name())
		return alloc, gitLog, code, string(got)
	}

	t.Run("token reaches the clone only", func(t *testing.T) {
		script := "echo in-checkout=$(basename \"$PWD\"); env\n"
		alloc, gitLog, code, out := run(t, "grove-payload/1\n"+token+"\n"+script)
		if code != 0 {
			t.Fatalf("run.sh exit = %d\n%s", code, out)
		}
		if !strings.Contains(out, "in-checkout=work") || !strings.Contains(out, "CI=1") {
			t.Fatalf("script did not run in the checkout with the caller's env:\n%s", out)
		}
		if strings.Contains(out, token) {
			t.Fatalf("the caller's script saw the clone token:\n%s", out)
		}
		filepath.Walk(alloc, func(path string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() {
				if b, _ := os.ReadFile(path); strings.Contains(string(b), token) {
					t.Errorf("%s holds the clone token", path)
				}
			}
			return nil
		})
		argv, _ := os.ReadFile(gitLog + ".argv")
		if strings.Contains(string(argv), token) {
			t.Fatalf("the token was on git's command line: %s", argv)
		}
		if !strings.Contains(string(argv), "--\nhttps://github.com/gm2211/private\n") {
			t.Fatalf("clone did not end options before the repo URL: %s", argv)
		}
		if b, _ := os.ReadFile(gitLog + ".env"); string(b) != token {
			t.Fatalf("clone env token = %q, want the armed token", b)
		}
		if b, _ := os.ReadFile(gitLog + ".helper"); !strings.Contains(string(b), "password="+token) {
			t.Fatalf("credential helper answered %q", b)
		}
	})

	t.Run("helper answers only for the repo's host", func(t *testing.T) {
		_, gitLog, code, out := run(t, "grove-payload/1\n"+token+"\ntrue\n")
		if code != 0 {
			t.Fatalf("run.sh exit = %d\n%s", code, out)
		}
		argv, _ := os.ReadFile(gitLog + ".argv")
		if !strings.HasPrefix(string(argv), "-c\ncredential.helper=\n-c\ncredential.https://github.com.helper=!f()") {
			t.Fatalf("clone argv = %s, want helpers reset, then grove's helper for github.com only", argv)
		}
		if strings.Count(string(argv), "helper=!f()") != 1 {
			t.Fatalf("clone argv = %s, want grove's helper set once, never for every host", argv)
		}
	})

	t.Run("a token is never used with a host that isn't a plain name", func(t *testing.T) {
		for _, repo := range []string{
			"https://user@github.com/gm2211/private",
			"https://github.com.helper=x/gm2211/private",
			"https://[::1]/gm2211/private",
			"https:///gm2211/private",
			"https://github.com:x/gm2211/private",
		} {
			_, gitLog, code, out := run(t, "grove-payload/1\n"+token+"\necho should-not-run\n", "NOMAD_META_repo="+repo)
			if code != 2 || !strings.Contains(out, "plain host name") || strings.Contains(out, "should-not-run") {
				t.Errorf("%s: run.sh exit = %d, output %q", repo, code, out)
			}
			if _, err := os.Stat(gitLog + ".argv"); err == nil {
				t.Errorf("%s: git clone ran", repo)
			}
		}
	})

	t.Run("a port stays part of the host the helper is set for", func(t *testing.T) {
		_, gitLog, code, out := run(t, "grove-payload/1\n"+token+"\ntrue\n", "NOMAD_META_repo=https://ghe.example.com:8443/o/r")
		if code != 0 {
			t.Fatalf("run.sh exit = %d\n%s", code, out)
		}
		if argv, _ := os.ReadFile(gitLog + ".argv"); !strings.Contains(string(argv), "-c\ncredential.https://ghe.example.com:8443.helper=!f()") {
			t.Fatalf("clone argv = %s", argv)
		}
	})

	t.Run("caller env token still clones", func(t *testing.T) {
		_, gitLog, code, out := run(t, "grove-payload/1\n\ntrue\n", "NOMAD_META_env_json={\"GH_TOKEN\":\"ghp_caller\"}")
		if code != 0 {
			t.Fatalf("run.sh exit = %d\n%s", code, out)
		}
		if b, _ := os.ReadFile(gitLog + ".env"); string(b) != "ghp_caller" {
			t.Fatalf("clone env token = %q, want the caller's", b)
		}
	})

	t.Run("failed clone shows in the job's output and exit code", func(t *testing.T) {
		_, _, code, out := run(t, "grove-payload/1\n"+token+"\necho should-not-run\n", "FAKE_GIT_FAIL=1")
		if code != 128 {
			t.Fatalf("run.sh exit = %d, want git's 128\n%s", code, out)
		}
		if !strings.Contains(out, "repository not found") || strings.Contains(out, "should-not-run") {
			t.Fatalf("output = %q", out)
		}
	})

	// A shared pool's job gets a placeholder for the armed credential; the worker's broker swaps
	// the real token in, so git goes through the broker and trusts its CA, and nothing else.
	const placeholder = "gph1_lucw5l3spgq5i5jcf5vqc7m6bdxuerpyaktio2rsbshgpmoizkzq"
	const brokerCA = "TUlJQnJva2VyQ0FmYWtlYmFzZTY0"
	t.Run("a placeholder clones through the broker", func(t *testing.T) {
		alloc, gitLog, code, out := run(t, "grove-payload/1\n"+placeholder+"\ntrue\n",
			"GROVE_BROKER=http://192.168.64.1:3128", "GROVE_BROKER_CA="+brokerCA)
		if code != 0 {
			t.Fatalf("run.sh exit = %d\n%s", code, out)
		}
		argv, _ := os.ReadFile(gitLog + ".argv")
		if !strings.Contains(string(argv), "-c\nhttp.proxy=http://192.168.64.1:3128\n") {
			t.Fatalf("clone argv = %s, want the broker as git's proxy", argv)
		}
		_, after, ok := strings.Cut(string(argv), "-c\nhttp.sslCAInfo=")
		if !ok {
			t.Fatalf("clone argv = %s, want the broker's CA bundle", argv)
		}
		bundle, _, _ := strings.Cut(after, "\n")
		b, err := os.ReadFile(bundle)
		if err != nil || !strings.Contains(string(b), "-----BEGIN CERTIFICATE-----\n"+brokerCA+"\n-----END CERTIFICATE-----") {
			t.Fatalf("CA bundle %s = %q (%v), want the broker's CA", bundle, b, err)
		}
		if strings.HasPrefix(bundle, alloc) {
			t.Fatalf("CA bundle %s is in the alloc dir the job's script can change", bundle)
		}
		if b, _ := os.ReadFile(gitLog + ".helper"); !strings.Contains(string(b), "password="+placeholder) {
			t.Fatalf("credential helper answered %q, want the placeholder", b)
		}
	})

	t.Run("a placeholder on a VM with no broker fails closed", func(t *testing.T) {
		for _, env := range [][]string{
			nil,
			{"GROVE_BROKER=${meta.grove_broker}", "GROVE_BROKER_CA=${meta.grove_broker_ca}"},
			{"GROVE_BROKER=http://192.168.64.1:3128", "GROVE_BROKER_CA=not base64!"},
			{"GROVE_BROKER=http://evil.example:8080", "GROVE_BROKER_CA=" + brokerCA},
		} {
			_, gitLog, code, out := run(t, "grove-payload/1\n"+placeholder+"\necho should-not-run\n", env...)
			if code != 128 || !strings.Contains(out, "credential broker") || strings.Contains(out, "should-not-run") {
				t.Errorf("%v: run.sh exit = %d, output %q", env, code, out)
			}
			if _, err := os.Stat(gitLog + ".argv"); err == nil {
				t.Errorf("%v: git clone ran", env)
			}
		}
	})

	t.Run("a real token never goes through the broker", func(t *testing.T) {
		_, gitLog, code, out := run(t, "grove-payload/1\n"+token+"\ntrue\n",
			"GROVE_BROKER=http://192.168.64.1:3128", "GROVE_BROKER_CA="+brokerCA)
		if code != 0 {
			t.Fatalf("run.sh exit = %d\n%s", code, out)
		}
		if argv, _ := os.ReadFile(gitLog + ".argv"); strings.Contains(string(argv), "http.proxy") {
			t.Fatalf("clone argv = %s: a sealed pool's token must not be sent to a proxy", argv)
		}
	})

	t.Run("non-https repo is refused", func(t *testing.T) {
		_, _, code, out := run(t, "grove-payload/1\n\ntrue\n", "NOMAD_META_repo=git@github.com:gm2211/private.git")
		if code == 0 || !strings.Contains(out, "https://") {
			t.Fatalf("run.sh exit = %d, output %q", code, out)
		}
	})
}

// TestSourceTaskMacOSClonesAsFencedUser runs the macOS source.sh: every git command must run as
// _grovesrc (the user the guest's pf fence keeps off home networks, like the job user), and the
// clone token must reach git only through a file that is gone once the task ends.
func TestSourceTaskMacOSClonesAsFencedUser(t *testing.T) {
	const token = "ghp_armed_secret"
	r := runMacSourceTask(t, "grove-payload/1\n"+token+"\ntrue\n")
	gitLog, sudoLog, tmp := r.gitLog, r.sudoLog, r.tmp
	if b, err := os.ReadFile(gitLog + ".outside"); err == nil {
		t.Fatalf("git must only run as _grovesrc:\n%s", b)
	}
	sudo, _ := os.ReadFile(sudoLog)
	if !strings.Contains(string(sudo), "-u _grovesrc") || strings.Count(string(sudo), " git ") < 2 {
		t.Fatalf("git did not run through sudo -u _grovesrc for every command:\n%s", sudo)
	}
	if strings.Contains(string(sudo), token) {
		t.Fatalf("the token was on sudo's command line:\n%s", sudo)
	}
	if b, _ := os.ReadFile(gitLog + ".helper"); !strings.Contains(string(b), "password="+token) {
		t.Fatalf("credential helper answered %q", b)
	}
	if b, _ := os.ReadFile(gitLog + ".env"); strings.Contains(string(b), token) {
		t.Fatalf("the token reached git's environment through sudo")
	}
	entries, _ := os.ReadDir(tmp)
	if len(entries) != 0 {
		t.Fatalf("the token file was left behind: %v", entries)
	}
}

// On macOS a placeholder clone goes through the broker as _grovesrc, which sudo hands neither
// the job's environment nor root's: the proxy and the CA bundle reach git as -c options, and the
// bundle sits in the token's directory (the one place _grovesrc can read) and goes with it.
func TestSourceTaskMacOSClonesThroughTheBroker(t *testing.T) {
	const placeholder = "gph1_lucw5l3spgq5i5jcf5vqc7m6bdxuerpyaktio2rsbshgpmoizkzq"
	r := runMacSourceTask(t, "grove-payload/1\n"+placeholder+"\ntrue\n",
		"GROVE_BROKER=http://192.168.64.1:3128", "GROVE_BROKER_CA=TUlJQnJva2VyQ0FmYWtlYmFzZTY0")
	argv, _ := os.ReadFile(r.gitLog + ".argv")
	if !strings.Contains(string(argv), "-c\nhttp.proxy=http://192.168.64.1:3128\n") {
		t.Fatalf("clone argv = %s, want the broker as git's proxy", argv)
	}
	_, after, ok := strings.Cut(string(argv), "-c\nhttp.sslCAInfo=")
	bundle, _, _ := strings.Cut(after, "\n")
	if !ok || !strings.Contains(bundle, "/grove-src.") || filepath.Base(bundle) != "broker-ca.pem" {
		t.Fatalf("clone argv = %s, want a CA bundle in the token's directory", argv)
	}
	if _, err := os.Stat(filepath.Dir(bundle)); !os.IsNotExist(err) {
		t.Fatalf("the token's directory %s was left behind (stat err %v)", filepath.Dir(bundle), err)
	}
	if b, _ := os.ReadFile(r.gitLog + ".helper"); !strings.Contains(string(b), "password="+placeholder) {
		t.Fatalf("credential helper answered %q, want the placeholder", b)
	}
	if entries, _ := os.ReadDir(r.tmp); len(entries) != 0 {
		t.Fatalf("the token's directory was left behind: %v", entries)
	}
}

type macSourceTaskRun struct{ gitLog, sudoLog, tmp string }

// runMacSource runs the macOS build source.sh on payload with fake sudo, git and host commands,
// and fails unless it exits 0.
func runMacSourceTask(t *testing.T, payload string, extraEnv ...string) macSourceTaskRun {
	t.Helper()
	job, err := jobspec2.ParseWithConfig(&jobspec2.ParseConfig{
		Path: "job.hcl", Body: []byte(render(t, "build.nomad.hcl", renderData{Kind: "build", Pool: "macos"})),
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	sourceSH := taskScript(t, job, "build.nomad.hcl", "source")

	root := t.TempDir()
	alloc := filepath.Join(root, "alloc")
	sourceDir := filepath.Join(root, "source", "local")
	bin := filepath.Join(root, "bin")
	tmp := filepath.Join(root, "tmp")
	for _, dir := range []string{alloc, sourceDir, bin, tmp} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, body string) {
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	gitLog := filepath.Join(root, "git")
	sudoLog := filepath.Join(root, "sudo.log")
	write(filepath.Join(bin, "git"), strings.Replace(fakeGit, "#!/bin/bash\n", "#!/bin/bash\n[ -n \"${FAKE_UNDER_SUDO:-}\" ] || { echo \"git ran outside sudo: $*\" >> \"$FAKE_GIT_LOG.outside\"; }\n", 1))
	write(filepath.Join(bin, "sudo"), `#!/bin/bash
printf '%s\n' "$*" >> "$FAKE_SUDO_LOG"
while [ $# -gt 0 ]; do case "$1" in -n|-H) shift ;; -u) shift 2 ;; *) break ;; esac; done
# Like sudo's env_reset: the target command gets a fresh environment.
exec env -i PATH="$PATH" FAKE_GIT_LOG="$FAKE_GIT_LOG" FAKE_UNDER_SUDO=1 "$@"
`)
	fakeMacHost(t, bin)
	write(filepath.Join(sourceDir, "request"), payload)
	write(filepath.Join(sourceDir, "source.sh"), withJobsDir(t, sourceSH, filepath.Join(root, "grove-jobs")))

	cmd := exec.Command("/bin/bash", filepath.Join(sourceDir, "source.sh"))
	cmd.Env = append(os.Environ(),
		"PATH="+bin+":"+os.Getenv("PATH"),
		"TMPDIR="+tmp,
		"NOMAD_ALLOC_DIR="+alloc,
		"NOMAD_TASK_DIR="+sourceDir,
		"NOMAD_META_repo=https://github.com/gm2211/private",
		"NOMAD_META_ref=main",
		"NOMAD_ALLOC_ID=alloc1",
		"FAKE_GIT_LOG="+gitLog,
		"FAKE_SUDO_LOG="+sudoLog,
		"FAKE_HOST="+root,
	)
	cmd.Env = append(cmd.Env, extraEnv...)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("source.sh: %v\n%s", err, b)
	}
	if b, _ := os.ReadFile(filepath.Join(alloc, "data", "grove", "source.exit")); strings.TrimSpace(string(b)) != "0" {
		log, _ := os.ReadFile(filepath.Join(alloc, "data", "grove", "source.log"))
		t.Fatalf("source.exit = %q\n%s", b, log)
	}
	return macSourceTaskRun{gitLog: gitLog, sudoLog: sudoLog, tmp: tmp}
}

// TestSandboxTemplate checks the sealed-pool template: one raw_exec task on the control plane's
// sandbox host, running `grove sandbox run` with the pool's settings, and the only task that gets
// the payload.
func TestSandboxTemplate(t *testing.T) {
	for _, kind := range []string{"build", "agent", "shell"} {
		{
			t.Run(kind, func(t *testing.T) {
				hcl := render(t, "sandbox.nomad.hcl", renderData{
					Kind: kind, Pool: "linux", CPU: 1000, Memory: 2048,
					GroveBin: "/opt/homebrew/bin/grove", Slots: 3,
				})
				job, err := jobspec2.ParseWithConfig(&jobspec2.ParseConfig{Path: "job.hcl", Body: []byte(hcl)})
				if err != nil {
					t.Fatalf("parse: %v\n%s", err, hcl)
				}
				if *job.ID != "grove-"+kind+"-linux" {
					t.Errorf("job.ID = %q", *job.ID)
				}
				if len(job.Constraints) != 1 || job.Constraints[0].LTarget != "${meta.grove_sandbox_host}" || job.Constraints[0].RTarget != "true" {
					t.Errorf("constraints = %+v, want only the sandbox host", job.Constraints)
				}
				if job.ParameterizedJob == nil || job.ParameterizedJob.Payload != "required" {
					t.Errorf("parameterized = %+v", job.ParameterizedJob)
				}
				tasks := job.TaskGroups[0].Tasks
				if len(tasks) != 1 || tasks[0].Name != "main" || tasks[0].Driver != "raw_exec" {
					t.Fatalf("tasks = %+v, want one raw_exec task named main (dispatch reads its logs)", tasks)
				}
				task := tasks[0]
				if task.DispatchPayload == nil || task.DispatchPayload.File != "request" {
					t.Errorf("dispatch_payload = %+v", task.DispatchPayload)
				}
				if task.Config["command"] != "/opt/homebrew/bin/grove" {
					t.Errorf("command = %v", task.Config["command"])
				}
				var args []string
				for _, a := range task.Config["args"].([]any) {
					args = append(args, a.(string))
				}
				want := []string{"sandbox", "run", "--kind", kind, "--pool", "linux", "--image", "ghcr.io/gm2211/grove-runner:latest",
					"--slots", "3", "--cpu", "1000", "--memory", "2048", "--payload", "${NOMAD_TASK_DIR}/request"}
				if strings.Join(args, " ") != strings.Join(want, " ") {
					t.Errorf("args = %q\nwant   %q", args, want)
				}
				wantKill := time.Minute
				if kind == "agent" {
					wantKill = 10 * time.Minute
				}
				if task.KillTimeout == nil || *task.KillTimeout != wantKill {
					t.Errorf("kill_timeout = %v, want %s", task.KillTimeout, wantKill)
				}
			})
		}
	}
}

// TestSandboxTemplate_MacOS: a sealed macOS pool's job tells `grove sandbox run` to drive the VM
// as darwin; a Linux pool's args stay exactly as before (see TestSandboxTemplate).
func TestSandboxTemplate_MacOS(t *testing.T) {
	hcl := render(t, "sandbox.nomad.hcl", renderData{
		Kind: "build", Pool: "macos", CPU: 500, Memory: 1024,
		GroveBin: "/opt/homebrew/bin/grove", Slots: 1, OS: "darwin",
	})
	job, err := jobspec2.ParseWithConfig(&jobspec2.ParseConfig{Path: "job.hcl", Body: []byte(hcl)})
	if err != nil {
		t.Fatalf("parse: %v\n%s", err, hcl)
	}
	var args []string
	for _, a := range job.TaskGroups[0].Tasks[0].Config["args"].([]any) {
		args = append(args, a.(string))
	}
	want := []string{"sandbox", "run", "--kind", "build", "--pool", "macos", "--image", "ghcr.io/gm2211/grove-runner:latest",
		"--slots", "1", "--cpu", "500", "--memory", "1024", "--payload", "${NOMAD_TASK_DIR}/request", "--os", "darwin"}
	if strings.Join(args, " ") != strings.Join(want, " ") {
		t.Errorf("args = %q\nwant   %q", args, want)
	}

	linux := render(t, "sandbox.nomad.hcl", renderData{Kind: "build", Pool: "linux", GroveBin: "/g", Slots: 2, OS: "linux"})
	if strings.Contains(linux, `"--os"`) {
		t.Errorf("a Linux pool's sandbox job passes --os:\n%s", linux)
	}
}

// A shared VM's resolver is its host Mac, which the egress fence no longer lets containers reach:
// every job container must be pointed at public resolvers instead.
func TestDockerTasksUsePublicResolvers(t *testing.T) {
	for kind, file := range map[string]string{"build": "build.nomad.hcl", "agent": "agent.nomad.hcl", "shell": "shell.nomad.hcl"} {
		job, err := jobspec2.ParseWithConfig(&jobspec2.ParseConfig{
			Path: "job.hcl",
			Body: []byte(render(t, file, renderData{Kind: kind, Pool: "linux"})),
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, task := range job.TaskGroups[0].Tasks {
			if task.Driver != "docker" {
				continue
			}
			got, _ := task.Config["dns_servers"].([]interface{})
			if len(got) != 2 || got[0] != "1.1.1.1" || got[1] != "8.8.8.8" {
				t.Errorf("%s task %s: dns_servers = %v, want the public resolvers", kind, task.Name, task.Config["dns_servers"])
			}
		}
	}
}

// TestNodePoolPinsSharedPoolJobs checks that a pool whose VMs enrol into their own node pool gets
// jobs pinned to it, and that one without keeps Nomad's default (no node_pool at all).
func TestNodePoolPinsSharedPoolJobs(t *testing.T) {
	for _, file := range []string{"build.nomad.hcl", "agent.nomad.hcl", "shell.nomad.hcl"} {
		for _, pool := range []string{"linux", "macos"} {
			parse := func(nodePool string) *nomadapi.Job {
				hcl := render(t, file, renderData{Kind: "build", Pool: pool, NodePool: nodePool})
				job, err := jobspec2.ParseWithConfig(&jobspec2.ParseConfig{Path: "job.hcl", Body: []byte(hcl)})
				if err != nil {
					t.Fatalf("%s/%s: %v\n%s", file, pool, err, hcl)
				}
				return job
			}
			if job := parse(pool); job.NodePool == nil || *job.NodePool != pool {
				t.Errorf("%s/%s: node_pool = %v, want %q", file, pool, job.NodePool, pool)
			}
			if job := parse(""); job.NodePool != nil && *job.NodePool != "" {
				t.Errorf("%s/%s without a node pool: node_pool = %q", file, pool, *job.NodePool)
			}
		}
	}
}

// brokerSnippet is run.sh's credential broker block, as rendered for file and pool, with HCL's
// "$${" escape undone and the heredoc's indent removed: what the job's shell actually runs.
func brokerSnippet(t *testing.T, file, pool string) string {
	t.Helper()
	out := render(t, file, renderData{Kind: strings.TrimSuffix(file, ".nomad.hcl"), Pool: pool})
	begin := strings.Index(out, "# grove:broker begin")
	end := strings.Index(out, "# grove:broker end")
	if begin < 0 || end < begin {
		t.Fatalf("%s/%s: run.sh has no broker block", file, pool)
	}
	var b strings.Builder
	for _, line := range strings.Split(out[begin:end], "\n") {
		b.WriteString(strings.TrimPrefix(line, "        "))
		b.WriteString("\n")
	}
	return strings.ReplaceAll(b.String(), "$${", "${")
}

// Every shared-pool job's run.sh points its HTTP(S) proxy at the node's broker and trusts the
// broker's CA on top of the system roots, but only when the node meta it reads looks like what
// internal/fleet's startup script advertises; otherwise it leaves the job alone, and tells a job
// holding placeholders why they won't work.
func TestRunScriptsUseTheNodesBroker(t *testing.T) {
	want := brokerSnippet(t, "build.nomad.hcl", "linux")
	for _, file := range []string{"build.nomad.hcl", "agent.nomad.hcl", "shell.nomad.hcl"} {
		out := render(t, file, renderData{Kind: strings.TrimSuffix(file, ".nomad.hcl"), Pool: "linux"})
		if !strings.Contains(out, `GROVE_BROKER    = "${meta.grove_broker}"`) || !strings.Contains(out, `GROVE_BROKER_CA = "${meta.grove_broker_ca}"`) {
			t.Errorf("%s: main task doesn't get the node's broker meta", file)
		}
		for _, pool := range []string{"linux", "macos"} {
			if got := brokerSnippet(t, file, pool); got != want {
				t.Errorf("%s/%s: broker block differs from build/linux's:\n%s", file, pool, got)
			}
		}
	}
	if out := render(t, "sandbox.nomad.hcl", renderData{Kind: "build", Pool: "linux", GroveBin: "/usr/local/bin/grove", Slots: 1}); strings.Contains(out, "grove_broker") {
		t.Error("a sealed pool's jobs can't reach a broker")
	}

	roots := filepath.Join(t.TempDir(), "roots.pem")
	if err := os.WriteFile(roots, []byte("SYSTEM ROOTS\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := strings.ReplaceAll(want, "/etc/ssl/certs/ca-certificates.crt", roots) + `
for v in HTTPS_PROXY HTTP_PROXY https_proxy http_proxy NO_PROXY SSL_CERT_FILE NODE_EXTRA_CA_CERTS GIT_SSL_CAINFO REQUESTS_CA_BUNDLE CURL_CA_BUNDLE GROVE_BROKER GROVE_BROKER_CA; do
  eval "printf '%s=%s\n' $v \"\${$v-<unset>}\""
done
if [ -n "${SSL_CERT_FILE:-}" ]; then cat "$SSL_CERT_FILE"; fi
`
	ca := strings.Repeat("QUJD", 40) // 160 base64 characters
	run := func(env ...string) string {
		t.Helper()
		cmd := exec.Command("bash", "-c", "set -euo pipefail\n"+script)
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + t.TempDir()}, env...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("broker block failed: %v\n%s", err, out)
		}
		return string(out)
	}

	out := run("GROVE_BROKER=http://192.168.64.1:3128", "GROVE_BROKER_CA="+ca)
	for _, line := range []string{
		"HTTPS_PROXY=http://192.168.64.1:3128", "HTTP_PROXY=http://192.168.64.1:3128",
		"https_proxy=http://192.168.64.1:3128", "http_proxy=http://192.168.64.1:3128", "NO_PROXY=localhost,127.0.0.1,::1\n",
		"GROVE_BROKER=<unset>", "GROVE_BROKER_CA=<unset>",
		"SYSTEM ROOTS\n-----BEGIN CERTIFICATE-----\n" + ca[:64] + "\n" + ca[64:128] + "\n" + ca[128:] + "\n-----END CERTIFICATE-----\n",
	} {
		if !strings.Contains(out, line) {
			t.Errorf("with a broker, output lacks %q:\n%s", line, out)
		}
	}
	for _, v := range []string{"SSL_CERT_FILE", "NODE_EXTRA_CA_CERTS", "GIT_SSL_CAINFO", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE"} {
		if strings.Contains(out, v+"=<unset>") {
			t.Errorf("with a broker, %s is unset:\n%s", v, out)
		}
	}

	for name, env := range map[string][]string{
		"no node meta":        {"GROVE_BROKER=${meta.grove_broker}", "GROVE_BROKER_CA=${meta.grove_broker_ca}"},
		"another port":        {"GROVE_BROKER=http://192.168.64.1:8080", "GROVE_BROKER_CA=" + ca},
		"https scheme":        {"GROVE_BROKER=https://192.168.64.1:3128", "GROVE_BROKER_CA=" + ca},
		"CA not base64":       {"GROVE_BROKER=http://192.168.64.1:3128", "GROVE_BROKER_CA=" + ca + "$(id)"},
		"no CA":               {"GROVE_BROKER=http://192.168.64.1:3128"},
		"placeholders, no CA": {"GROVE_BROKER=http://192.168.64.1:3128", "GH_TOKEN=gph1_abc"},
	} {
		out := run(env...)
		if !strings.Contains(out, "HTTPS_PROXY=<unset>") || !strings.Contains(out, "SSL_CERT_FILE=<unset>") {
			t.Errorf("%s: proxy set up anyway:\n%s", name, out)
		}
		if warned := strings.Contains(out, "no credential broker"); warned != strings.Contains(name, "placeholders") {
			t.Errorf("%s: warned=%v:\n%s", name, warned, out)
		}
	}
}

// TestBuildMainTaskTakesItsImageFromDispatchMeta pins the job-environment design: the main task
// of a shared Linux build runs the image grove put in meta task_image (an allowed, digest-pinned
// environment or the pool's runner image), while the source task, which holds the clone token,
// stays on the pool's trusted runner image. Every template accepts task_image.
func TestBuildMainTaskTakesItsImageFromDispatchMeta(t *testing.T) {
	const runner = "ghcr.io/acme/runner:1"
	job, err := jobspec2.ParseWithConfig(&jobspec2.ParseConfig{
		Path: "job.hcl",
		Body: []byte(render(t, "build.nomad.hcl", renderData{Kind: "build", Pool: "linux", RunnerImage: runner})),
	})
	if err != nil {
		t.Fatal(err)
	}
	var source, main *nomadapi.Task
	for _, task := range job.TaskGroups[0].Tasks {
		switch task.Name {
		case "source":
			source = task
		case "main":
			main = task
		}
	}
	if source == nil || main == nil {
		t.Fatal("build job needs source and main tasks")
	}
	if got := source.Config["image"]; got != runner {
		t.Errorf("source image = %v, want the pool's runner image %q (it holds the clone token)", got, runner)
	}
	if got := main.Config["image"]; got != "${NOMAD_META_task_image}" {
		t.Errorf("main image = %v, want ${NOMAD_META_task_image}", got)
	}
	if ep, _ := main.Config["entrypoint"].([]interface{}); len(ep) != 1 || ep[0] != "/bin/bash" {
		t.Errorf("main entrypoint = %v, want [/bin/bash]", main.Config["entrypoint"])
	}
	if _, has := main.Config["command"]; has {
		t.Errorf("main sets command, which the docker driver would put after the entrypoint")
	}
	if main.User != "root" {
		t.Errorf("main user = %q, want root", main.User)
	}
	if main.Config["image_pull_timeout"] != "15m" {
		t.Errorf("main image_pull_timeout = %v, want 15m", main.Config["image_pull_timeout"])
	}

	for _, file := range []string{"build.nomad.hcl", "agent.nomad.hcl", "shell.nomad.hcl", "sandbox.nomad.hcl"} {
		out := render(t, file, renderData{Kind: strings.TrimSuffix(file, ".nomad.hcl"), Pool: "linux", GroveBin: "/usr/local/bin/grove", Slots: 1})
		if !strings.Contains(out, `"task_image"`) {
			t.Errorf("%s: meta_optional does not list task_image", file)
		}
	}
}

// A job spec never carries registry credentials: the docker driver on the VM pulls with the login
// the fleet enrolment put in /etc/grove/registry/config.json (plugin "docker" auth.config), so a
// task's docker config has no `auth` block and a job spec names no registry login, even though
// both are readable by anyone who can read the Nomad job.
func TestRenderedDockerTasksCarryNoRegistryAuth(t *testing.T) {
	for _, file := range []string{"build.nomad.hcl", "agent.nomad.hcl", "shell.nomad.hcl"} {
		out := render(t, file, renderData{Kind: strings.TrimSuffix(file, ".nomad.hcl"), Pool: "linux", RunnerImage: "ghcr.io/gm2211/argos-ci:v1"})
		job, err := jobspec2.ParseWithConfig(&jobspec2.ParseConfig{Path: "job.hcl", Body: []byte(out)})
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		for _, group := range job.TaskGroups {
			for _, task := range group.Tasks {
				if task.Driver != "docker" {
					continue
				}
				for _, key := range []string{"auth", "auth_soft_fail"} {
					if _, has := task.Config[key]; has {
						t.Errorf("%s task %s sets docker %s: registry credentials must not ride in a job spec", file, task.Name, key)
					}
				}
			}
		}
		for _, leak := range []string{"registry/config.json", "x-docker-auth", "dockerconfigjson"} {
			if strings.Contains(out, leak) {
				t.Errorf("%s mentions %q", file, leak)
			}
		}
	}
}

// The Xcode variant of a macOS job is its own job, constrained to VMs that carry Xcode; the
// ordinary job carries no such constraint, so Macs without Xcode still run it.
func TestRenderXcodeVariantConstrainsOnMetaXcode(t *testing.T) {
	for kind, file := range map[string]string{"build": "build.nomad.hcl", "agent": "agent.nomad.hcl", "shell": "shell.nomad.hcl"} {
		t.Run(kind, func(t *testing.T) {
			plain := render(t, file, renderData{Kind: kind, Pool: "macos"})
			if strings.Contains(plain, "meta.xcode") || strings.Contains(plain, "-xcode") {
				t.Errorf("the ordinary %s job must not mention Xcode:\n%s", kind, plain)
			}

			hcl := render(t, file, renderData{Kind: kind, Pool: "macos", Xcode: true})
			job, err := jobspec2.ParseWithConfig(&jobspec2.ParseConfig{Path: "job.hcl", Body: []byte(hcl)})
			if err != nil {
				t.Fatalf("parse: %v\n%s", err, hcl)
			}
			if want := "grove-" + kind + "-macos-xcode"; job.ID == nil || *job.ID != want {
				t.Errorf("job ID = %v, want %q", job.ID, want)
			}
			got := map[string]string{}
			for _, c := range job.Constraints {
				got[c.LTarget] = c.RTarget
			}
			if got["${meta.pool}"] != "macos" || got["${meta.xcode}"] != "true" || len(got) != 2 {
				t.Errorf("constraints = %v, want meta.pool=macos and meta.xcode=true", got)
			}
		})
	}
}

// A second macOS pool (fleet.yaml os: macos, e.g. the metal GPU pool) gets macOS jobs: raw_exec as
// the job user, never docker, whatever its name.
func TestSecondMacOSPoolRendersMacOSJobs(t *testing.T) {
	for _, file := range []string{"build.nomad.hcl", "agent.nomad.hcl", "shell.nomad.hcl"} {
		out := render(t, file, renderData{Kind: strings.TrimSuffix(file, ".nomad.hcl"), Pool: "metal", OS: "darwin"})
		if !strings.Contains(out, `driver = "raw_exec"`) || strings.Contains(out, `driver = "docker"`) {
			t.Errorf("%s for pool metal (darwin) is not a macOS job", file)
		}
	}
}
