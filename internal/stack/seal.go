package stack

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/crypto/nacl/box"

	"github.com/fleetbase/gantry/internal/sys"
)

// The browser seals secrets to this server's X25519 key with a libsodium sealed box. The hosted
// app relays the blob and can't read it.

func (s *Stack) sealKeyPath() string { return filepath.Join(s.secretsDir(), "seal.key") }

// SealPublicKey returns the server's public key in base64, creating the pair if needed.
func (s *Stack) SealPublicKey() (string, error) {
	pub, _, err := s.sealKeys()
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(pub[:]), nil
}

func (s *Stack) sealKeys() (*[32]byte, *[32]byte, error) {
	b, err := os.ReadFile(s.sealKeyPath())
	if err == nil && len(b) == 64 {
		var pub, priv [32]byte
		copy(pub[:], b[:32])
		copy(priv[:], b[32:])
		return &pub, &priv, nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	if err := os.MkdirAll(s.secretsDir(), 0o700); err != nil {
		return nil, nil, err
	}
	pub, priv, err := box.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	if err := sys.WriteFile(s.sealKeyPath(), append(pub[:], priv[:]...), 0o600); err != nil {
		return nil, nil, err
	}
	return pub, priv, nil
}

// Unseal opens a blob and saves its values in provided.env. A blob is a sealed JSON object of
// names to values, and only names the engine accepts are allowed.
func (s *Stack) Unseal(blob string) error {
	raw, err := base64.StdEncoding.DecodeString(blob)
	if err != nil {
		return fmt.Errorf("sealed secrets aren't valid base64: %w", err)
	}
	pub, priv, err := s.sealKeys()
	if err != nil {
		return err
	}
	plain, ok := box.OpenAnonymous(nil, raw, pub, priv)
	if !ok {
		return errors.New("sealed secrets weren't sealed to this server's key")
	}
	var vals Secrets
	if err := json.Unmarshal(plain, &vals); err != nil {
		return errors.New("sealed secrets aren't a JSON object of strings")
	}
	return s.SetProvided(vals)
}

// Seal is what the browser does, for tests and for scripting an install.
func Seal(publicKeyB64 string, vals Secrets) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(publicKeyB64)
	if err != nil || len(raw) != 32 {
		return "", errors.New("not a server public key")
	}
	var pub [32]byte
	copy(pub[:], raw)
	plain, err := json.Marshal(vals)
	if err != nil {
		return "", err
	}
	out, err := box.SealAnonymous(nil, plain, &pub, rand.Reader)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(out), nil
}

// NewToken makes a random token for a setup link.
func NewToken() (string, error) { return randHex(32) }

// OpenSealed reads a blob without saving it, for testing settings that aren't saved yet. The same
// names are allowed as for SetProvided.
func (s *Stack) OpenSealed(blob string) (Secrets, error) {
	raw, err := base64.StdEncoding.DecodeString(blob)
	if err != nil {
		return nil, fmt.Errorf("sealed secrets aren't valid base64: %w", err)
	}
	pub, priv, err := s.sealKeys()
	if err != nil {
		return nil, err
	}
	plain, ok := box.OpenAnonymous(nil, raw, pub, priv)
	if !ok {
		return nil, errors.New("sealed secrets weren't sealed to this server's key")
	}
	var vals Secrets
	if err := json.Unmarshal(plain, &vals); err != nil {
		return nil, errors.New("sealed secrets aren't a JSON object of strings")
	}
	for k := range vals {
		if !providedNames[k] {
			return nil, fmt.Errorf("%q isn't a setting the engine accepts", k)
		}
	}
	return vals, nil
}
