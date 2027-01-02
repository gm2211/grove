package privatejob

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func fresh(t *testing.T) ([]byte, string) {
	t.Helper()
	key, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := NewTicket()
	if err != nil {
		t.Fatal(err)
	}
	return key, ticket
}

func TestSealOpenRoundTrip(t *testing.T) {
	key, ticket := fresh(t)
	for _, msg := range [][]byte{nil, []byte("statement: 1,234.56"), bytes.Repeat([]byte{7}, PadStep), bytes.Repeat([]byte("a"), MaxMessage)} {
		line, err := Seal(key, ticket, In, 0, true, msg)
		if err != nil {
			t.Fatal(err)
		}
		if !KeepOutput(line) {
			t.Fatalf("a frame of %d bytes is not kept", len(msg))
		}
		f, err := Open(key, ticket, In, 0, line)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(f.Msg, msg) || !f.Last || f.Seq != 0 {
			t.Fatalf("opened %d bytes, last %t, seq %d", len(f.Msg), f.Last, f.Seq)
		}
	}
}

func TestFrameHidesTheWordsAndTheirExactSize(t *testing.T) {
	key, ticket := fresh(t)
	a, _ := Seal(key, ticket, Out, 0, false, []byte("x"))
	b, _ := Seal(key, ticket, Out, 0, false, bytes.Repeat([]byte("secret "), 500))
	if len(a) != len(b) {
		t.Fatalf("1 byte and 3500 bytes give frames of %d and %d characters: both should be one 4 KiB step", len(a), len(b))
	}
	if strings.Contains(b, "secret") {
		t.Fatal("the frame shows its words")
	}
}

func TestOpenRefusesAnyOtherJobDirectionPositionOrKey(t *testing.T) {
	key, ticket := fresh(t)
	key2, ticket2 := fresh(t)
	line, _ := Seal(key, ticket, In, 3, false, []byte("hello"))
	cases := map[string]func() error{
		"other key":       func() error { _, err := Open(key2, ticket, In, 3, line); return err },
		"other ticket":    func() error { _, err := Open(key, ticket2, In, 3, line); return err },
		"other direction": func() error { _, err := Open(key, ticket, Out, 3, line); return err },
		"other position":  func() error { _, err := Open(key, ticket, In, 4, line); return err },
		"changed":         func() error { _, err := Open(key, ticket, In, 3, line[:len(line)-2]+"AA"); return err },
		"not a frame":     func() error { _, err := Open(key, ticket, In, 3, "hello"); return err },
	}
	for name, open := range cases {
		if open() == nil {
			t.Errorf("%s: opened", name)
		}
	}
	if _, err := Open(key, ticket, In, 3, line); err != nil {
		t.Fatalf("the right reader can't open it: %v", err)
	}
}

func TestKeepOutputDropsWhatAModelServerPrints(t *testing.T) {
	for _, l := range []string{"", "Loading model", "gpj1:", "gpj1:abc def", "gpj1:abc=", "gpj1:a+/", "gpj2:abc", " gpj1:abc", "gpj1:é"} {
		if KeepOutput(l) {
			t.Errorf("kept %q", l)
		}
	}
	if !KeepOutput("gpj1:abc-_09AZ") {
		t.Error("dropped a frame-shaped line")
	}
	if KeepOutput(FramePrefix + strings.Repeat("A", MaxLine)) {
		t.Error("kept a line over MaxLine")
	}
}

func TestKeysGiveEachKeyOutOnceAndForgetIt(t *testing.T) {
	k := NewKeys()
	key, ticket := fresh(t)
	if err := k.Put(ticket, key); err != nil {
		t.Fatal(err)
	}
	if err := k.Put(ticket, key); err != ErrTicketUse {
		t.Fatalf("second Put: %v", err)
	}
	got, ok := k.Take(ticket)
	if !ok || !bytes.Equal(got, key) {
		t.Fatal("Take didn't hand the key over")
	}
	if _, ok := k.Take(ticket); ok {
		t.Fatal("a second Take got the key")
	}
	if err := k.Put(ticket, key); err != ErrTicketUse {
		t.Fatalf("Put after Take: %v (a taken ticket must not name a new key)", err)
	}
	if k.Held() != 0 {
		t.Fatalf("Held = %d after the only key was taken", k.Held())
	}
	for _, h := range k.keys {
		if h.key != nil {
			t.Fatal("a taken key is still in memory")
		}
	}
}

func TestKeysExpireWhatNobodyTook(t *testing.T) {
	now := time.Unix(1000, 0)
	k := NewKeys()
	k.now = func() time.Time { return now }
	key, ticket := fresh(t)
	if err := k.Put(ticket, key); err != nil {
		t.Fatal(err)
	}
	held := k.keys[ticket].key
	now = now.Add(DefaultKeyTTL)
	if _, ok := k.Take(ticket); ok {
		t.Fatal("an expired key was handed over")
	}
	if !bytes.Equal(held, make([]byte, KeySize)) {
		t.Fatal("an expired key was not zeroed")
	}
	if len(k.keys) != 0 {
		t.Fatal("an expired ticket is still held")
	}
}

func TestKeysRefuseBadInputAndBoundMemory(t *testing.T) {
	k := NewKeys()
	key, _ := fresh(t)
	if err := k.Put("nope", key); err != ErrBadTicket {
		t.Fatalf("bad ticket: %v", err)
	}
	_, ticket := fresh(t)
	if err := k.Put(ticket, key[:16]); err != ErrBadKey {
		t.Fatalf("short key: %v", err)
	}
	for range MaxKeys {
		_, tk := fresh(t)
		if err := k.Put(tk, key); err != nil {
			t.Fatal(err)
		}
	}
	if err := k.Put(ticket, key); err != ErrFull {
		t.Fatalf("Put past MaxKeys: %v", err)
	}
}

func TestDropForgetsWithoutHandingOver(t *testing.T) {
	k := NewKeys()
	key, ticket := fresh(t)
	_ = k.Put(ticket, key)
	k.Drop(ticket)
	if _, ok := k.Take(ticket); ok {
		t.Fatal("a dropped key was handed over")
	}
}

func TestAdmitTakesOnlyAPrivateJobInAnOfflineFreshVM(t *testing.T) {
	good := Request{TicketOK: true, KeyOK: true, InputOK: true}
	pool := Pool{Exists: true, Offline: true, MacOS: true, ModelKnown: true}
	if got := Admit(good, pool); got != OK {
		t.Fatalf("a good private job: %s", got)
	}
	if got := Admit(good, Pool{Exists: true, MacOS: true, ModelKnown: true}); got != NotOffline {
		t.Fatalf("an isolated (not offline) pool: %s", got)
	}
	if got := Admit(Request{Env: true, TicketOK: true, KeyOK: true, InputOK: true}, pool); got != HasEnv {
		t.Fatalf("env: %s", got)
	}
	for r := OK; r <= BadInput; r++ {
		if r.String() == "" || r.Code() == "" {
			t.Fatalf("refusal %d has no text", r)
		}
	}
}
