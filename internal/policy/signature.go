package policy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/payram/payram-updater/internal/ed25519sig"
)

// SigningPublicKey is the Ed25519 public key (32 bytes, standard base64) that
// signs the update policy. It is a different key from the one that signs
// updater releases (selfupdate.ReleasePublicKey): this one only chooses among
// published PayRam versions, that one ships a program that runs as root.
//
// Empty: this build trusts no policy, so it never installs an update by
// itself; the dashboard's Update button does not need a signature. A variable
// only so that a test build can set it (-ldflags -X).
var SigningPublicKey = "lOQawsDUmSdIj9SGe6LLYR6OMMyufd120lqfVQYHCYs="

// signedHeader starts the message the policy key signs, so a signature made
// for anything else can never pass as a policy's.
const signedHeader = "payram-update-policy v1\n"

// signatureSuffix is what the signature's address adds to the policy's.
const signatureSuffix = ".sig"

// ErrUntrusted: the policy was read, but nothing proves PayRam wrote it.
var ErrUntrusted = errors.New("the update policy is not signed by PayRam")

// SignedMessage is what the policy key signs: the header, then the file byte
// for byte. payram-scripts' sign-update-policy.sh builds the same.
func SignedMessage(body []byte) []byte {
	return append([]byte(signedHeader), body...)
}

// FetchSigned is Fetch for an update nobody asked for: the policy must carry
// a valid signature by publicKey and a sequence. The policy returned is
// parsed from the very bytes that were checked. ErrUntrusted when it was read
// but cannot be trusted; any other error means it could not be read.
func (c *Client) FetchSigned(ctx context.Context, url, publicKey string) (*Policy, error) {
	if strings.TrimSpace(publicKey) == "" {
		return nil, fmt.Errorf("%w (this updater has no policy key built in)", ErrUntrusted)
	}
	body, err := c.fetchBody(ctx, url)
	if err != nil {
		return nil, err
	}
	signature, err := c.fetchBody(ctx, url+signatureSuffix)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || isNotFound(err) {
			return nil, fmt.Errorf("%w (it has no signature)", ErrUntrusted)
		}
		return nil, fmt.Errorf("could not read the policy's signature: %w", err)
	}
	if err := ed25519sig.Verify(publicKey, SignedMessage(body), signature); err != nil {
		return nil, fmt.Errorf("%w (%v)", ErrUntrusted, err)
	}
	parsed, err := parse(body)
	if err != nil {
		return nil, err
	}
	if parsed.Sequence <= 0 {
		return nil, fmt.Errorf("%w (it has no sequence number)", ErrUntrusted)
	}
	return parsed, nil
}

func isNotFound(err error) bool {
	return errors.Is(err, ErrNon200Status) && strings.Contains(err.Error(), "got 404")
}
