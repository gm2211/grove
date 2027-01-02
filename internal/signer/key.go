package signer

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	_ "embed"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"regexp"
)

// SealSource is the Swift source of the sealing tool: it encrypts what it reads to a key inside
// this Mac's Secure Enclave, and decrypts it again. Apple offers that key only through CryptoKit,
// so it can't be Go; setup compiles it with the Mac's own Xcode and installs it root-owned.
//
//go:embed seal.swift
var SealSource []byte

// Key is an App Store Connect team key.
type Key struct {
	KeyID    string `json:"keyId"`
	IssuerID string `json:"issuerId"`
	P8       string `json:"p8"` // the .p8 file's text
}

var (
	keyIDRe  = regexp.MustCompile(`^[A-Z0-9]{8,14}$`)
	issuerRe = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
)

func (k Key) private() (*ecdsa.PrivateKey, error) {
	if !keyIDRe.MatchString(k.KeyID) {
		return nil, errors.New("signer: the Key ID is not valid")
	}
	if !issuerRe.MatchString(k.IssuerID) {
		return nil, errors.New("signer: the Issuer ID is not valid")
	}
	block, _ := pem.Decode([]byte(k.P8))
	if block == nil {
		return nil, errors.New("signer: the key is not a .p8 file")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("signer: the key is not a .p8 file")
	}
	ec, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || ec.Curve != elliptic.P256() {
		return nil, errors.New("signer: the key is not an App Store Connect key")
	}
	return ec, nil
}

// Vault keeps the key sealed in a file only this Mac's Secure Enclave can open.
type Vault struct {
	Tool string // the compiled SealSource
	File string
	Run  Runner
}

// ErrNoKey means no key has been stored yet.
var ErrNoKey = errors.New("signer: no App Store Connect key is stored (sudo grove signer set-key)")

// Open unseals the key.
func (v Vault) Open(ctx context.Context) (Key, error) {
	sealed, err := os.ReadFile(v.File)
	if errors.Is(err, os.ErrNotExist) {
		return Key{}, ErrNoKey
	}
	if err != nil {
		return Key{}, err
	}
	out, err := v.Run.Run(ctx, Command{Name: v.Tool, Args: []string{"open"}, Stdin: sealed})
	if err != nil {
		return Key{}, fmt.Errorf("signer: open the sealed key: %w", err)
	}
	var k Key
	if err := json.Unmarshal([]byte(out), &k); err != nil {
		return Key{}, errors.New("signer: the sealed key holds something else") // never the text
	}
	_, err = k.private()
	return k, err
}

// Seal encrypts k and returns what to write to File.
func (v Vault) Seal(ctx context.Context, k Key) ([]byte, error) {
	if _, err := k.private(); err != nil {
		return nil, err
	}
	b, err := json.Marshal(k)
	if err != nil {
		return nil, err
	}
	out, err := v.Run.Run(ctx, Command{Name: v.Tool, Args: []string{"seal"}, Stdin: b})
	if err != nil {
		return nil, fmt.Errorf("signer: seal the key: %w", err)
	}
	return []byte(out), nil
}
