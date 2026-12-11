package tui

import (
	"bytes"
	"strings"
	"testing"
)

func styled(t *testing.T, on bool) {
	t.Helper()
	forceStyled = &on
	t.Cleanup(func() { forceStyled = nil })
}

// Off a terminal the table is exactly the old tabwriter output: scripts and tests that read it
// keep working.
func TestPlainTableIsTabwriter(t *testing.T) {
	var b bytes.Buffer
	if err := For(&b).Table([]string{"NAME", "STATUS"}, [][]string{{"studio", "online"}, {"servers-MacBook-Pro.local", "offline"}}, TableOpts{StatusCols: []int{1}}); err != nil {
		t.Fatal(err)
	}
	want := "NAME                       STATUS\nstudio                     online\nservers-MacBook-Pro.local  offline\n"
	if b.String() != want {
		t.Fatalf("got\n%q\nwant\n%q", b.String(), want)
	}
}

func TestStyledTableHasBoxAndColor(t *testing.T) {
	styled(t, true)
	var b bytes.Buffer
	p := Printer{W: &b, Styled: true}
	if err := p.Table([]string{"MAC", "NEXT"}, [][]string{{"studio", "up to date"}, {"mbp", "offline; later"}}, TableOpts{StatusCols: []int{1}}); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{"╭", "╰", "studio", "up to date", "offline; later"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
}

func TestToneOf(t *testing.T) {
	for s, want := range map[string]Tone{
		"up to date": ToneGood, "online": ToneGood, "offline; back later": ToneBad,
		"updates to 0.1.77 once idle": ToneWait, "last update failed: x": ToneBad, "failed": ToneBad,
		"?": ToneMuted, "studio": ToneNone,
	} {
		if got := ToneOf(s); got != want {
			t.Errorf("ToneOf(%q) = %v, want %v", s, got, want)
		}
	}
}

func TestPlainHasNoEscapes(t *testing.T) {
	var b bytes.Buffer
	p := For(&b)
	p.Println(p.Heading("Latest grove"), p.Status("failed"), p.Mark(false, false), p.Muted("x"))
	if strings.Contains(b.String(), "\x1b") {
		t.Fatalf("escape codes off a terminal: %q", b.String())
	}
}
