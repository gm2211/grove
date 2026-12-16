package cloudnode

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// errGotHostKey ends a handshake once the server has shown its host key: nothing is authenticated
// and nothing is sent.
var errGotHostKey = errors.New("got the host key")

// hostKeyTypes are the host key types FetchHostKey asks for, in this order (what `grove cloud-node
// setup` prints).
var hostKeyTypes = []string{ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521}

// FetchHostKey connects to addr and returns its host key whose SHA-256 fingerprint is want
// ("SHA256:…", as ssh-keygen -l prints it). The operator copies that fingerprint from the node's
// own console (`grove cloud-node setup` prints it), so a machine in the middle can't hand grove its
// own key. With want empty it returns the node's ed25519 key (or the first type it has) for the
// operator to confirm.
func FetchHostKey(ctx context.Context, addr, want string, dial func(ctx context.Context, network, addr string) (net.Conn, error)) (ssh.PublicKey, error) {
	if dial == nil {
		dial = (&net.Dialer{Timeout: 15 * time.Second}).DialContext
	}
	want = strings.TrimSpace(want)
	if want != "" && !strings.HasPrefix(want, "SHA256:") {
		return nil, fmt.Errorf("host key fingerprint %q: want SHA256:… as `ssh-keygen -lf` prints it", want)
	}
	var seen []string
	for _, typ := range hostKeyTypes {
		key, err := hostKeyOfType(ctx, addr, typ, dial)
		if err != nil {
			continue
		}
		fp := ssh.FingerprintSHA256(key)
		if want == "" || fp == want {
			return key, nil
		}
		seen = append(seen, typ+" "+fp)
	}
	if len(seen) == 0 {
		return nil, fmt.Errorf("no SSH host key from %s", addr)
	}
	return nil, fmt.Errorf("%s's host keys (%s) don't match %s: refusing it (check the address, or the fingerprint `grove cloud-node setup` printed on the node)", addr, strings.Join(seen, ", "), want)
}

func hostKeyOfType(ctx context.Context, addr, typ string, dial func(ctx context.Context, network, addr string) (net.Conn, error)) (ssh.PublicKey, error) {
	conn, err := dial(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	var got ssh.PublicKey
	cfg := &ssh.ClientConfig{
		User:              User,
		HostKeyAlgorithms: []string{typ},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			got = key
			return errGotHostKey
		},
	}
	_, _, _, err = ssh.NewClientConn(conn, addr, cfg)
	if got != nil {
		return got, nil
	}
	if err == nil {
		err = errors.New("no host key")
	}
	return nil, err
}

// AuthorizedHostKey is key in the form Node.HostKey keeps.
func AuthorizedHostKey(key ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}
