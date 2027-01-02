package signer

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
)

// Command is one program the signer runs. A secret goes in Stdin or in a file of the run, never
// in Args or Env, which `ps` shows.
type Command struct {
	Name  string
	Args  []string
	Env   []string // the whole environment; nil means an empty one
	Dir   string
	Stdin []byte
}

// Runner runs commands; tests replace it.
type Runner interface {
	// Run returns the command's stdout. Its error carries the end of the output, with anything
	// that looks like a token taken out.
	Run(ctx context.Context, c Command) (string, error)
}

// Exec is the real Runner.
type Exec struct{}

// Run implements Runner.
func (Exec) Run(ctx context.Context, c Command) (string, error) {
	cmd := exec.CommandContext(ctx, c.Name, c.Args...)
	cmd.Env = append([]string{}, c.Env...)
	cmd.Dir = c.Dir
	cmd.Stdin = bytes.NewReader(c.Stdin)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s: %w: %s", c.Name, err, lastLines(errOut.String()+"\n"+out.String(), 12))
	}
	return out.String(), nil
}

var (
	tokenRe = regexp.MustCompile(`eyJ[A-Za-z0-9_-]*(\.[A-Za-z0-9_-]*){0,2}`)
	pemRe   = regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(-----END [A-Z ]*PRIVATE KEY-----|$)`)
)

// redact takes signed tokens and private keys out of text that leaves the signer.
func redact(s string) string {
	return tokenRe.ReplaceAllString(pemRe.ReplaceAllString(s, "[key removed]"), "[token removed]")
}

// lastLines is the last n lines of s that say something, redacted.
func lastLines(s string, n int) string {
	var keep []string
	for _, l := range strings.Split(redact(s), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			keep = append(keep, l)
		}
	}
	if len(keep) > n {
		keep = keep[len(keep)-n:]
	}
	return strings.Join(keep, "\n")
}
