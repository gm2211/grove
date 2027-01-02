package conformance

import (
	"bufio"
	"math/rand/v2"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/gm2211/grove/internal/privatejob"
)

// S26/S27: spec/lean/Grove/PrivateJob.lean proves its theorems about `admit` and `keepLine`;
// these tests check that the Go functions are those two, on every input of Admit and on generated
// and hostile output lines. The Lean side runs as spec/lean's grove-spec binary, named by
// GROVE_SPEC_BIN (spec/check.sh builds it); without it they skip.

func leanBinary(t *testing.T) string {
	t.Helper()
	bin := os.Getenv("GROVE_SPEC_BIN")
	if bin == "" {
		t.Skip("GROVE_SPEC_BIN not set: build spec/lean (lake build) and point it at .lake/build/bin/grove-spec")
	}
	return bin
}

func askGroveSpec(t *testing.T, bin string, queries []string) []string {
	t.Helper()
	cmd := exec.Command(bin)
	cmd.Stdin = strings.NewReader(strings.Join(queries, "\n") + "\n")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("grove-spec: %v", err)
	}
	var answers []string
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		answers = append(answers, sc.Text())
	}
	if len(answers) != len(queries) {
		t.Fatalf("grove-spec answered %d of %d queries", len(answers), len(queries))
	}
	return answers
}

// admitInput unpacks 17 bits in grove-spec's order: the pool's four, then the request's thirteen.
func admitInput(n int) (privatejob.Request, privatejob.Pool, string) {
	b := make([]bool, 17)
	var bits strings.Builder
	for i := range b {
		b[i] = n&(1<<i) != 0
		if b[i] {
			bits.WriteByte('1')
		} else {
			bits.WriteByte('0')
		}
	}
	p := privatejob.Pool{Exists: b[0], Offline: b[1], MacOS: b[2], ModelKnown: b[3]}
	r := privatejob.Request{Script: b[4], Repo: b[5], Env: b[6], Meta: b[7], Secrets: b[8],
		Credentials: b[9], Environment: b[10], Xcode: b[11], GPU: b[12], RetryLost: b[13],
		TicketOK: b[14], KeyOK: b[15], InputOK: b[16]}
	return r, p, bits.String()
}

func TestS26_AdmitIsTheLeanAdmit(t *testing.T) {
	bin := leanBinary(t)
	const all = 1 << 17
	queries := make([]string, all)
	for n := range all {
		_, _, bits := admitInput(n)
		queries[n] = "padmit\t" + bits
	}
	answers := askGroveSpec(t, bin, queries)
	for n := range all {
		r, p, bits := admitInput(n)
		if got := privatejob.Admit(r, p).Code(); got != answers[n] {
			t.Fatalf("Admit(%s) = %s, Lean admit = %s", bits, got, answers[n])
		}
	}
}

func TestS27_KeepOutputIsTheLeanKeepLine(t *testing.T) {
	bin := leanBinary(t)
	key, _ := privatejob.NewKey()
	ticket, _ := privatejob.NewTicket()
	var lines []string
	for i := range 40 {
		frame, err := privatejob.Seal(key, ticket, privatejob.Out, uint32(i), i == 39, []byte(strings.Repeat("x", i*300)))
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, frame, frame[:len(frame)-1]+"=", frame[:len(privatejob.FramePrefix)+i])
	}
	lines = append(lines, "", "gpj1:", "gpj1", "gpj2:abc", "GPJ1:abc", "gpj1:a b", "gpj1:a+b", "gpj1:a/b",
		"gpj1:ab==", "gpj1:é", "xgpj1:abc", " gpj1:abc", "gpj1:abc ", "gpj1:\x00",
		"Loading model mlx-community/Qwen3-14B-4bit", "the account number is 1234",
		privatejob.FramePrefix+strings.Repeat("A", privatejob.MaxLine-len(privatejob.FramePrefix)),
		privatejob.FramePrefix+strings.Repeat("A", privatejob.MaxLine-len(privatejob.FramePrefix)+1))
	rng := rand.New(rand.NewPCG(26, 27))
	alphabet := "gpj1:ABZaz09-_+/= \x7fé"
	for range 3000 {
		var b strings.Builder
		if rng.IntN(2) == 0 {
			b.WriteString(privatejob.FramePrefix)
		}
		for range rng.IntN(40) {
			r := []rune(alphabet)
			b.WriteRune(r[rng.IntN(len(r))])
		}
		lines = append(lines, b.String())
	}
	max := strconv.Itoa(privatejob.MaxLine)
	queries := make([]string, len(lines))
	for i, l := range lines {
		queries[i] = "pkeep\t" + max + "\t" + l
	}
	answers := askGroveSpec(t, bin, queries)
	for i, l := range lines {
		want := "drop"
		if privatejob.KeepOutput(l) {
			want = "keep"
		}
		if answers[i] != want {
			t.Fatalf("KeepOutput(%q) = %s, Lean keepLine = %s", l, want, answers[i])
		}
	}
}
