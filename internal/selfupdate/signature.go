package selfupdate

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/payram/payram-updater/internal/ed25519sig"
)

// releaseTag is the only tag shape a self-update installs: vMAJOR.MINOR.PATCH.
var releaseTag = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

// signedHeader starts the message the release key signs. It names the tag,
// so a validly signed release cannot be published again under another tag.
const signedHeader = "payram-updater release "

var (
	// ErrNoSigningKey: this build has no release key, so it trusts no release.
	ErrNoSigningKey = errors.New("this updater has no release signing key built in, so it cannot check a release")
	// ErrBadSignature: SHA256SUMS.sig is missing, unreadable or not made by the key.
	ErrBadSignature = errors.New("the release's SHA256SUMS is not signed by PayRam's release key")
	// ErrBadTag: the release tag is not vMAJOR.MINOR.PATCH.
	ErrBadTag = errors.New("the release tag is not of the form vMAJOR.MINOR.PATCH")
)

// ValidTag reports whether tag is a release tag a self-update may install.
func ValidTag(tag string) bool {
	return releaseTag.MatchString(tag)
}

// SignedMessage is what the release key signs for tag: one line naming the
// tag, then SHA256SUMS byte for byte. `make sign-release` builds the same.
func SignedMessage(tag string, sums []byte) []byte {
	return append([]byte(signedHeader+tag+"\n"), sums...)
}

// VerifySums checks that signature (SHA256SUMS.sig: the base64 of a 64-byte
// Ed25519 signature) was made over SignedMessage(tag, sums) by publicKey
// (standard base64 of the 32-byte Ed25519 key). Nothing from a release is
// trusted until this returns nil.
func VerifySums(tag string, sums, signature []byte, publicKey string) error {
	if !ValidTag(tag) {
		return fmt.Errorf("%w: %q", ErrBadTag, tag)
	}
	if strings.TrimSpace(publicKey) == "" {
		return ErrNoSigningKey
	}
	switch err := ed25519sig.Verify(publicKey, SignedMessage(tag, sums), signature); {
	case err == nil:
		return nil
	case errors.Is(err, ed25519sig.ErrKey):
		return fmt.Errorf("%w: the built-in key is not a base64 Ed25519 public key", ErrNoSigningKey)
	case errors.Is(err, ed25519sig.ErrFormat):
		return fmt.Errorf("%w (SHA256SUMS.sig is not a base64 Ed25519 signature)", ErrBadSignature)
	default:
		return fmt.Errorf("%w for %s", ErrBadSignature, tag)
	}
}

// ParseSums reads a sha256sum-style file ("<64 hex>  <name>" per line; a
// leading "*" on the name marks binary mode) into name -> lowercase hex.
func ParseSums(sums []byte) (map[string]string, error) {
	out := map[string]string{}
	scanner := bufio.NewScanner(bytes.NewReader(sums))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 || len(fields[0]) != 64 {
			return nil, fmt.Errorf("SHA256SUMS has a line it cannot read: %q", line)
		}
		name := strings.TrimPrefix(fields[1], "*")
		if _, dup := out[name]; dup {
			return nil, fmt.Errorf("SHA256SUMS lists %s twice", name)
		}
		out[name] = strings.ToLower(fields[0])
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
