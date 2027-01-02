// Package privatejob holds the pure parts of a private job: a job whose input only its caller and
// the job's own VM can read, and that leaves nothing readable behind once it ends. Argos uses it to
// run a local model on words that must never leave the operator's machines (bank statements,
// exported email), in a Grove VM instead of on the Studio itself. docs/PRIVATE-JOBS.md has the
// design; spec/lean/Grove/PrivateJob.lean proves what it promises and names what it assumes.
//
// The idea, in one line: everything grove keeps or sends is ciphertext under a key that lives
// only in memory and dies with the job.
//
//   - The caller seals the input under a fresh key (Seal, direction In) before submitting. The
//     dispatch payload, which Nomad keeps on the control plane's disk, holds that ciphertext only.
//   - The key travels in memory only: in the submit body, into Keys (grove serve's memory), taken
//     exactly once by the job's runner, which hands it to the VM on the exec channel's stdin. It is
//     never in the payload, dispatch meta, the job record, a log or an API answer.
//   - The VM is offline (fleet.yaml `network: offline`) and runs this one job, then is deleted.
//   - The guest seals every output line (direction Out), and the runner keeps only lines that are
//     frames (KeepOutput): what a model server prints by itself never reaches Nomad's logs.
//   - Admit refuses every request field that grove would store in the clear (script, env, meta,
//     repo, secrets, credentials, an environment or Xcode) and any rerun, which would need the
//     key a second time.
//
// Once the job is over the key exists nowhere (Keys gave it away and forgot it, the runner and the
// VM are gone, the caller drops it after reading the answer), so every stored copy is noise.
package privatejob

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"

	"golang.org/x/crypto/chacha20poly1305"
)

// Magic starts every frame line, and is bound into every frame's associated data.
const Magic = "gpj1"

// FramePrefix starts every frame line: Magic and a colon, then base64url (no padding) of
// nonce || ciphertext.
const FramePrefix = Magic + ":"

// KeySize is the size of a private job's key: XChaCha20-Poly1305's.
const KeySize = chacha20poly1305.KeySize

// PadStep is the padding quantum: a frame's plaintext is padded to a multiple of it, so grove's
// stored copies give away a message's size only to the nearest 4 KiB.
const PadStep = 4096

// MaxMessage bounds one frame's message. The input is one frame; a long answer is many.
const MaxMessage = 1 << 20

// MaxLine bounds a frame line: the padded maximum message, its nonce and tag, in base64.
var MaxLine = len(FramePrefix) + base64.RawURLEncoding.EncodedLen(
	chacha20poly1305.NonceSizeX+padded(innerHeader+MaxMessage)+chacha20poly1305.Overhead)

// innerHeader is a frame plaintext's header: flags (1 byte), sequence number (4) and message
// length (4), all big-endian.
const innerHeader = 9

// Direction is which way a frame goes: In (caller to guest) or Out (guest to caller). It is bound
// into the frame, so a guest can't echo the input back as if it were an answer.
type Direction string

const (
	In  Direction = "in"
	Out Direction = "out"
)

// TicketRE is a ticket: 64 lowercase hex characters (32 random bytes). The caller picks it; it
// names the job's key in Keys and is bound into every frame, so a frame of one job never opens as
// another's.
var TicketRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// NewTicket returns a fresh random ticket.
func NewTicket() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// NewKey returns a fresh random key.
func NewKey() ([]byte, error) {
	k := make([]byte, KeySize)
	if _, err := rand.Read(k); err != nil {
		return nil, err
	}
	return k, nil
}

func padded(n int) int { return (n + PadStep - 1) / PadStep * PadStep }

// ad is a frame's associated data: Magic, ticket, direction, sequence number and whether it is the
// last frame. Changing any of them makes Open refuse the frame.
func ad(ticket string, dir Direction, seq uint32, last bool) []byte {
	return []byte(Magic + "|" + ticket + "|" + string(dir) + "|" + strconv.FormatUint(uint64(seq), 10) + "|" + strconv.FormatBool(last))
}

// Seal makes one frame line (without a newline) carrying msg.
func Seal(key []byte, ticket string, dir Direction, seq uint32, last bool, msg []byte) (string, error) {
	if len(key) != KeySize {
		return "", errors.New("privatejob: key must be 32 bytes")
	}
	if !TicketRE.MatchString(ticket) {
		return "", errors.New("privatejob: bad ticket")
	}
	if dir != In && dir != Out {
		return "", errors.New("privatejob: bad direction")
	}
	if len(msg) > MaxMessage {
		return "", fmt.Errorf("privatejob: message over %d bytes", MaxMessage)
	}
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return "", err
	}
	plain := make([]byte, padded(innerHeader+len(msg)))
	if last {
		plain[0] = 1
	}
	binary.BigEndian.PutUint32(plain[1:5], seq)
	binary.BigEndian.PutUint32(plain[5:9], uint32(len(msg)))
	copy(plain[innerHeader:], msg)
	nonce := make([]byte, chacha20poly1305.NonceSizeX, chacha20poly1305.NonceSizeX+len(plain)+aead.Overhead())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := aead.Seal(nonce, nonce, plain, ad(ticket, dir, seq, last))
	clear(plain)
	return FramePrefix + base64.RawURLEncoding.EncodeToString(out), nil
}

// Frame is an opened frame.
type Frame struct {
	Seq  uint32
	Last bool
	Msg  []byte
}

// Open reads one frame line made by Seal with the same key, ticket and direction, which the
// reader expects at sequence number seq (the input is frame 0; an answer's frames count up from
// 0). A frame of another job, direction or position, or whose last flag was changed, is refused.
func Open(key []byte, ticket string, dir Direction, seq uint32, line string) (Frame, error) {
	if len(key) != KeySize {
		return Frame{}, errors.New("privatejob: key must be 32 bytes")
	}
	if !KeepOutput(line) {
		return Frame{}, errors.New("privatejob: not a frame")
	}
	raw, err := base64.RawURLEncoding.DecodeString(line[len(FramePrefix):])
	if err != nil || len(raw) < chacha20poly1305.NonceSizeX+chacha20poly1305.Overhead+PadStep {
		return Frame{}, errors.New("privatejob: not a frame")
	}
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return Frame{}, err
	}
	nonce, ct := raw[:chacha20poly1305.NonceSizeX], raw[chacha20poly1305.NonceSizeX:]
	for _, last := range []bool{false, true} {
		if plain, err := aead.Open(nil, nonce, ct, ad(ticket, dir, seq, last)); err == nil {
			return parseInner(plain, seq, last)
		}
	}
	return Frame{}, errors.New("privatejob: frame does not open with this key, ticket, direction and sequence number")
}

func parseInner(plain []byte, seq uint32, last bool) (Frame, error) {
	defer clear(plain)
	if len(plain) < innerHeader || len(plain)%PadStep != 0 {
		return Frame{}, errors.New("privatejob: bad frame")
	}
	if (plain[0] == 1) != last || plain[0] > 1 || binary.BigEndian.Uint32(plain[1:5]) != seq {
		return Frame{}, errors.New("privatejob: bad frame header")
	}
	n := binary.BigEndian.Uint32(plain[5:9])
	if int(n) > len(plain)-innerHeader || n > MaxMessage {
		return Frame{}, errors.New("privatejob: bad frame length")
	}
	for _, b := range plain[innerHeader+int(n):] {
		if b != 0 {
			return Frame{}, errors.New("privatejob: bad frame padding")
		}
	}
	return Frame{Seq: seq, Last: last, Msg: append([]byte(nil), plain[innerHeader:innerHeader+int(n)]...)}, nil
}

// KeepOutput reports whether a line of a private job's output may be kept: it is a frame line
// (FramePrefix, then only base64url characters, at most MaxLine long). Everything else the guest
// prints is dropped by the runner before it reaches Nomad's logs, whatever a model server prints
// by itself. spec/lean/Grove/PrivateJob.lean transcribes it (`keepLine`).
func KeepOutput(line string) bool {
	if len(line) <= len(FramePrefix) || len(line) > MaxLine || line[:len(FramePrefix)] != FramePrefix {
		return false
	}
	for i := len(FramePrefix); i < len(line); i++ {
		c := line[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}
