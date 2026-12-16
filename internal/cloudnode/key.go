package cloudnode

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/gm2211/grove/internal/secfile"
)

// KeyFileName is the control plane's SSH key for cloud nodes, under the credentials directory.
const KeyFileName = "cloud-ssh-key"

// LoadOrCreateKey reads the control plane's cloud-node SSH key at path, making an ed25519 key
// there (0600, in a 0700 directory) when there is none. It is a key, never a password: a cloud
// node accepts only it, for the grove account, with what `grove cloud-node setup` allows.
func LoadOrCreateKey(path string) (ssh.Signer, error) {
	pemText, err := secfile.ReadCredential(path)
	if errors.Is(err, os.ErrNotExist) {
		_, priv, gerr := ed25519.GenerateKey(rand.Reader)
		if gerr != nil {
			return nil, gerr
		}
		block, merr := ssh.MarshalPrivateKey(priv, "grove control plane: cloud nodes")
		if merr != nil {
			return nil, merr
		}
		pemText = string(pem.EncodeToMemory(block))
		if err := secfile.WriteCredential(path, pemText); err != nil {
			return nil, fmt.Errorf("save the cloud-node SSH key: %w", err)
		}
	} else if err != nil {
		return nil, fmt.Errorf("read the cloud-node SSH key: %w", err)
	}
	signer, err := ssh.ParsePrivateKey([]byte(pemText))
	if err != nil {
		return nil, fmt.Errorf("parse the cloud-node SSH key %s: %w", path, err)
	}
	return signer, nil
}

// AuthorizedKeyLine is the public half of signer as one authorized_keys line, without options.
func AuthorizedKeyLine(signer ssh.Signer) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))) + " grove-control-plane"
}
