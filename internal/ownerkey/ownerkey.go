// Package ownerkey checks orders signed by the fleet owner's own key.
//
// A machine goes back by itself one step, to its own last good grove, and never below the oldest
// safe version (install.GoBack). Going further back, or sending machines back on request, can
// reopen a hole that was fixed, so it takes the owner: an order signed by a key that lives in the
// Secure Enclave of the owner's Mac and signs only after a fingerprint. The control plane carries the
// order and can't make, change, extend or repeat one.
//
// The key is an SSH security-key credential (sk-ecdsa), which macOS keeps in the Secure Enclave, and
// the signature is OpenSSH's own format (PROTOCOL.sshsig), made by ssh-keygen -Y sign. grove never
// holds the private key; a machine keeps only public keys, in a file its own user wrote.
package ownerkey

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// Namespace keeps a signature made for anything else (a git commit, a login) from being an order.
const Namespace = "grove-owner-order"

// MaxLife bounds how long an order may be acted on.
const MaxLife = 24 * time.Hour

// MaxSize bounds a signed order on the wire.
const MaxSize = 16 << 10

const actionGoBack = "go-back"

// Order sends the named workers to an older release. Every field is signed.
type Order struct {
	Action  string    `json:"action"`
	Version string    `json:"version"` // without the leading "v"
	Workers []string  `json:"workers"`
	ID      string    `json:"id"` // a machine acts on it once
	Issued  time.Time `json:"issued"`
	Expires time.Time `json:"expires"`
}

// Signed is an order as it travels: the exact bytes that were signed, and the signature.
type Signed struct {
	Order     string `json:"order"`
	Signature string `json:"signature"`
}

// NewGoBack is an order for workers to go to version, good for life from now.
func NewGoBack(version string, workers []string, now time.Time, life time.Duration) (Order, error) {
	if len(workers) == 0 {
		return Order{}, errors.New("name the workers")
	}
	if life <= 0 || life > MaxLife {
		return Order{}, fmt.Errorf("an order is good for at most %s", MaxLife)
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return Order{}, err
	}
	now = now.UTC().Truncate(time.Second)
	return Order{Action: actionGoBack, Version: strings.TrimPrefix(version, "v"), Workers: workers,
		ID: hex.EncodeToString(id), Issued: now, Expires: now.Add(life)}, nil
}

// Read decodes s without checking its signature: enough to pass it on, never to act on it.
func Read(s Signed) (Order, error) {
	var o Order
	if len(s.Order)+len(s.Signature) > MaxSize {
		return o, errors.New("the order is too large")
	}
	dec := json.NewDecoder(strings.NewReader(s.Order))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&o); err != nil {
		return o, fmt.Errorf("not an order: %w", err)
	}
	if dec.More() {
		return o, errors.New("not an order: more than one value")
	}
	return o, nil
}

// Verify returns the order in s if one of keys signed it, it names worker, and now is within its
// life. Whether it was acted on before is the caller's to know, by its ID.
func Verify(s Signed, keys []ssh.PublicKey, worker string, now time.Time) (Order, error) {
	o, err := Read(s)
	if err != nil {
		return o, err
	}
	if err := verifySignature([]byte(s.Order), s.Signature, keys); err != nil {
		return o, err
	}
	switch {
	case o.Action != actionGoBack:
		return o, fmt.Errorf("unknown order %q", o.Action)
	case len(o.ID) < 16:
		return o, errors.New("the order has no ID")
	case worker == "" || !slices.Contains(o.Workers, worker):
		return o, errors.New("the order is for other workers")
	case o.Expires.Sub(o.Issued) > MaxLife || now.After(o.Expires):
		return o, errors.New("the order has expired")
	case now.Before(o.Issued.Add(-5 * time.Minute)):
		return o, errors.New("the order is from the future; check this machine's clock")
	}
	return o, nil
}

// ParseKey reads one public key line. Only a security-key credential is an owner's key: any other
// kind is a file that a program could copy.
func ParseKey(line string) (ssh.PublicKey, error) {
	key, _, _, rest, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil {
		return nil, fmt.Errorf("not an SSH public key: %w", err)
	}
	if len(bytes.TrimSpace(rest)) > 0 {
		return nil, errors.New("one key at a time")
	}
	if key.Type() != ssh.KeyAlgoSKECDSA256 {
		return nil, fmt.Errorf("a %s key is not kept in hardware; an owner's key is %s", key.Type(), ssh.KeyAlgoSKECDSA256)
	}
	return key, nil
}

// LoadKeys reads the owner's keys this machine trusts; none when the file isn't there.
func LoadKeys(path string) ([]ssh.PublicKey, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var keys []ssh.PublicKey
	for line := range strings.Lines(string(b)) {
		if line = strings.TrimSpace(line); line == "" || line[0] == '#' {
			continue
		}
		key, err := ParseKey(line)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		keys = append(keys, key)
	}
	return keys, nil
}

const magic = "SSHSIG"

// sigBlob and signedBlob are PROTOCOL.sshsig's two structures, after the magic.
type sigBlob struct {
	Version   uint32
	PublicKey []byte
	Namespace string
	Reserved  string
	HashAlg   string
	Signature []byte
}

type signedBlob struct {
	Namespace string
	Reserved  string
	HashAlg   string
	Hash      []byte
}

func verifySignature(message []byte, armored string, keys []ssh.PublicKey) error {
	block, rest := pem.Decode([]byte(armored))
	if block == nil || block.Type != "SSH SIGNATURE" || len(bytes.TrimSpace(rest)) > 0 {
		return errors.New("not an SSH signature")
	}
	raw, ok := bytes.CutPrefix(block.Bytes, []byte(magic))
	if !ok {
		return errors.New("not an SSH signature")
	}
	var blob sigBlob
	if err := ssh.Unmarshal(raw, &blob); err != nil || blob.Version != 1 {
		return errors.New("an SSH signature grove can't read")
	}
	if blob.Namespace != Namespace {
		return fmt.Errorf("the signature is for %q, not an owner's order", blob.Namespace)
	}
	var hash []byte
	switch blob.HashAlg {
	case "sha256":
		h := sha256.Sum256(message)
		hash = h[:]
	case "sha512":
		h := sha512.Sum512(message)
		hash = h[:]
	default:
		return fmt.Errorf("the signature uses an unknown hash %q", blob.HashAlg)
	}
	i := slices.IndexFunc(keys, func(k ssh.PublicKey) bool { return bytes.Equal(k.Marshal(), blob.PublicKey) })
	if i < 0 {
		return errors.New("signed by a key this machine doesn't trust as the owner's")
	}
	var sig ssh.Signature
	if err := ssh.Unmarshal(blob.Signature, &sig); err != nil {
		return errors.New("an SSH signature grove can't read")
	}
	if strings.HasPrefix(keys[i].Type(), "sk-") && (len(sig.Rest) != 5 || sig.Rest[0]&1 == 0) {
		return errors.New("the key signed without anyone present")
	}
	signed := append([]byte(magic), ssh.Marshal(signedBlob{blob.Namespace, blob.Reserved, blob.HashAlg, hash})...)
	if err := keys[i].Verify(signed, &sig); err != nil {
		return errors.New("the signature does not match the order")
	}
	return nil
}
