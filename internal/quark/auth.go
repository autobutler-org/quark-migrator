// Package quark provides an HTTP client for Quark's public API with Argon2id+HKDF
// key derivation, 0600 token storage, and first-use TLS certificate pinning.
package quark

import (
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/crypto/argon2"
)

const (
	authSaltSize = 16
	authKeySize  = 32
	credsFile    = "credentials.json"
)

// Credentials holds the persisted session token and pinned certificate fingerprint.
// Passwords and derived auth keys are never stored.
type Credentials struct {
	Host       string `json:"host"`
	Username   string `json:"username,omitempty"`
	Token      string `json:"token"`
	CertSHA256 string `json:"cert_sha256,omitempty"`
}

// DeriveAuthKey derives Quark's base64 auth key from password and base64-encoded 16-byte salt.
// Parameters match Quark's pkg/util/authutil.DeriveKey:
//
//	master = Argon2id(password, salt, t=3, m=64 MiB, p=1), 32 bytes
//	key    = HKDF-SHA256(master, no salt, info "auth"), 32 bytes
func DeriveAuthKey(password, saltB64 string) (string, error) {
	salt, err := base64.StdEncoding.DecodeString(saltB64)
	if err != nil || len(salt) != authSaltSize {
		return "", fmt.Errorf("salt %q is not the base64 of %d bytes", saltB64, authSaltSize)
	}
	master := argon2.IDKey([]byte(password), salt, 3, 64*1024, 1, authKeySize)
	key, err := hkdf.Key(sha256.New, master, nil, "auth", authKeySize)
	if err != nil {
		return "", fmt.Errorf("derive auth key: %w", err)
	}
	return base64.StdEncoding.EncodeToString(key), nil
}

// SaveCredentials writes creds to <configDir>/credentials.json with 0600 permissions.
func SaveCredentials(configDir string, creds Credentials) error {
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	data, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal credentials: %w", err)
	}
	data = append(data, '\n')
	dst := filepath.Join(configDir, credsFile)
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write credentials temp file: %w", err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("chmod credentials temp file: %w", err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename credentials file: %w", err)
	}
	return nil
}

// LoadCredentials reads <configDir>/credentials.json.
func LoadCredentials(configDir string) (Credentials, error) {
	p := filepath.Join(configDir, credsFile)
	data, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Credentials{}, fmt.Errorf("not logged in (%s missing); run 'quark-migrator login' first: %w", p, err)
		}
		return Credentials{}, fmt.Errorf("read credentials: %w", err)
	}
	var creds Credentials
	if err := json.Unmarshal(data, &creds); err != nil {
		return Credentials{}, fmt.Errorf("parse credentials %s: %w", p, err)
	}
	return creds, nil
}
