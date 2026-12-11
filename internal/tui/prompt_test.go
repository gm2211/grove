package tui

import (
	"bytes"
	"errors"
	"io"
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

// A closed stdin is nobody answering: never the default.
func TestPlainConfirmEOFIsAnErrorNeverTheDefault(t *testing.T) {
	for _, def := range []bool{true, false} {
		p, _ := plain("")
		v, err := p.Confirm("Fix now?", def)
		if v || !errors.Is(err, io.EOF) {
			t.Errorf("def=%v: got %v, %v; want false, io.EOF", def, v, err)
		}
		if !p.Closed {
			t.Error("Closed not set")
		}
	}
}

func TestPlainConfirmAnswers(t *testing.T) {
	for _, tc := range []struct {
		in       string
		def, ans bool
	}{
		{"y\n", false, true}, {"n\n", true, false}, {"\n", true, true}, {"\n", false, false}, {"y", false, true},
	} {
		p, _ := plain(tc.in)
		v, err := p.Confirm("Q?", tc.def)
		if err != nil || v != tc.ans {
			t.Errorf("%q def=%v: got %v, %v; want %v", tc.in, tc.def, v, err, tc.ans)
		}
	}
}

func TestPlainSelectInputSecretEOFAreErrors(t *testing.T) {
	p, _ := plain("")
	if _, err := p.Select("How?", []Choice{{"1", "a"}, {"2", "b"}}); !errors.Is(err, io.EOF) {
		t.Errorf("select err = %v", err)
	}
	if _, err := p.Input("Login", "def"); !errors.Is(err, io.EOF) {
		t.Errorf("input err = %v", err)
	}
	if _, err := p.Secret("Token"); !errors.Is(err, io.EOF) {
		t.Errorf("secret err = %v", err)
	}
}
