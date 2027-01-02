package broker

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func handoverEntry(t *testing.T, job, token string) Entry {
	t.Helper()
	ph, err := NewPlaceholder()
	if err != nil {
		t.Fatal(err)
	}
	return Entry{Placeholder: ph, Job: job, Kind: KindGitHub, Token: token, CloneRepo: "owner/name"}
}

func TestRegistryHandover_CarriesEveryEntryAndTakesNoMore(t *testing.T) {
	old := NewRegistry(0)
	a, b := handoverEntry(t, "a", "tok-a"), handoverEntry(t, "b", "tok-b")
	for _, e := range []Entry{a, b} {
		if err := old.Put(e.Job, []Entry{e}); err != nil {
			t.Fatal(err)
		}
	}
	data, err := old.Seal()
	if err != nil {
		t.Fatal(err)
	}
	late := handoverEntry(t, "late", "tok-late")
	if err := old.Put("late", []Entry{late}); !errors.Is(err, ErrSealed) {
		t.Fatalf("Put after Seal = %v, want ErrSealed: its token would be lost", err)
	}
	next := NewRegistry(0)
	if n, err := next.Restore(data); err != nil || n != 2 {
		t.Fatalf("Restore = %d, %v", n, err)
	}
	if !reflect.DeepEqual(next.Job("a"), []Entry{a}) || !reflect.DeepEqual(next.Job("b"), []Entry{b}) {
		t.Fatal("an entry changed on the way")
	}
	if _, err := next.Restore(data); err == nil {
		t.Fatal("restored over live entries")
	}
	old.Unseal()
	if err := old.Put("late", []Entry{late}); err != nil {
		t.Fatalf("Put after Unseal: %v", err)
	}
}

func TestRegistryHandover_RefusesWhatItCannotCarry(t *testing.T) {
	big := NewRegistry(0)
	e := handoverEntry(t, "big", strings.Repeat("x", MaxHandover))
	if err := big.Put("big", []Entry{e}); err != nil {
		t.Fatal(err)
	}
	if _, err := big.Seal(); !errors.Is(err, ErrHandoverSize) || big.HandoverFits() {
		t.Fatalf("Seal = %v, want ErrHandoverSize", err)
	}
	if err := big.Put("more", []Entry{handoverEntry(t, "more", "tok")}); err != nil {
		t.Fatalf("a failed Seal left the registry sealed: %v", err)
	}
	for _, bad := range []string{
		"", "{", `{"version":2,"entries":[]}`,
		`{"version":1,"entries":[{"placeholder":"SECRETISH","job":"a","kind":"github","token":"tok"}]}`,
	} {
		r := NewRegistry(0)
		if _, err := r.Restore([]byte(bad)); err == nil || strings.Contains(err.Error(), "SECRETISH") || r.Len() != 0 {
			t.Errorf("Restore(%q) = %v with %d entries", bad, err, r.Len())
		}
	}
}
