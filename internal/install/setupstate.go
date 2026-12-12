package install

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// setupStateName is the record of the last plan a role's install ran to the end on this machine:
// which grove ran it, when, and which steps it was made of. It is what lets a re-run of `grove
// setup` (or `grove install`, `grove doctor --fix`, a self-update) say what changed since: steps
// that a newer grove added, and steps it no longer has. It holds step names only, never a value a
// step wrote.
const setupStateName = "setup-state.json"

// SetupState is the content of setup-state.json.
type SetupState struct {
	Role    Role      `json:"role"`
	Version string    `json:"version"`
	At      time.Time `json:"at"`
	Steps   []string  `json:"steps"`
}

func setupStatePath(opts Options) string { return filepath.Join(opts.ConfigDir(), setupStateName) }

// LoadSetupState reads the last recorded plan for role; ok is false when there is none (a machine
// set up by a grove from before the record, or never set up).
func LoadSetupState(opts Options, role Role) (SetupState, bool) {
	b, err := os.ReadFile(setupStatePath(opts))
	if err != nil {
		return SetupState{}, false
	}
	var all map[Role]SetupState
	if json.Unmarshal(b, &all) != nil {
		return SetupState{}, false
	}
	s, ok := all[role]
	return s, ok
}

// RecordSetupState records a plan run that ended with no failed step. A dry run records nothing.
func RecordSetupState(opts Options, role Role, version string, steps []Step, now time.Time) error {
	path := setupStatePath(opts)
	all := map[Role]SetupState{}
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &all)
		if all == nil {
			all = map[Role]SetupState{}
		}
	}
	names := make([]string, 0, len(steps))
	for _, s := range steps {
		names = append(names, s.Name)
	}
	all[role] = SetupState{Role: role, Version: version, At: now.UTC(), Steps: names}
	b, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".setup-state-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// SetupDiff is what a plan has that the last recorded one didn't, and the other way round.
type SetupDiff struct {
	Added, Removed []string
}

// DiffSetup compares the last recorded plan with the one about to run.
func DiffSetup(prev SetupState, steps []Step) SetupDiff {
	before := map[string]bool{}
	for _, n := range prev.Steps {
		before[n] = true
	}
	now := map[string]bool{}
	var d SetupDiff
	for _, s := range steps {
		now[s.Name] = true
		if !before[s.Name] {
			d.Added = append(d.Added, s.Name)
		}
	}
	for _, n := range prev.Steps {
		if !now[n] {
			d.Removed = append(d.Removed, n)
		}
	}
	sort.Strings(d.Removed)
	return d
}

// PlanSummary counts what a plan run did, for the one line a re-run ends with.
type PlanSummary struct {
	Checked, Right, Changed, Root, Failed, Unavailable int
}

// SummarizePlan counts results against the plan's steps: a step with no result was already right.
func SummarizePlan(steps []Step, results []StepResult) PlanSummary {
	s := PlanSummary{Checked: len(steps)}
	for _, r := range results {
		switch {
		case r.Err != nil:
			s.Failed++
		case r.Unavailable != "":
			s.Unavailable++
		case r.Applied:
			s.Changed++
		case r.Skipped:
			s.Root++
		}
	}
	s.Right = s.Checked - s.Failed - s.Unavailable - s.Changed - s.Root
	return s
}

func (s PlanSummary) String() string {
	parts := []string{fmt.Sprintf("%d already right", s.Right), fmt.Sprintf("%d changed", s.Changed)}
	if s.Root > 0 {
		parts = append(parts, fmt.Sprintf("%d need root", s.Root))
	}
	if s.Unavailable > 0 {
		parts = append(parts, fmt.Sprintf("%d not available here", s.Unavailable))
	}
	if s.Failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", s.Failed))
	}
	return fmt.Sprintf("checked %d steps: %s", s.Checked, strings.Join(parts, ", "))
}

// PrintSetupDiff says, before a plan runs, how it differs from the last one that ran here. It
// prints nothing on a first install or when neither grove's version nor the steps changed.
func PrintSetupDiff(out io.Writer, prev SetupState, ok bool, version string, steps []Step) {
	if !ok {
		return
	}
	d := DiffSetup(prev, steps)
	if prev.Version == version && len(d.Added) == 0 && len(d.Removed) == 0 {
		return
	}
	fmt.Fprintf(out, "Last set up here by grove %s on %s; reconciling to grove %s's setup.\n",
		strings.TrimPrefix(orUnknownVersion(prev.Version), "v"), prev.At.Local().Format("2006-01-02 15:04"), strings.TrimPrefix(version, "v"))
	if len(d.Added) > 0 {
		fmt.Fprintf(out, "  new steps since then:   %s\n", strings.Join(d.Added, ", "))
	}
	if len(d.Removed) > 0 {
		fmt.Fprintf(out, "  steps no longer in it:  %s\n", strings.Join(d.Removed, ", "))
	}
}

func orUnknownVersion(v string) string {
	if v == "" {
		return "unknown"
	}
	return v
}
