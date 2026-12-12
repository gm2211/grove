package config

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/gm2211/grove/internal/secfile"
	"gopkg.in/yaml.v3"
)

// LoadFrom must never pick up another installation's credentials.
func controlPath(path, name string) string {
	// Alternate config files in the same directory are independent clients.
	if base := filepath.Base(path); base != "config.yaml" {
		name = base + "." + name
	}
	return filepath.Join(filepath.Dir(path), "credentials", name)
}

func resolveControl(path, name string) (string, error) {
	value, err := secfile.ReadCredential(controlPath(path, name))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(value) == "" || strings.ContainsAny(value, "\r\n") {
		return "", fmt.Errorf("invalid %s credential", name)
	}
	return value, nil
}

// File resolvers take the config path, including when GROVE_CONFIG is overridden.
// Enrolled clients still use ResolveServerToken for Keychain precedence.
func ResolveServerFile(path string) (string, error)   { return resolveControl(path, "server") }
func ResolveOrchardToken(path string) (string, error) { return resolveControl(path, "orchard") }
func ResolveNomadToken(path string) (string, error)   { return resolveControl(path, "nomad") }
func ResolveIssuerToken(path string) (string, error)  { return resolveControl(path, "issuer") }

type controlCredential struct {
	key, name string
	value     *string
	resolve   func(string) (string, error)
}

func (c *Config) controls() []controlCredential {
	return []controlCredential{
		{"server.token", "server", &c.Server.Token, ResolveServerFile},
		{"orchard.token", "orchard", &c.Orchard.Token, ResolveOrchardToken},
		{"nomad.token", "nomad", &c.Nomad.Token, ResolveNomadToken},
		{"enrollment.issuerToken", "issuer", &c.Enrollment.IssuerToken, ResolveIssuerToken},
	}
}

// MigratedKeys reports only the names found in YAML by this load.
func (c *Config) MigratedKeys() []string { return append([]string(nil), c.migrated...) }

// Keep the existing typed fields hydrated for all clients and for SIGHUP.
// An interrupted migration can be retried. Never silently overwrite a newer file.
func (c *Config) loadCredentials(path string, data []byte) error {
	c.original = make(map[string][32]byte)
	for _, cred := range c.controls() {
		saved, err := cred.resolve(path)
		if err != nil {
			return fmt.Errorf("resolve %s: %w", cred.key, err)
		}
		c.original[controlPath(path, cred.name)] = sha256.Sum256([]byte(saved))
		if *cred.value == "" {
			*cred.value = saved
			continue
		}
		if saved != "" && saved != *cred.value {
			return fmt.Errorf("%s in config.yaml conflicts with its credential file", cred.key)
		}
		c.migrated = append(c.migrated, cred.key)
	}
	if len(c.migrated) > 0 {
		// Drop only the legacy keys, preserving relative paths and settings
		// from newer Grove versions this binary doesn't recognize.
		var doc map[string]any
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return errors.New("cannot migrate config.yaml")
		}
		for _, cred := range c.controls() {
			section, key, _ := strings.Cut(cred.key, ".")
			if m, ok := doc[section].(map[string]any); ok {
				delete(m, key)
			}
		}
		scrubbed, err := yaml.Marshal(doc)
		if err != nil {
			return errors.New("cannot rewrite config.yaml")
		}
		copy := *c
		if err := copy.saveCredentials(path); err != nil {
			return fmt.Errorf("move control-plane credentials out of config.yaml: %w", err)
		}
		if err := writeConfig(path, scrubbed); err != nil {
			return err
		}
	}
	c.rememberCredentials(path)
	return nil
}

func (c *Config) rememberCredentials(path string) {
	c.original = make(map[string][32]byte)
	for _, cred := range c.controls() {
		c.original[controlPath(path, cred.name)] = sha256.Sum256([]byte(*cred.value))
	}
}

// Called on a copy only. The caller keeps its in-memory values.
func (c *Config) saveCredentials(path string) error {
	for _, cred := range c.controls() {
		value := *cred.value
		*cred.value = ""
		saved, err := cred.resolve(path)
		if err != nil {
			return err
		}
		// A long-lived client saving another setting must never undo a rotation.
		if previous, ok := c.original[controlPath(path, cred.name)]; ok && previous != sha256.Sum256([]byte(saved)) && saved != value {
			return fmt.Errorf("%s changed since load; reload before saving", cred.key)
		}
		if saved == value {
			continue
		}
		file := controlPath(path, cred.name)
		if value == "" {
			if err := os.Remove(file); err != nil {
				return err
			}
			continue
		}
		if strings.TrimSpace(value) == "" || strings.ContainsAny(value, "\r\n") {
			return fmt.Errorf("invalid %s credential", cred.key)
		}
		if err := secfile.WriteCredential(file, value); err != nil {
			return fmt.Errorf("write %s: %w", cred.key, err)
		}
	}
	return nil
}
