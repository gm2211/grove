package privatejob

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The test binary doubles as a model server that echoes the words it was asked, and prints them
// to stdout and stderr too, as a chatty server would.
func TestMain(m *testing.M) {
	if port := os.Getenv("GROVE_FAKE_MODEL_PORT"); port != "" {
		fakeModelServer(port)
		return
	}
	os.Exit(m.Run())
}

func fakeModelServer(port string) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{"data":[]}`) })
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fmt.Println("server got:", string(body))
		fmt.Fprintln(os.Stderr, "server got:", string(body))
		var req struct {
			Model    string                     `json:"model"`
			Stream   bool                       `json:"stream"`
			Messages []struct{ Content string } `json:"messages"`
		}
		_ = json.Unmarshal(body, &req)
		if req.Stream || req.Model != os.Getenv("GROVE_FAKE_MODEL_DIR") {
			http.Error(w, "bad request", 400)
			return
		}
		answer := "echo: " + req.Messages[0].Content + strings.Repeat(".", AnswerChunk) // two frames
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": answer}}}})
	})
	_ = http.ListenAndServe("127.0.0.1:"+port, mux)
}

func guestFixture(t *testing.T, words string) (*Guest, []byte, *bytes.Buffer) {
	t.Helper()
	run := filepath.Join(t.TempDir(), "run")
	for _, d := range []string{"grove", "tmp"} {
		if err := os.MkdirAll(filepath.Join(run, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ticket, _ := NewTicket()
	key, _ := NewKey()
	msg, _ := json.Marshal(map[string]any{"messages": []map[string]string{{"role": "user", "content": words}}, "model": "ignored", "stream": true})
	frame, err := Seal(key, ticket, In, 0, true, msg)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(run, "grove", GuestKeyFile), []byte(base64.RawURLEncoding.EncodeToString(key)+"\n"), 0o600)
	os.WriteFile(filepath.Join(run, "grove", GuestInputFile), []byte(frame+"\n"), 0o600)
	var out bytes.Buffer
	modelDir := "/Volumes/My Shared Files/grove-models/qwen3"
	g := &Guest{RunDir: run, Ticket: ticket, ModelDir: modelDir, Server: "unused", Stdout: &out}
	g.command = func(port int) *exec.Cmd {
		cmd := exec.Command(os.Args[0])
		cmd.Env = []string{"GROVE_FAKE_MODEL_PORT=" + strconv.Itoa(port), "GROVE_FAKE_MODEL_DIR=" + modelDir}
		return cmd
	}
	return g, key, &out
}

// TestGuestPrintsOnlyFramesAndDeletesItsInputs: the helper answers through sealed frames only;
// what the server prints goes nowhere, the key and input files are gone, and the caller opens the
// answer.
func TestGuestPrintsOnlyFramesAndDeletesItsInputs(t *testing.T) {
	g, key, out := guestFixture(t, "my salary is 98765")

	code := g.runIn(context.Background())
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if strings.Contains(out.String(), "98765") || strings.Contains(out.String(), "server got") {
		t.Fatalf("the helper printed the words: %q", out.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("%d frame lines", len(lines))
	}
	for _, l := range lines {
		if !KeepOutput(l) {
			t.Fatalf("not a frame: %q", l)
		}
	}
	answer, err := ReadAnswer(key, g.Ticket, lines)
	if err != nil || !bytes.Contains(answer, []byte("echo: my salary is 98765")) {
		t.Fatalf("answer %q, %v", answer, err)
	}
	for _, f := range []string{GuestKeyFile, GuestInputFile} {
		if _, err := os.Stat(filepath.Join(g.RunDir, "grove", f)); !os.IsNotExist(err) {
			t.Fatalf("%s is still there", f)
		}
	}
	if _, err := ReadAnswer(key, g.Ticket, lines[:1]); err == nil {
		t.Fatal("an answer cut short opened")
	}
	other, _ := NewKey()
	if _, err := ReadAnswer(other, g.Ticket, lines); err == nil {
		t.Fatal("the answer opened under another key")
	}
}

// TestGuestFailsQuietly: a wrong key or a server that never comes up prints nothing.
func TestGuestFailsQuietly(t *testing.T) {
	g, _, out := guestFixture(t, "secret words")
	other, _ := NewKey()
	os.WriteFile(filepath.Join(g.RunDir, "grove", GuestKeyFile), []byte(base64.RawURLEncoding.EncodeToString(other)), 0o600)
	if code := g.runIn(context.Background()); code != GuestExitInput || out.Len() != 0 {
		t.Fatalf("wrong key: exit %d, printed %q", code, out.String())
	}

	g, _, out = guestFixture(t, "secret words")
	g.ReadyTimeout = 1
	g.command = func(int) *exec.Cmd { return exec.Command("/bin/sleep", "30") }
	if code := g.runIn(context.Background()); code != GuestExitReady || out.Len() != 0 {
		t.Fatalf("silent server: exit %d, printed %q", code, out.String())
	}

	// A server that ends on its own is reported at once, not when ReadyTimeout runs out.
	g, _, out = guestFixture(t, "secret words")
	g.command = func(int) *exec.Cmd { return exec.Command("/bin/sh", "-c", "echo secret words; exit 3") }
	start := time.Now()
	if code := g.runIn(context.Background()); code != GuestExitDied || out.Len() != 0 {
		t.Fatalf("dead server: exit %d, printed %q", code, out.String())
	}
	if took := time.Since(start); took > time.Minute {
		t.Fatalf("a dead server was noticed after %s", took)
	}
}

// TestGuestRefusesARunDirOffTheRAMDisk: Run takes only a run directory on the RAM disk.
func TestGuestRefusesARunDirOffTheRAMDisk(t *testing.T) {
	g, _, _ := guestFixture(t, "words")
	if code := g.Run(context.Background()); code != GuestExitInput {
		t.Fatalf("exit %d for %s", code, g.RunDir)
	}
	if _, err := os.Stat(filepath.Join(g.RunDir, "grove", GuestKeyFile)); err != nil {
		t.Fatal("a refused run touched the files")
	}
}

func TestSandboxProfileDeniesNetworkAndWrites(t *testing.T) {
	p := sandboxProfile("/private/var/grove-ram/runs/a")
	for _, want := range []string{"(deny network*)", "(deny file-write*)", `(subpath "/private/var/grove-ram/runs/a")`} {
		if !strings.Contains(p, want) {
			t.Fatalf("profile lacks %s", want)
		}
	}
}
