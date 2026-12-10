// Package secrets seals small secrets, such as platform tokens, for storage.
package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// MinKeyLen is the minimum key material accepted.
const MinKeyLen = 32

// Version identifies the key and algorithm that sealed a value, so a later
// rotation can tell which key to use.
const Version = 1

// Sealer encrypts and authenticates secrets with AES-256-GCM.
type Sealer struct {
	aead cipher.AEAD
}

// NewSealer derives an AES-256 key from at least MinKeyLen bytes of key
// material.
func NewSealer(key []byte) (*Sealer, error) {
	if len(key) < MinKeyLen {
		return nil, fmt.Errorf("key must be at least %d bytes", MinKeyLen)
	}
	derived := sha256.Sum256(key)
	block, err := aes.NewCipher(derived[:])
	if err != nil {
		return nil, fmt.Errorf("creating cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("creating GCM: %w", err)
	}
	return &Sealer{aead: aead}, nil
}

// Seal encrypts plaintext with a fresh random nonce. aad is authenticated but
// not stored: Open only succeeds with the same value, which binds a sealed
// secret to the record it belongs to.
func (s *Sealer) Seal(plaintext, aad []byte) (sealed, nonce []byte, err error) {
	nonce = make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, fmt.Errorf("generating nonce: %w", err)
	}
	return s.aead.Seal(nil, nonce, plaintext, aad), nonce, nil
}

// ErrCannotOpen means the value was sealed with another key or for another
// record, or was altered.
var ErrCannotOpen = errors.New("the stored secret cannot be decrypted")

// Open decrypts a value produced by Seal.
func (s *Sealer) Open(sealed, nonce, aad []byte) ([]byte, error) {
	if len(nonce) != s.aead.NonceSize() {
		return nil, ErrCannotOpen
	}
	plaintext, err := s.aead.Open(nil, nonce, sealed, aad)
	if err != nil {
		return nil, ErrCannotOpen
	}
	return plaintext, nil
}

// ParseKey decodes key material given as base64 (standard or URL-safe, padded
// or not) or hex, as produced by `openssl rand -base64 32` or `openssl rand
// -hex 32`. Anything else, or less than MinKeyLen bytes, is refused so a typo
// cannot silently weaken the key.
func ParseKey(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("the key is empty")
	}
	var key []byte
	if b, err := hex.DecodeString(s); err == nil {
		key = b
	} else {
		for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
			if b, err := enc.DecodeString(s); err == nil {
				key = b
				break
			}
		}
	}
	if key == nil {
		return nil, errors.New("the key must be base64 or hex")
	}
	if len(key) < MinKeyLen {
		return nil, fmt.Errorf("the key must decode to at least %d bytes, got %d", MinKeyLen, len(key))
	}
	return key, nil
}
