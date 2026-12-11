// Package tui is how grove's commands look in a terminal: one palette, tables, status words and
// check marks, on Charm's lipgloss. Every helper falls back to plain text when the writer isn't a
// terminal, NO_COLOR is set or TERM is dumb, so pipes, scripts and tests see the same columns as
// before (tabwriter, two spaces of padding) with no escape codes.
package tui

import (
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/table"
	"golang.org/x/term"
)

// The palette, the panel's (ui/src/index.css): teal accent, green, amber, red, and muted greys.
var (
	accent = lipgloss.Color("#5fd4c4")
	green  = lipgloss.Color("#6fd39a")
	amber  = lipgloss.Color("#e8b35a")
	red    = lipgloss.Color("#ee7b7b")
	muted  = lipgloss.Color("#77838a")
	line   = lipgloss.Color("#3a454c")
)

// forceStyled overrides terminal detection (tests).
var forceStyled *bool

// Styled reports whether w gets colors and boxes: a terminal, NO_COLOR unset, TERM not dumb.
func Styled(w io.Writer) bool {
	if forceStyled != nil {
		return *forceStyled
	}
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	f, ok := w.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

// Printer writes to one writer, styled or plain as Styled decides once.
type Printer struct {
	W      io.Writer
	Styled bool
}

// For is the printer for w.
func For(w io.Writer) Printer { return Printer{W: w, Styled: Styled(w)} }

func (p Printer) style(s lipgloss.Style, text string) string {
	if !p.Styled {
		return text
	}
	return s.Render(text)
}

// Tone is the color a status word reads as: good, waiting, bad, or none.
type Tone int

const (
	ToneNone Tone = iota
	ToneGood
	ToneWait
	ToneBad
	ToneMuted
)

var toneWords = []struct {
	tone  Tone
	words []string
}{
	{ToneBad, []string{"last update failed", "failed", "fail", "error", "offline", "lost", "not asked", "canceled", "cancelled", "dead", "unhealthy", "✗"}},
	{ToneWait, []string{"waiting", "pending", "updating", "updates", "installs", "restarting", "draining", "paused", "snoozed", "asked", "running", "starting", "!"}},
	{ToneGood, []string{"up to date", "ok", "online", "ready", "success", "complete", "true", "✓", "armed"}},
	{ToneMuted, []string{"-", "?", "—", "none", "false"}},
}

// ToneOf guesses a cell's tone from how it starts ("offline; …" is bad, "up to date" good).
func ToneOf(s string) Tone {
	l := strings.ToLower(strings.TrimSpace(s))
	for _, tw := range toneWords {
		for _, w := range tw.words {
			if l == w || strings.HasPrefix(l, w+" ") || strings.HasPrefix(l, w+";") || strings.HasPrefix(l, w+":") || strings.HasPrefix(l, w+",") {
				return tw.tone
			}
		}
	}
	return ToneNone
}

func toneStyle(t Tone) (lipgloss.Style, bool) {
	s := lipgloss.NewStyle()
	switch t {
	case ToneGood:
		return s.Foreground(green), true
	case ToneWait:
		return s.Foreground(amber), true
	case ToneBad:
		return s.Foreground(red), true
	case ToneMuted:
		return s.Foreground(muted), true
	}
	return s, false
}

// Color renders s in tone t.
func (p Printer) Color(t Tone, s string) string {
	st, ok := toneStyle(t)
	if !ok {
		return s
	}
	return p.style(st, s)
}

// Status colors a status word by ToneOf.
func (p Printer) Status(s string) string { return p.Color(ToneOf(s), s) }

// Mark is a check's mark: ✓ passed, ! passed with a warning, ✗ failed.
func (p Printer) Mark(ok, warn bool) string {
	switch {
	case !ok:
		return p.Color(ToneBad, "✗")
	case warn:
		return p.Color(ToneWait, "!")
	}
	return p.Color(ToneGood, "✓")
}

// Heading is a section title.
func (p Printer) Heading(s string) string {
	return p.style(lipgloss.NewStyle().Bold(true).Foreground(accent), s)
}

// Muted is secondary text: hints, timestamps, ids.
func (p Printer) Muted(s string) string { return p.style(lipgloss.NewStyle().Foreground(muted), s) }

// Code is a command the reader can run.
func (p Printer) Code(s string) string { return p.style(lipgloss.NewStyle().Foreground(accent), s) }

// Println writes a line, downsampling colors to what the terminal can show.
func (p Printer) Println(a ...any) {
	if p.Styled {
		lipgloss.Fprintln(p.W, a...)
		return
	}
	fmt.Fprintln(p.W, a...)
}

// TableOpts tunes Table. StatusCols are the columns colored by ToneOf.
type TableOpts struct {
	StatusCols []int
}

// Table writes headers and rows: a rounded, colored table on a terminal, the plain tabwriter
// columns everywhere else.
func (p Printer) Table(headers []string, rows [][]string, opts TableOpts) error {
	if !p.Styled {
		tw := tabwriter.NewWriter(p.W, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, strings.Join(headers, "\t"))
		for _, r := range rows {
			fmt.Fprintln(tw, strings.Join(r, "\t"))
		}
		return tw.Flush()
	}
	status := map[int]bool{}
	for _, c := range opts.StatusCols {
		status[c] = true
	}
	cell := lipgloss.NewStyle().Padding(0, 1)
	t := table.New().
		Border(lipgloss.RoundedBorder()).
		BorderStyle(lipgloss.NewStyle().Foreground(line)).
		Headers(headers...).
		Rows(rows...).
		StyleFunc(func(row, col int) lipgloss.Style {
			if row == table.HeaderRow {
				return cell.Bold(true).Foreground(accent)
			}
			if col == 0 {
				return cell.Bold(true)
			}
			if status[col] && row >= 0 && row < len(rows) && col < len(rows[row]) {
				if st, ok := toneStyle(ToneOf(rows[row][col])); ok {
					return st.Padding(0, 1)
				}
			}
			return cell
		})
	_, err := lipgloss.Fprintln(p.W, t.Render())
	return err
}
