// Package ed25519sig checks the detached Ed25519 signatures PayRam publishes:
// a release's SHA256SUMS.sig and the update policy's upgrade-policy.json.sig.
package ed25519sig

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"strings"
)

var (
	// ErrKey: the public key is not standard base64 of a 32-byte Ed25519 key.
	ErrKey = errors.New("the public key is not a base64 Ed25519 public key")
	// ErrFormat: the signature is not base64 of a 64-byte Ed25519 signature.
	ErrFormat = errors.New("the signature is not a base64 Ed25519 signature")
	// ErrMismatch: publicKey did not sign message.
	ErrMismatch = errors.New("the signature does not match")
)

// Verify checks that signature (base64, surrounding space ignored) was made
// over message by publicKey (standard base64 of the 32-byte key).
func Verify(publicKey string, message, signature []byte) error {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(publicKey))
	if err != nil || len(key) != ed25519.PublicKeySize {
		return ErrKey
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(signature)))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return ErrFormat
	}
	if !ed25519.Verify(ed25519.PublicKey(key), message, sig) {
		return ErrMismatch
	}
	return nil
}
