package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestControlCredentialsMigrateAndStayOutOfYAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	t.Setenv("GROVE_CONFIG", path)
	const legacy = "server:\n  token: fixture-a\n  tokenKeychain: device\norchard:\n  token: fixture-b\nnomad:\n  token: fixture-c\nenrollment:\n  issuerToken: fixture-d\nfleet: fleet.yaml\n"
	if err := os.WriteFile(path, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := Load()
	if err != nil || len(cfg.MigratedKeys()) != 4 {
		t.Fatal("missing migration or doctor warning")
	}
	if cfg.Fleet != filepath.Join(dir, "fleet.yaml") || cfg.Server.TokenKeychain != "device" {
		t.Fatal("lost config")
	}
	for i, cred := range cfg.controls() {
		file := controlPath(path, cred.name)
		info, err := os.Lstat(file)
		if err != nil || info.Mode().Perm() != 0600 || info.Size() == 0 || *cred.value != "fixture-"+string(rune('a'+i)) {
			t.Fatalf("bad migration of %s", cred.key)
		}
	}
	stale := cfg
	for _, save := range []func(string, *Config) error{Save, SaveAtomic} {
		data, err := os.ReadFile(path)
		if err != nil || strings.Contains(string(data), "fixture-") {
			t.Fatal("inline credential")
		}
		cfg, err = LoadFrom(path)
		if err != nil || len(cfg.MigratedKeys()) != 0 {
			t.Fatal("migration repeated")
		}
		cfg.Server.Token = "fixture-rotated"
		if err := save(path, cfg); err != nil {
			t.Fatal(err)
		}
	}
	if err := Save(path, stale); err == nil {
		t.Fatal("stale settings overwrote a rotated credential")
	}
	got, err := LoadFrom(path)
	if err != nil || got.Server.Token != "fixture-rotated" || got.Enrollment.IssuerToken != "fixture-d" {
		t.Fatal("rotation did not survive reload")
	}
}
func TestControlCredentialMigrationFailsSafely(t *testing.T) {
	for _, kind := range []string{"link", "linked-directory", "open", "conflict"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml")
			const legacy = "server:\n  token: fixture-a\n"
			if err := os.WriteFile(path, []byte(legacy), 0600); err != nil {
				t.Fatal(err)
			}
			file := controlPath(path, "server")
			if kind == "linked-directory" {
				if err := os.Symlink(t.TempDir(), filepath.Dir(file)); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Mkdir(filepath.Dir(file), 0700); err != nil {
					t.Fatal(err)
				}
				if kind == "link" {
					if err := os.Symlink(path, file); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := os.WriteFile(file, []byte("fixture-b"), 0600); err != nil {
						t.Fatal(err)
					}
					if kind == "open" {
						if err := os.Chmod(file, 0644); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			if _, err := LoadFrom(path); err == nil || strings.Contains(err.Error(), "fixture-") {
				t.Fatal("bad credential accepted or exposed")
			}
			if b, err := os.ReadFile(path); err != nil || string(b) != legacy {
				t.Fatal("lost original config")
			}
		})
	}
}
