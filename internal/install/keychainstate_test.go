package install

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The wrapper's keychain-state file holds one known word, and nothing else is read from it: not a
// symlink, not a big file, not another word.
func TestReadKeychainState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, KeychainStateFileName)
	if got := ReadKeychainState(path); got != "" {
		t.Fatalf("no file read as %q", got)
	}
	for _, word := range []string{KeychainUnlocked, KeychainLocked, KeychainUnlockFailed} {
		if err := os.WriteFile(path, []byte(word+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := ReadKeychainState(path); got != word {
			t.Fatalf("%q read as %q", word, got)
		}
	}
	for _, bad := range []string{"hunter2", "unlocked extra", strings.Repeat("x", 100)} {
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := ReadKeychainState(path); got != "" {
			t.Fatalf("%q read as %q", bad, got)
		}
	}
	target := filepath.Join(dir, "elsewhere")
	if err := os.WriteFile(target, []byte(KeychainUnlocked), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if got := ReadKeychainState(link); got != "" {
		t.Fatalf("a symlink was followed: %q", got)
	}
}

// The wrapper writes the state beside the FIFO, only ever as one of the known words, at start and
// after each unlock, never with the password anywhere near it. It probes the keychain only outside
// a GUI session, once, before its loop: in a GUI session macOS would prompt for a locked keychain
// and the probe would block (grove's own tests did that on the operator's Mac).
func TestWorkerWrapperWritesTheKeychainState(t *testing.T) {
	s := workerWrapperUnlockScript("/x/login-keychain", "/x/creds/keychain-unlock.fifo")
	if !strings.Contains(s, `grove_keychain_state_file="/x/creds/keychain-state"`) {
		t.Fatalf("state file not beside the FIFO:\n%s", s)
	}
	for _, line := range strings.Split(s, "\n") {
		if strings.Contains(line, "grove_keychain_state ") && strings.Contains(line, "grove_pw") {
			t.Fatalf("a state write mentions the password: %s", line)
		}
	}
	if strings.Count(s, "show-keychain-info") != 1 || strings.Count(s, "grove_keychain_probe") != 2 {
		t.Fatalf("the keychain is probed other than once, before the loop:\n%s", s)
	}
	guard := strings.Index(s, `[ "$(/bin/launchctl managername 2>/dev/null)" = Aqua ] && return 0`)
	if guard < 0 || guard > strings.Index(s, "show-keychain-info") {
		t.Fatalf("the probe must skip a GUI session first:\n%s", s)
	}
	if strings.Index(s, "    grove_keychain_probe") > strings.Index(s, "while kill -0") {
		t.Fatal("the probe must run once, before the read loop")
	}
	for _, want := range []string{"grove_keychain_state unlocked", "grove_keychain_state locked", "grove_keychain_state unlock-failed"} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q:\n%s", want, s)
		}
	}
	if strings.Index(s, "grove_keychain_state unlock-failed") > strings.Index(s, "/usr/bin/security set-keychain-settings") {
		t.Fatal("a failed unlock must be recorded where it fails")
	}
}
