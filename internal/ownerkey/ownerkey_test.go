package ownerkey

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// enclave stands in for the Secure Enclave: a security-key credential held in memory.
type enclave struct {
	priv *ecdsa.PrivateKey
	pub  ssh.PublicKey
}

const app = "ssh:"

func newEnclave(t *testing.T) enclave {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	point := elliptic.Marshal(elliptic.P256(), priv.X, priv.Y) //nolint:staticcheck // the wire form
	pub, err := ssh.ParsePublicKey(ssh.Marshal(struct {
		Type, Curve string
		Point       []byte
		App         string
	}{ssh.KeyAlgoSKECDSA256, "nistp256", point, app}))
	if err != nil {
		t.Fatal(err)
	}
	return enclave{priv, pub}
}

func (e enclave) sign(t *testing.T, message, namespace string, flags byte) string {
	t.Helper()
	h := sha512.Sum512([]byte(message))
	signed := append([]byte(magic), ssh.Marshal(signedBlob{namespace, "", "sha512", h[:]})...)
	appHash, dataHash := sha256.Sum256([]byte(app)), sha256.Sum256(signed)
	counter := []byte{0, 0, 0, 7}
	inner := append(append(append(appHash[:], flags), counter...), dataHash[:]...)
	digest := sha256.Sum256(inner)
	r, s, err := ecdsa.Sign(rand.Reader, e.priv, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := ssh.Marshal(ssh.Signature{Format: ssh.KeyAlgoSKECDSA256,
		Blob: ssh.Marshal(struct{ R, S *big.Int }{r, s}), Rest: append([]byte{flags}, counter...)})
	raw := append([]byte(magic), ssh.Marshal(sigBlob{1, e.pub.Marshal(), namespace, "", "sha512", sig})...)
	return string(pem.EncodeToMemory(&pem.Block{Type: "SSH SIGNATURE", Bytes: raw}))
}

func (e enclave) order(t *testing.T, o Order) Signed {
	t.Helper()
	b, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	return Signed{Order: string(b), Signature: e.sign(t, string(b), Namespace, 1)}
}

var now = time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)

func goBack(t *testing.T, workers ...string) Order {
	t.Helper()
	o, err := NewGoBack("v0.1.106", workers, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestVerify_OnlyTheOwnersOwnWords(t *testing.T) {
	owner, other := newEnclave(t), newEnclave(t)
	keys := []ssh.PublicKey{owner.pub}
	good := owner.order(t, goBack(t, "mac-1", "mac-2"))
	if o, err := Verify(good, keys, "mac-2", now.Add(time.Minute)); err != nil || o.Version != "0.1.106" {
		t.Fatalf("a good order: %+v, %v", o, err)
	}

	long := goBack(t, "mac-1")
	long.Expires = long.Issued.Add(48 * time.Hour)
	unnamed := goBack(t, "mac-1")
	unnamed.ID = ""
	strange := goBack(t, "mac-1")
	strange.Action = "run"
	changed := good
	changed.Order = strings.Replace(changed.Order, "0.1.106", "0.1.101", 1)
	elsewhere := good
	elsewhere.Signature = owner.sign(t, good.Order, "git", 1)
	untouched := good
	untouched.Signature = owner.sign(t, good.Order, Namespace, 0)
	extra := good
	extra.Order = strings.Replace(good.Order, "{", `{"force":true,`, 1)
	extra.Signature = owner.sign(t, extra.Order, Namespace, 1)
	for name, c := range map[string]struct {
		s      Signed
		keys   []ssh.PublicKey
		worker string
		at     time.Time
	}{
		"another key":          {other.order(t, goBack(t, "mac-1")), keys, "mac-1", now},
		"no key trusted":       {good, nil, "mac-1", now},
		"another worker":       {good, keys, "mac-3", now},
		"a worker of no name":  {good, keys, "", now},
		"expired":              {good, keys, "mac-1", now.Add(61 * time.Minute)},
		"not yet":              {good, keys, "mac-1", now.Add(-time.Hour)},
		"too long a life":      {owner.order(t, long), keys, "mac-1", now},
		"no ID":                {owner.order(t, unnamed), keys, "mac-1", now},
		"another action":       {owner.order(t, strange), keys, "mac-1", now},
		"a changed version":    {changed, keys, "mac-1", now},
		"signed for git":       {elsewhere, keys, "mac-1", now},
		"nobody at the key":    {untouched, keys, "mac-1", now},
		"a field grove misses": {extra, keys, "mac-1", now},
		"no signature":         {Signed{Order: good.Order}, keys, "mac-1", now},
		"nothing":              {Signed{}, keys, "mac-1", now},
	} {
		if _, err := Verify(c.s, c.keys, c.worker, c.at); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Signatures come from ssh-keygen; this holds the parser to its real output, with a software key
// since a test can't touch a fingerprint reader. ParseKey refuses that kind of key.
func TestVerifySignature_ReadsWhatSSHKeygenWrites(t *testing.T) {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("no ssh-keygen")
	}
	key := filepath.Join(t.TempDir(), "key")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	line, err := os.ReadFile(key + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseKey(string(line)); err == nil {
		t.Error("a key kept in a file was taken as an owner's")
	}
	pub, _, _, _, err := ssh.ParseAuthorizedKey(line)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("ssh-keygen", "-Y", "sign", "-n", Namespace, "-f", key)
	cmd.Stdin = strings.NewReader("an order")
	sig, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if err := verifySignature([]byte("an order"), string(sig), []ssh.PublicKey{pub}); err != nil {
		t.Error(err)
	}
	if verifySignature([]byte("another order"), string(sig), []ssh.PublicKey{pub}) == nil {
		t.Error("a signature for other words was accepted")
	}
}

func TestLoadKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "owner-keys")
	if keys, err := LoadKeys(path); err != nil || len(keys) != 0 {
		t.Fatalf("no file: %v, %v", keys, err)
	}
	line := string(ssh.MarshalAuthorizedKey(newEnclave(t).pub))
	if err := os.WriteFile(path, []byte("# mine\n\n"+line), 0o600); err != nil {
		t.Fatal(err)
	}
	if keys, err := LoadKeys(path); err != nil || len(keys) != 1 {
		t.Fatalf("one key: %v, %v", keys, err)
	}
	if err := os.WriteFile(path, []byte(line+"garbage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKeys(path); err == nil {
		t.Fatal("a file grove can't read in full was trusted in part")
	}
}
