package tui

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"
	"golang.org/x/term"
)

// ErrAborted is a prompt the person left (Esc or Ctrl-C on a terminal).
var ErrAborted = errors.New("aborted")

// Choice is one option of Select: Key is what Select returns (and what a plain prompt accepts
// typed), Label what the person reads.
type Choice struct {
	Key   string
	Label string
}

// Prompter asks questions: huh forms on a terminal, plain lines everywhere else (pipes, tests,
// NO_COLOR), so a script can still answer by writing lines to stdin.
type Prompter struct {
	In     io.Reader
	Out    io.Writer
	Styled bool
	// Closed is set once a plain prompt read end of input with no answer (stdin closed, /dev/null):
	// callers use it to stop asking instead of retrying.
	Closed bool
	br     *bufio.Reader
}

// Prompts is the prompter for in and out: styled when both are a terminal and Styled(out).
func Prompts(in io.Reader, out io.Writer) *Prompter {
	f, ok := in.(*os.File)
	styled := ok && term.IsTerminal(int(f.Fd())) && Styled(out)
	return &Prompter{In: in, Out: out, Styled: styled}
}

// line reads one trimmed line, sharing one buffer across prompts so no answer is lost. End of
// input (or any read error) with no text is an error, never an empty answer: an empty line is
// "take the default", a closed stdin is nobody answering. A last line with text but no newline is
// still an answer.
func (p *Prompter) line() (string, error) {
	if p.br == nil {
		if br, ok := p.In.(*bufio.Reader); ok {
			p.br = br
		} else {
			p.br = bufio.NewReader(p.In)
		}
	}
	s, err := p.br.ReadString('\n')
	if err != nil && strings.TrimSpace(s) == "" {
		p.Closed = true
		return "", err
	}
	return strings.TrimSpace(s), nil
}

// run shows one form field, then replaces it with done(): the question and its answer on one line,
// so what scrolls up is what was chosen (never a secret). Bubble Tea leaves part of a finished
// inline form on screen, so run first makes room for the field (scrolling now, not mid-form),
// saves the cursor there, and afterwards goes back to it and clears what the form left. lines are
// the texts the field shows, to size that room.
func (p *Prompter) run(done func() string, lines []string, field huh.Field) error {
	room := p.height(lines)
	fmt.Fprint(p.Out, strings.Repeat("\n", room)+fmt.Sprintf("\x1b[%dA", room)+"\x1b7")
	err := huh.NewForm(huh.NewGroup(field)).
		WithTheme(huh.ThemeFunc(theme)).
		WithShowHelp(false).
		WithInput(p.In).
		WithOutput(p.Out).
		Run()
	fmt.Fprint(p.Out, "\x1b8\x1b[J")
	if errors.Is(err, huh.ErrUserAborted) {
		return ErrAborted
	}
	if err == nil {
		fmt.Fprintln(p.Out, done())
	}
	return err
}

// height is how many terminal rows lines take inside a form (border and cursor columns), plus a
// row of slack.
func (p *Prompter) height(lines []string) int {
	width := 80
	if f, ok := p.Out.(*os.File); ok {
		if w, _, err := term.GetSize(int(f.Fd())); err == nil && w > 8 {
			width = w
		}
	}
	rows := 1
	for _, l := range lines {
		n := lipgloss.Width(l) + 4
		rows += max(1, (n+width-1)/width)
	}
	return rows
}

// Confirm asks a yes/no question; Enter takes def.
func (p *Prompter) Confirm(title string, def bool) (bool, error) {
	if p.Styled {
		v := def
		err := p.run(func() string { return p.answered(title, map[bool]string{true: "Yes", false: "No"}[v]) }, []string{title, "Yes No"},
			huh.NewConfirm().Title(strings.TrimSpace(title)).Affirmative("Yes").Negative("No").Value(&v))
		return v, err
	}
	hint := "[Y/n]"
	if !def {
		hint = "[y/N]"
	}
	fmt.Fprintf(p.Out, "%s %s ", title, hint)
	a, err := p.line()
	if err != nil {
		fmt.Fprintln(p.Out)
		return false, err
	}
	switch strings.ToLower(a) {
	case "":
		return def, nil
	case "y", "yes":
		return true, nil
	}
	return false, nil
}

// Select asks for one of choices; the first is the default. It returns the chosen Key. On a plain
// prompt the person types a key (Enter for a choice whose key is empty, or the first).
func (p *Prompter) Select(title string, choices []Choice) (string, error) {
	if len(choices) == 0 {
		return "", errors.New("no choices")
	}
	if p.Styled {
		opts := make([]huh.Option[string], len(choices))
		for i, c := range choices {
			opts[i] = huh.NewOption(c.Label, c.Key)
		}
		v := choices[0].Key
		label := func() string {
			for _, c := range choices {
				if c.Key == v {
					return c.Label
				}
			}
			return v
		}
		lines := []string{title}
		for _, c := range choices {
			lines = append(lines, c.Label)
		}
		err := p.run(func() string { return p.answered(title, label()) }, lines,
			huh.NewSelect[string]().Title(strings.TrimSpace(title)).Options(opts...).Value(&v))
		return v, err
	}
	fmt.Fprintln(p.Out, title)
	for _, c := range choices {
		key := c.Key
		if key == "" {
			key = "Enter"
		}
		fmt.Fprintf(p.Out, "    %-5s  %s\n", key, c.Label)
	}
	for {
		fmt.Fprintf(p.Out, "  > ")
		a, err := p.line()
		if err != nil {
			fmt.Fprintln(p.Out)
			return "", err
		}
		a = strings.ToLower(a)
		if a == "" {
			return choices[0].Key, nil
		}
		for _, c := range choices {
			if strings.EqualFold(a, c.Key) {
				return c.Key, nil
			}
		}
		fmt.Fprintf(p.Out, "  %q isn't one of the choices.\n", a)
		if p.br != nil && p.br.Buffered() == 0 && !p.interactive() {
			return "", ErrAborted // a script ran out of answers
		}
	}
}

// Input asks for a line of text; Enter takes def.
func (p *Prompter) Input(title, def string) (string, error) {
	if p.Styled {
		var v string
		shown := func() string {
			if strings.TrimSpace(v) == "" {
				return def
			}
			return strings.TrimSpace(v)
		}
		err := p.run(func() string { return p.answered(title, shown()) }, []string{title, def},
			huh.NewInput().Title(strings.TrimSpace(title)).Placeholder(def).Value(&v))
		v = shown()
		return strings.TrimSpace(v), err
	}
	if def != "" {
		fmt.Fprintf(p.Out, "%s [%s]: ", title, def)
	} else {
		fmt.Fprintf(p.Out, "%s: ", title)
	}
	a, err := p.line()
	if err != nil {
		fmt.Fprintln(p.Out)
		return "", err
	}
	if a != "" {
		return a, nil
	}
	return def, nil
}

// Secret asks for a value without showing it: masked on a terminal, never echoed. On a plain
// prompt it reads the terminal with echo off when stdin is one, and a line otherwise (scripts).
func (p *Prompter) Secret(title string) (string, error) {
	if p.Styled {
		var v string
		err := p.run(func() string {
			if strings.TrimSpace(v) == "" {
				return p.answered(title, "(nothing)")
			}
			return p.answered(title, "(hidden)")
		}, []string{title, ""}, huh.NewInput().Title(strings.TrimSpace(title)).EchoMode(huh.EchoModePassword).Value(&v))
		return strings.TrimSpace(v), err
	}
	fmt.Fprintf(p.Out, "%s (nothing shows as you type): ", title)
	if f, ok := p.In.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		b, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(p.Out)
		return strings.TrimSpace(string(b)), err
	}
	v, err := p.line()
	fmt.Fprintln(p.Out)
	return v, err
}

// answered is a finished question: the title, then the answer in green.
func (p *Prompter) answered(title, answer string) string {
	t := strings.TrimSpace(title)
	return "  " + lipgloss.NewStyle().Foreground(accent).Render(t) + " " + lipgloss.NewStyle().Foreground(green).Render(answer)
}

func (p *Prompter) interactive() bool {
	f, ok := p.In.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

// theme is huh's base theme in grove's palette.
func theme(isDark bool) *huh.Styles {
	t := huh.ThemeBase(isDark)
	t.Focused.Title = t.Focused.Title.Foreground(accent).Bold(true)
	t.Focused.Description = t.Focused.Description.Foreground(muted)
	t.Focused.SelectSelector = t.Focused.SelectSelector.Foreground(accent)
	t.Focused.SelectedOption = t.Focused.SelectedOption.Foreground(green)
	t.Focused.FocusedButton = t.Focused.FocusedButton.Background(accent).Foreground(lipgloss.Color("#0b1215"))
	t.Focused.TextInput.Cursor = t.Focused.TextInput.Cursor.Foreground(accent)
	t.Focused.TextInput.Prompt = t.Focused.TextInput.Prompt.Foreground(accent)
	t.Focused.Base = t.Focused.Base.BorderForeground(line)
	t.Blurred = t.Focused
	return t
}
