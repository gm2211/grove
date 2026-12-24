package sandbox

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"

	"github.com/gm2211/grove/internal/fleet"
	"github.com/gm2211/grove/internal/privatejob"
)

// A private job (docs/PRIVATE-JOBS.md) runs in an offline macOS VM like any sealed macOS job, with
// these differences, each one a rule of spec/lean/Grove/PrivateJob.lean:
//
//   - its run and control directories are on a RAM disk made for it (ramOnly), so the job's key,
//     input, scratch files and output never reach the VM's disk;
//   - it runs no caller script: the bundle holds the grove binary and a fixed script.sh that runs
//     `grove private-guest`, which owns everything the job prints (helperOwnsOutput);
//   - its key and sealed input reach the VM only inside the bundle on the exec channel's stdin,
//     and Request.Private.Key is zeroed once the bundle is written (keyInMemory);
//   - only frame lines (privatejob.KeepOutput) of its output reach Nomad's logs (filterOut);
//   - the VM is deleted afterwards, as every sealed macOS VM is (freshVM).

// privateRoot is where the private job's RAM disk is mounted in the guest.
const privateRoot = privatejob.GuestRAMRoot

// privateRAMSectors is the RAM disk's size in 512-byte sectors: 1 GiB.
const privateRAMSectors = 2 << 20

// privateModelShare is where Tart mounts the read-only model share (fleet's privateModels) in a
// macOS guest.
const privateModelShare = "/Volumes/My Shared Files/grove-models"

// guestBinary is the name of the grove binary in the bundle's grove/ directory.
const guestBinary = "grove"

// PrivateRun is Request.Private: what `grove sandbox run` took for a private job.
type PrivateRun struct {
	Ticket string
	// Model names the model's directory on the model share; Server is the model server program,
	// relative to the share.
	Model  string
	Server string
	// Key and Input came from grove serve's memory (POST /private/take) and go only into the
	// bundle. Key is zeroed once the bundle is written.
	Key   []byte
	Input string
	// GuestBinary is the darwin/arm64 grove that runs `grove private-guest` in the VM.
	GuestBinary []byte
}

var (
	privateModelRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	privateServerRE = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`)
)

// validatePrivate checks a private job's request: a shell job in a macOS pool, with no repository,
// script, environment or rerun, and a well-formed ticket, key, input, model and server.
func (r Request) validatePrivate() error {
	p := r.Private
	switch {
	case r.OS != OSDarwin:
		return errors.New("a private job runs only in a macOS pool")
	case r.Kind != KindShell:
		return errors.New("a private job is a shell job")
	case r.Repo != "" || r.Ref != "" || r.Script != "" || len(r.Env) > 0 || r.CloneToken != "" || r.RetryLost:
		return errors.New("a private job carries no repository, script, environment or rerun")
	case !privatejob.TicketRE.MatchString(p.Ticket):
		return errors.New("bad private ticket")
	case len(p.Key) != privatejob.KeySize:
		return errors.New("bad private key")
	case !privatejob.KeepOutput(p.Input):
		return errors.New("a private job's input must be one sealed frame")
	case !privateModelRE.MatchString(p.Model):
		return errors.New("bad private model name")
	case !privateServerRE.MatchString(p.Server) || strings.Contains("/"+p.Server+"/", "/../") || strings.Contains("/"+p.Server+"/", "/./"):
		return errors.New("bad model server path")
	case len(p.GuestBinary) == 0:
		return errors.New("no guest binary for the private job")
	}
	return nil
}

// createPrivate makes the job's RAM disk and, on it, its control and run directories. A VM that
// already has one ran a job before and is deleted instead, as create does for any used VM.
func createPrivate(ctx context.Context, j *job) int {
	c, r := controlDir(j), runDir(j)
	root := fmt.Sprintf(`set -e
if [ -e %[1]s ] || { [ -d %[2]s ] && [ -n "$(ls -A %[2]s)" ]; }; then touch %[3]s; exit %[4]d; fi
grove_dev=$(hdiutil attach -nomount ram://%[5]d | awk 'NR==1{print $1}')
case "$grove_dev" in /dev/disk[0-9]*) ;; *) echo "grove: no RAM disk" >&2; exit 1;; esac
newfs_hfs -v grove-ram "$grove_dev" >/dev/null
mkdir -m 0755 %[1]s
mount -t hfs -o nobrowse,nodev,nosuid "$grove_dev" %[1]s
chmod 0755 %[1]s
chown root:wheel %[1]s
echo "$grove_dev" > %[1]s/.device
mkdir -m 0700 %[1]s/control %[6]s
mkdir -m 0755 %[1]s/runs
mkdir -m 0700 %[7]s %[7]s/tmp
chown -R %[8]s %[7]s
: > %[6]s/stdout; : > %[6]s/stderr`, privateRoot, macControlDir, fleet.SealedDrainingMarkerMacOS, macUsedExit, privateRAMSectors, c, r, macJobUser)
	cmd := fmt.Sprintf("if [ -e %s ]; then exit %d; fi; %s", fleet.SealedDrainingMarkerMacOS, drainingExit, asRoot(root))
	var errBuf bytes.Buffer
	code, err := j.exec(ctx, commandTimeout, cmd, nil, nil, &errBuf)
	if err != nil {
		j.r.say("could not prepare the private job's RAM disk in %s: %v", j.vm, err)
		return ExitLost
	}
	switch {
	case code == drainingExit:
		return exitDraining
	case code == macUsedExit:
		j.r.say("%s already ran an earlier job; deleting it", j.vm)
		deleteVM(j)
		return exitDraining
	case code != 0:
		if strings.Contains(errBuf.String(), "unknown user") || strings.Contains(errBuf.String(), "illegal user") {
			j.r.say("%s has no %s account yet: its startup script hasn't run", j.vm, macJobUser)
			return ExitLost
		}
		j.r.say("could not prepare the private job's RAM disk (exit %d)", code)
		return ExitSetup
	}
	return 0
}

// removePrivate kills what is left of the job, unmounts its RAM disk and gives the memory back.
// The VM is deleted right after.
func removePrivate(j *job) {
	cmd := asRoot(fmt.Sprintf(`touch %[1]s; pkill -9 -U %[2]s 2>/dev/null
grove_dev=$(cat %[3]s/.device 2>/dev/null)
umount -f %[3]s 2>/dev/null
case "$grove_dev" in /dev/disk[0-9]*) hdiutil detach -force "$grove_dev" >/dev/null 2>&1;; esac
exit 0`, fleet.SealedDrainingMarkerMacOS, macJobUser, privateRoot))
	if _, err := j.exec(context.Background(), commandTimeout, cmd, nil, nil, nil); err != nil {
		j.r.say("could not unmount the private job's RAM disk in %s: %v; deleting the VM", j.vm, err)
	}
}

// privatePaths makes run.sh keep HOME and TMPDIR on the RAM disk.
var privatePaths = jobPaths{
	prelude: `grove_run=$(cd "$(dirname "$0")/.." && pwd -P) || exit 1
export HOME="$grove_run/tmp" USER=` + macJobUser + ` LOGNAME=` + macJobUser + `
export TMPDIR="$grove_run/tmp"
export PATH=/usr/bin:/bin:/usr/sbin:/sbin
`,
	workspace: `"$grove_run/tmp"`,
	grove:     `"$grove_run/grove"`,
}

// privateScript is a private job's script.sh: the guest helper, from the bundle, with the model
// and server on the read-only share. Every word is validated (validatePrivate), and quoted.
func privateScript(p *PrivateRun) string {
	return fmt.Sprintf("exec ../grove/%s private-guest --run-dir \"$(cd .. && pwd -P)\" --ticket %s --model-dir %s --server %s\n",
		guestBinary, p.Ticket, shQuote(privateModelShare+"/"+p.Model), shQuote(privateModelShare+"/"+p.Server))
}

// privateFiles is the bundle's grove/ directory for a private job. The key goes in base64url.
func privateFiles(j *job) map[string]string {
	p := j.req.Private
	return map[string]string{
		"run.sh":                  runScriptAt(privatePaths, j.req.timeout(), "", false),
		"script.sh":               privateScript(p),
		"env.sh":                  "",
		privatejob.GuestKeyFile:   base64.RawURLEncoding.EncodeToString(p.Key) + "\n",
		privatejob.GuestInputFile: p.Input + "\n",
		guestBinary:               string(p.GuestBinary),
	}
}

// privateLogs follows the job like macLogs, but only frame lines get through, on stdout; every
// other line, on either stream, is counted and dropped. Grove's own messages still go to stderr.
func privateLogs(j *job) jobLogs {
	f := &frameFilter{out: j.r.Stdout, say: j.r.say}
	return &privateMacLogs{macLogs{dir: controlDir(j), stdout: &offsetStream{out: f}, stderr: &offsetStream{out: dropLines{f}}}, f}
}

type privateMacLogs struct {
	macLogs
	f *frameFilter
}

func (l *privateMacLogs) flush() {
	l.macLogs.flush()
	l.f.report()
}

// frameFilter passes on whole lines that privatejob.KeepOutput accepts and drops the rest.
// offsetStream hands it whole lines (and, at the end, one unfinished one).
type frameFilter struct {
	mu      sync.Mutex
	out     io.Writer
	say     func(string, ...any)
	dropped int
	partial []byte
}

func (f *frameFilter) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.partial = append(f.partial, p...)
	for {
		i := bytes.IndexByte(f.partial, '\n')
		if i < 0 {
			break
		}
		line := string(f.partial[:i])
		f.partial = f.partial[i+1:]
		if privatejob.KeepOutput(line) {
			_, _ = io.WriteString(f.out, line+"\n")
		} else {
			f.dropped++
		}
	}
	if len(f.partial) > privatejob.MaxLine {
		f.partial, f.dropped = nil, f.dropped+1
	}
	return len(p), nil
}

func (f *frameFilter) drop() {
	f.mu.Lock()
	f.dropped++
	f.mu.Unlock()
}

// report says how many lines were dropped, never what they said.
func (f *frameFilter) report() {
	f.mu.Lock()
	n := f.dropped
	if len(f.partial) > 0 {
		n++
		f.partial = nil
	}
	f.dropped = 0
	f.mu.Unlock()
	if n > 0 {
		f.say("dropped %d line(s) of a private job's output that were not sealed frames", n)
	}
}

// dropLines drops everything on a private job's stderr, counting lines into f.
type dropLines struct{ f *frameFilter }

func (d dropLines) Write(p []byte) (int, error) {
	for range bytes.Count(p, []byte{'\n'}) {
		d.f.drop()
	}
	return len(p), nil
}
