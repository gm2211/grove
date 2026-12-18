package cli

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gm2211/grove/internal/install"
	"github.com/gm2211/grove/internal/ownerkey"
	"golang.org/x/crypto/ssh"
)

// testOwner is a security-key credential held in memory, in place of the Secure Enclave.
func testOwner(t *testing.T) (ssh.PublicKey, func(ownerkey.Order) ownerkey.Signed) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	type keyWire struct {
		Type, Curve string
		Point       []byte
		App         string
	}
	pub, err := ssh.ParsePublicKey(ssh.Marshal(keyWire{ssh.KeyAlgoSKECDSA256, "nistp256",
		elliptic.Marshal(elliptic.P256(), priv.X, priv.Y), "ssh:"})) //nolint:staticcheck // the wire form
	if err != nil {
		t.Fatal(err)
	}
	return pub, func(o ownerkey.Order) ownerkey.Signed {
		b, _ := json.Marshal(o)
		h := sha512.Sum512(b)
		signed := append([]byte("SSHSIG"), ssh.Marshal(struct {
			NS, Reserved, Alg string
			Hash              []byte
		}{ownerkey.Namespace, "", "sha512", h[:]})...)
		app, data := sha256.Sum256([]byte("ssh:")), sha256.Sum256(signed)
		rest := []byte{1, 0, 0, 0, 1}
		digest := sha256.Sum256(append(append(app[:], rest...), data[:]...))
		r, s, err := ecdsa.Sign(rand.Reader, priv, digest[:])
		if err != nil {
			t.Fatal(err)
		}
		sig := ssh.Marshal(ssh.Signature{Format: ssh.KeyAlgoSKECDSA256, Blob: ssh.Marshal(struct{ R, S *big.Int }{r, s}), Rest: rest})
		raw := append([]byte("SSHSIG"), ssh.Marshal(struct {
			V                 uint32
			Key               []byte
			NS, Reserved, Alg string
			Sig               []byte
		}{1, pub.Marshal(), ownerkey.Namespace, "", "sha512", sig})...)
		return ownerkey.Signed{Order: string(b), Signature: string(pem.EncodeToMemory(&pem.Block{Type: "SSH SIGNATURE", Bytes: raw}))}
	}
}

func TestObeyOwner_OnceAndOnlyTheOwner(t *testing.T) {
	old, prev := Version, installRelease
	Version = "0.2.9"
	defer func() { Version, installRelease = old, prev }()
	var installed []string
	var fail error
	installRelease = func(_ context.Context, _ install.Runner, _ install.Options, _, target string, _ io.Writer) error {
		if fail == nil {
			installed = append(installed, target)
		}
		return fail
	}
	home := t.TempDir()
	u := &updater{runner: install.ExecRunner{}, opts: install.Options{Home: home}, exe: filepath.Join(home, "grove"), dir: filepath.Join(home, "cfg")}
	if err := os.MkdirAll(u.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	const name = "mac-1"
	if err := os.MkdirAll(u.opts.ConfigDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(u.opts.ConfigDir(), "worker-identity.json"), []byte(`{"name":"`+name+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := install.InstalledWorkerName(u.opts); got != name {
		t.Fatalf("the fixture's worker is %q", got)
	}
	pub, sign := testOwner(t)
	now := time.Now()
	order := func(version string) ownerkey.Order {
		o, err := ownerkey.NewGoBack(version, []string{name, "another-mac"}, now, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	obey := func(s ownerkey.Signed) (string, error) { return u.obeyOwner(context.Background(), s, now, io.Discard) }

	// 0.1.50 is below install.OldestSafe: only the owner can send a worker there.
	back := sign(order("0.1.50"))
	if v, err := obey(back); v != "" || err == nil {
		t.Fatalf("followed a key nobody trusted here: %q, %v", v, err)
	}
	for range 2 { // trusting it twice is trusting it once
		if err := trustOwner(ownerKeysPath(u.dir), pub, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	if b, _ := os.ReadFile(ownerKeysPath(u.dir)); strings.Count(string(b), "\n") != 1 {
		t.Fatalf("owner-keys: %q", b)
	}
	fail = errors.New("no network")
	if v, err := obey(back); v != "" || err == nil {
		t.Fatalf("a failed download: %q, %v", v, err)
	}
	fail = nil // and it is tried again
	if v, err := obey(back); v != "0.1.50" || err != nil {
		t.Fatalf("the owner's order: %q, %v", v, err)
	}
	if got := install.RefusedVersion(install.WorkerGuardDir(u.dir)); got != "0.2.9" {
		t.Fatalf("the version it left is not refused: %q", got)
	}
	if v, err := obey(back); v != "" || err != nil || len(installed) != 1 {
		t.Fatalf("followed twice: %q, %v, installed %q", v, err, installed)
	}
	for _, version := range []string{"0.2.9", "0.3.0", "latest"} {
		if v, err := obey(sign(order(version))); v != "" || err == nil {
			t.Errorf("an order for %s: %q, %v", version, v, err)
		}
	}
	if _, stranger := testOwner(t); true {
		if v, err := obey(stranger(order("0.1.50"))); v != "" || err == nil {
			t.Fatalf("followed a stranger: %q, %v", v, err)
		}
	}
}

func TestWorkerGuard_FollowsAnOrderOnlyWhenIdle(t *testing.T) {
	idle, restarted, asked := false, 0, 0
	answer, answerErr := "", errors.New("signed by a stranger")
	g := &workerGuard{st: newSelfUpdateState(), idle: func() bool { return idle }, restart: func() { restarted++ },
		obey: func(context.Context, ownerkey.Signed) (string, error) { asked++; return answer, answerErr }}
	g.st.ordered(&ownerkey.Signed{Order: "{}"})
	if g.step(context.Background()) || asked != 0 {
		t.Fatal("looked at an order under a running job")
	}
	idle = true
	if g.step(context.Background()) || restarted != 0 {
		t.Fatal("restarted on a refused order")
	}
	answer, answerErr = "0.1.50", nil
	if !g.step(context.Background()) || restarted != 1 {
		t.Fatal("did not restart onto the older grove")
	}
}
