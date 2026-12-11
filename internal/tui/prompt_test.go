package tui

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func plain(input string) (*Prompter, *bytes.Buffer) {
	var out bytes.Buffer
	return &Prompter{In: strings.NewReader(input), Out: &out}, &out
}

// Prompts in a row share one buffer, so a script's answers all land where they belong.
func TestPlainPromptsInARow(t *testing.T) {
	p, out := plain("\nn\n2\n\nghp_x\n")
	if v, _ := p.Confirm("Fix now?", true); !v {
		t.Error("Enter should take the default yes")
	}
	if v, _ := p.Confirm("Again?", true); v {
		t.Error("n should be no")
	}
	if v, _ := p.Select("How?", []Choice{{"1", "public"}, {"2", "token"}}); v != "2" {
		t.Errorf("select = %q", v)
	}
	if v, _ := p.Input("Login", "gm2211"); v != "gm2211" {
		t.Errorf("input default = %q", v)
	}
	if v, _ := p.Secret("Token"); v != "ghp_x" {
		t.Errorf("secret = %q", v)
	}
	if strings.Contains(out.String(), "ghp_x") {
		t.Error("the secret was echoed")
	}
	if strings.Contains(out.String(), "\x1b[") {
		t.Error("plain prompts printed escape codes")
	}
}

func TestPlainSelectDefaultAndRunningOut(t *testing.T) {
	p, out := plain("\n")
	if v, _ := p.Select("When done:", []Choice{{"", "Done"}, {"s", "Skip"}}); v != "" {
		t.Errorf("Enter = %q", v)
	}
	if !strings.Contains(out.String(), "Enter  Done") {
		t.Errorf("an empty key reads as Enter:\n%s", out)
	}
	p, _ = plain("nope\n")
	if _, err := p.Select("Pick", []Choice{{"1", "one"}}); !errors.Is(err, ErrAborted) {
		t.Errorf("a script with no valid answer must not loop forever: %v", err)
	}
}
