package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The key that signs a channel's board records. It lives next to the data
// (signing.key, 0600) and never leaves the host: with a leaked channel key
// anyone could write a config, but only this key makes one the app accepts.
const signingKeyFile = "signing.key"

// SigningKey loads the server's signing key, making it on the first call.
func (s Store) SigningKey() (ed25519.PrivateKey, error) {
	path := filepath.Join(s.Root, signingKeyFile)
	b, err := os.ReadFile(path)
	if err == nil {
		seed, derr := hex.DecodeString(strings.TrimSpace(string(b)))
		if derr != nil || len(seed) != ed25519.SeedSize {
			return nil, fmt.Errorf("%s: not an ed25519 seed", path)
		}
		return ed25519.NewKeyFromSeed(seed), nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.Root, 0o700); err != nil {
		return nil, err
	}
	// An existing file must not be replaced: a second call that raced the
	// first would give the channels two signing keys.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return s.SigningKey()
		}
		return nil, err
	}
	_, werr := f.WriteString(hex.EncodeToString(seed) + "\n")
	cerr := f.Close()
	if werr != nil {
		return nil, werr
	}
	if cerr != nil {
		return nil, cerr
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// SigningPublicKey is what the app and an invite carry.
func (s Store) SigningPublicKey() (ed25519.PublicKey, error) {
	priv, err := s.SigningKey()
	if err != nil {
		return nil, err
	}
	return priv.Public().(ed25519.PublicKey), nil
}
