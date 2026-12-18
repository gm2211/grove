package install

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCapLogsTrimsOnlyBigOwnedLogsToTheirTail(t *testing.T) {
	dir := t.TempDir()
	var big strings.Builder
	for i := 0; big.Len() < 4000; i++ {
		big.WriteString("line ")
		big.WriteString(strings.Repeat("x", i%7))
		big.WriteString("\n")
	}
	big.WriteString("the last line\n")
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	bigLog := write("broker.err.log", big.String())
	small := write("broker.log", "small\n")
	other := write("notes.txt", big.String())
	target := write("target", big.String())
	if err := os.Symlink(target, filepath.Join(dir, "link.log")); err != nil {
		t.Fatal(err)
	}

	got := CapLogs(dir, 1000, 300)
	if !slices.Equal(got, []string{bigLog}) {
		t.Fatalf("trimmed %v, want only %s", got, bigLog)
	}
	data, _ := os.ReadFile(bigLog)
	if len(data) > 300+200 {
		t.Fatalf("trimmed log is %d bytes, want about 300", len(data))
	}
	text := string(data)
	if !strings.HasPrefix(text, "--- grove trimmed this log") || !strings.HasSuffix(text, "the last line\n") {
		t.Fatalf("trimmed log = %q, want the marker then the tail", text)
	}
	body := text[strings.Index(text, "\n")+1:]
	if !strings.HasPrefix(body, "line ") {
		t.Fatalf("tail starts mid-line: %q", body[:20])
	}
	for _, p := range []string{small, other, target} {
		if b, _ := os.ReadFile(p); len(b) == 0 || strings.HasPrefix(string(b), "---") {
			t.Fatalf("%s was changed", p)
		}
	}
	// A writer holding the log open in append mode, as launchd does, carries on at the new end.
	f, err := os.OpenFile(bigLog, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString("after\n"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(bigLog); !strings.HasSuffix(string(b), "the last line\nafter\n") || len(b) > 600 {
		t.Fatalf("append after a trim: %d bytes, tail %q", len(b), string(b[len(b)-20:]))
	}
}

func TestCapLogsAppendingWriterAcrossATrim(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "serve.err.log")
	w, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	for range 200 {
		w.WriteString(strings.Repeat("y", 49) + "\n")
	}
	if got := CapLogs(dir, 5000, 1000); len(got) != 1 {
		t.Fatalf("trimmed %v", got)
	}
	w.WriteString("next\n")
	info, _ := os.Stat(p)
	if info.Size() > 1200 {
		t.Fatalf("log is %d bytes after the trim and one more line", info.Size())
	}
}

func TestPruneUpdateBackupsKeepsTheNewestByVersion(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "grove")
	for _, name := range []string{"grove", "grove.0.1.9.bak", "grove.0.1.10.bak", "grove.0.1.100.bak", "grove.0.1.99.bak", "grove.dev.bak", "grove.v0.1.1.bak", "other.0.1.1.bak"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("bin"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	removed := PruneUpdateBackups(exe, 2)
	want := []string{filepath.Join(dir, "grove.0.1.10.bak"), filepath.Join(dir, "grove.0.1.9.bak")}
	if !slices.Equal(removed, want) {
		t.Fatalf("removed %v, want %v", removed, want)
	}
	for _, keep := range []string{"grove", "grove.0.1.100.bak", "grove.0.1.99.bak", "grove.dev.bak", "grove.v0.1.1.bak", "other.0.1.1.bak"} {
		if _, err := os.Stat(filepath.Join(dir, keep)); err != nil {
			t.Fatalf("%s was removed", keep)
		}
	}
}

func TestDiskGuardPrunesTartCachesOnlyThroughTheShim(t *testing.T) {
	r := NewFakeRunner()
	g := &DiskGuard{Runner: r, TartBin: "/Users/w/.config/grove/bin/tart"}
	g.Once(context.Background())
	if !r.CalledWith("/Users/w/.config/grove/bin/tart prune --entries caches --older-than 7") {
		t.Fatalf("calls = %v, want one cache prune through the shim", r.Calls)
	}
	if len(r.Calls) != 1 {
		t.Fatalf("calls = %v, want exactly one", r.Calls)
	}

	r = NewFakeRunner()
	(&DiskGuard{Runner: r}).Once(context.Background())
	if len(r.Calls) != 0 {
		t.Fatalf("no Tart shim, but calls = %v", r.Calls)
	}
}

func TestCapLogMarkerNamesWhatWasKept(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.log")
	os.WriteFile(p, []byte(strings.Repeat("a\n", 100)), 0o644)
	ok, err := capLog(p, 10, 6, time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC))
	if err != nil || !ok {
		t.Fatalf("capLog = %v, %v", ok, err)
	}
	b, _ := os.ReadFile(p)
	if !strings.HasPrefix(string(b), "--- grove trimmed this log to its last 4 bytes at 2026-12-18T00:00:00Z ---\n") {
		t.Fatalf("got %q", b)
	}
}
