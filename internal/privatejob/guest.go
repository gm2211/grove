package privatejob

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"syscall"
	"time"
)

// The guest helper is what a private job runs in its offline macOS VM, as the job user, from its
// run directory on a RAM disk (internal/sandbox, `grove private-guest`). It owns everything the job
// prints (rule helperOwnsOutput in spec/lean/Grove/PrivateJob.lean): it reads the job's key and
// sealed input from the run directory and deletes them, opens the input, starts the model server
// on loopback with its output thrown away, asks it once, seals the answer, and prints only frame
// lines. A failure prints nothing; its exit code (GuestExit*) is the whole report.

// Guest exit codes. They say which step failed and nothing about the words.
const (
	GuestExitInput  = 10 // the key or the input could not be read or opened
	GuestExitServer = 11 // the model server would not start
	GuestExitReady  = 12 // the model server never answered
	GuestExitAsk    = 13 // the model server refused or failed the request
	GuestExitSeal   = 14 // the answer could not be sealed or written
	GuestExitDied   = 15 // the model server started and then ended by itself before it answered
)

// GuestKeyFile and GuestInputFile are the names, under the run directory's grove/, of the job's
// key (base64url) and sealed input. The helper deletes both as soon as it has read them.
const (
	GuestKeyFile   = "key"
	GuestInputFile = "input"
)

// AnswerChunk is how much of the answer one frame carries.
const AnswerChunk = 64 << 10

// MaxAnswer bounds the answer the helper reads from the model server.
const MaxAnswer = 16 << 20

// guestRunDirRE is a run directory the helper accepts: under the RAM disk's runs/, named by an
// allocation id, so it can go into the server's sandbox profile without quoting.
var guestRunDirRE = regexp.MustCompile(`^/private/var/grove-ram/runs/[A-Za-z0-9][A-Za-z0-9-]{0,63}$`)

// GuestRAMRoot is where the private job's RAM disk is mounted in the guest.
const GuestRAMRoot = "/private/var/grove-ram"

// Guest is one run of the guest helper.
type Guest struct {
	// RunDir is the job's run directory on the RAM disk.
	RunDir string
	Ticket string
	// ModelDir is the model's directory on the read-only model share; Server the model server
	// program there (an OpenAI-compatible server taking --host, --port and --model).
	ModelDir string
	Server   string
	// Stdout receives the answer's frame lines and nothing else.
	Stdout io.Writer
	// ReadyTimeout bounds the wait for the server to load the model; AskTimeout the request.
	ReadyTimeout time.Duration
	AskTimeout   time.Duration
	// command builds the server's command line; nil runs Server under sandboxProfile. Tests set it.
	command func(port int) *exec.Cmd
}

// sandboxProfile is the Seatbelt profile the model server runs under: no network but loopback, and
// no writes outside the job's run directory on the RAM disk (rule ramOnly), on top of the VM's own
// offline network and pf fence.
func sandboxProfile(runDir string) string {
	return `(version 1)
(allow default)
(deny network*)
(allow network* (local ip "localhost:*"))
(allow network* (remote ip "localhost:*"))
(deny file-write*)
(allow file-write* (subpath "` + runDir + `") (literal "/dev/null") (subpath "/dev/fd") (regex #"^/dev/tty"))
`
}

// Run does the whole job and returns the helper's exit code.
func (g *Guest) Run(ctx context.Context) int {
	if !guestRunDirRE.MatchString(g.RunDir) {
		return GuestExitInput
	}
	return g.runIn(ctx)
}

// runIn is Run without the RAM disk check, for tests.
func (g *Guest) runIn(ctx context.Context) int {
	if !TicketRE.MatchString(g.Ticket) {
		return GuestExitInput
	}
	if g.ReadyTimeout == 0 {
		g.ReadyTimeout = 15 * time.Minute
	}
	if g.AskTimeout == 0 {
		g.AskTimeout = 30 * time.Minute
	}
	key, input, err := g.takeFiles()
	if err != nil {
		return GuestExitInput
	}
	defer clear(key)
	in, err := Open(key, g.Ticket, In, 0, input)
	if err != nil || !in.Last {
		return GuestExitInput
	}
	body, err := chatBody(in.Msg, g.ModelDir)
	clear(in.Msg)
	if err != nil {
		return GuestExitInput
	}
	defer clear(body)

	port, err := freeLoopbackPort()
	if err != nil {
		return GuestExitServer
	}
	cmd := g.serverCommand(port)
	if err := cmd.Start(); err != nil {
		return GuestExitServer
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	defer stopGroup(cmd, exited)

	client := &http.Client{Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	base := "http://127.0.0.1:" + strconv.Itoa(port) + "/v1"
	if !waitReady(ctx, client, base+"/models", g.ReadyTimeout, exited) {
		select {
		case <-exited:
			return GuestExitDied
		default:
			return GuestExitReady
		}
	}
	answer, err := ask(ctx, client, base+"/chat/completions", body, g.AskTimeout)
	if err != nil {
		return GuestExitAsk
	}
	defer clear(answer)
	if err := writeAnswer(g.Stdout, key, g.Ticket, answer); err != nil {
		return GuestExitSeal
	}
	return 0
}

// takeFiles reads the key and the input and deletes both, whatever else happens.
func (g *Guest) takeFiles() ([]byte, string, error) {
	dir := filepath.Join(g.RunDir, "grove")
	keyPath, inputPath := filepath.Join(dir, GuestKeyFile), filepath.Join(dir, GuestInputFile)
	defer os.Remove(keyPath)
	defer os.Remove(inputPath)
	rawKey, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, "", err
	}
	defer clear(rawKey)
	key := make([]byte, KeySize)
	if n, err := base64URLDecode(key, bytes.TrimSpace(rawKey)); err != nil || n != KeySize {
		clear(key)
		return nil, "", errors.New("bad key")
	}
	input, err := os.ReadFile(inputPath)
	if err != nil {
		clear(key)
		return nil, "", err
	}
	return key, string(bytes.TrimSpace(input)), nil
}

// chatBody is the caller's chat request (a JSON object) with the model set to the model's
// directory and streaming off: the helper answers once.
func chatBody(msg []byte, modelDir string) ([]byte, error) {
	var req map[string]json.RawMessage
	if err := json.Unmarshal(msg, &req); err != nil {
		return nil, err
	}
	if _, ok := req["messages"]; !ok {
		return nil, errors.New("no messages")
	}
	model, _ := json.Marshal(modelDir)
	req["model"] = model
	req["stream"] = json.RawMessage("false")
	return json.Marshal(req)
}

func freeLoopbackPort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func (g *Guest) serverCommand(port int) *exec.Cmd {
	var cmd *exec.Cmd
	if g.command != nil {
		cmd = g.command(port)
	} else {
		cmd = exec.Command("/usr/bin/sandbox-exec", "-p", sandboxProfile(g.RunDir), g.Server,
			"--host", "127.0.0.1", "--port", strconv.Itoa(port), "--model", g.ModelDir, "--log-level", "CRITICAL")
	}
	tmp := filepath.Join(g.RunDir, "tmp")
	cmd.Env = append(cmd.Env, "HOME="+tmp, "TMPDIR="+tmp, "PATH=/usr/bin:/bin:/usr/sbin:/sbin",
		"HF_HUB_OFFLINE=1", "HF_HUB_DISABLE_TELEMETRY=1", "HF_HOME="+filepath.Join(tmp, "hf"),
		"TRANSFORMERS_OFFLINE=1", "PYTHONDONTWRITEBYTECODE=1")
	cmd.Dir = tmp
	// Whatever the server prints goes nowhere: it may echo the words it was given.
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, nil, nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

func stopGroup(cmd *exec.Cmd, exited <-chan struct{}) {
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	<-exited
}

func waitReady(ctx context.Context, client *http.Client, url string, limit time.Duration, exited <-chan struct{}) bool {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if resp, err := client.Do(req); err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return true
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-exited:
			return false
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func ask(ctx context.Context, client *http.Client, url string, body []byte, limit time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, MaxAnswer+1))
	if err != nil || len(answer) > MaxAnswer || resp.StatusCode != http.StatusOK {
		clear(answer)
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	return answer, nil
}

// writeAnswer prints answer as Out frames 0, 1, … of AnswerChunk bytes, the last one marked.
func writeAnswer(w io.Writer, key []byte, ticket string, answer []byte) error {
	seq := uint32(0)
	for off := 0; ; off += AnswerChunk {
		end := min(off+AnswerChunk, len(answer))
		last := end == len(answer)
		line, err := Seal(key, ticket, Out, seq, last, answer[off:end])
		if err != nil {
			return err
		}
		if _, err := io.WriteString(w, line+"\n"); err != nil {
			return err
		}
		if last {
			return nil
		}
		seq++
	}
}

// ReadAnswer is the caller's side of writeAnswer: it opens the frame lines in order and returns
// the answer once the last frame arrived. Lines that are not frames are an error, since the
// runner keeps only frames.
func ReadAnswer(key []byte, ticket string, lines []string) ([]byte, error) {
	var out []byte
	for i, line := range lines {
		f, err := Open(key, ticket, Out, uint32(i), line)
		if err != nil {
			clear(out)
			return nil, err
		}
		out = append(out, f.Msg...)
		clear(f.Msg)
		if f.Last {
			if i != len(lines)-1 {
				clear(out)
				return nil, errors.New("privatejob: frames after the last one")
			}
			return out, nil
		}
	}
	clear(out)
	return nil, errors.New("privatejob: the answer has no last frame")
}

func base64URLDecode(dst, src []byte) (int, error) {
	if base64.RawURLEncoding.DecodedLen(len(src)) != len(dst) {
		return 0, errors.New("bad length")
	}
	return base64.RawURLEncoding.Decode(dst, src)
}
