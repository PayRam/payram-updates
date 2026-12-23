package http

import (
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/payram/payram-updater/internal/container"
	"github.com/payram/payram-updater/internal/logger"
)

// A call that changes what PayRam trusts (the fingerprints rebuild) must be
// signed by PayRam core, which holds the install key: the updater's address
// check alone lets anything inside the container, or on this machine's
// loopback, make the call.
//
// The call carries two headers:
//
//	X-Payram-Call-Timestamp  unix seconds, within callWindow of the updater's clock
//	X-Payram-Call-Signature  hex HMAC-SHA256 over
//	                         METHOD "\n" PATH "\n" TIMESTAMP "\n" hex(sha256(body))
//
// keyed with HKDF-SHA256 of the install key (no salt, info callSignatureInfo,
// 32 bytes). The same signature is accepted once inside the window.
const (
	callSignatureHeader = "X-Payram-Call-Signature"
	callTimestampHeader = "X-Payram-Call-Timestamp"
	callSignatureInfo   = "payram/updater-call/v1"
	callWindow          = 60 * time.Second

	// callRefused is the one answer for every refusal, so it says nothing
	// about which check failed or what the key is.
	callRefused = "The call was not accepted."
)

// callReplayGuard remembers the signatures accepted inside the window.
type callReplayGuard struct {
	mu   sync.Mutex
	seen map[string]time.Time // signature -> when it stops being valid
}

// accept records signature and reports false if it was accepted before and is
// still inside its window. Expired entries are dropped on the way.
func (g *callReplayGuard) accept(signature string, now, validUntil time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.seen == nil {
		g.seen = make(map[string]time.Time)
	}
	for sig, until := range g.seen {
		if !until.After(now) {
			delete(g.seen, sig)
		}
	}
	if _, replayed := g.seen[signature]; replayed {
		return false
	}
	g.seen[signature] = validUntil
	return true
}

// callKey derives the key core signs with from the install key.
func callKey(installKey string) ([]byte, error) {
	return hkdf.Key(sha256.New, []byte(installKey), nil, callSignatureInfo, sha256.Size)
}

// callMessage is what the signature covers.
func callMessage(method, path string, timestamp int64, body []byte) string {
	sum := sha256.Sum256(body)
	return fmt.Sprintf("%s\n%s\n%d\n%s", method, path, timestamp, hex.EncodeToString(sum[:]))
}

// currentTime is the updater's clock, replaceable in tests.
func (s *Server) currentTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// readInstallKey reads the install key from the running PayRam container.
func (s *Server) readInstallKey(ctx context.Context) (string, error) {
	if s.installKey != nil {
		return s.installKey(ctx)
	}
	name, err := s.discoverContainerName(ctx)
	if err != nil {
		return "", err
	}
	inspector := container.NewInspector(s.config.DockerBin, logger.StdLogger())
	state, err := inspector.ExtractRuntimeState(ctx, name)
	if err != nil {
		return "", err
	}
	return inspector.ReadInstallKey(ctx, state)
}

// verifySignedCall checks r carries a valid, fresh, unused signature over its
// method, path and body (read here, at most maxRequestBody bytes). The cheap
// checks come first, so an unsigned call costs no docker exec. The error says
// why, for the updater's log; the caller answers callRefused whatever it is.
// The key is never in an error.
func (s *Server) verifySignedCall(w http.ResponseWriter, r *http.Request) error {
	_, err := s.readSignedCall(w, r)
	return err
}

// readTrustedCall returns the body of a call made by root's payram-updater
// command (the CLI token) or signed by PayRam core; an error for any other.
func (s *Server) readTrustedCall(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if s.isRootCLIRequest(r) {
		return io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBody))
	}
	return s.readSignedCall(w, r)
}

// readSignedCall is verifySignedCall that returns the body it checked.
func (s *Server) readSignedCall(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	signature, err := hex.DecodeString(r.Header.Get(callSignatureHeader))
	if err != nil || len(signature) != sha256.Size {
		return nil, errors.New("no valid signature header")
	}
	timestamp, err := strconv.ParseInt(r.Header.Get(callTimestampHeader), 10, 64)
	if err != nil {
		return nil, errors.New("no valid timestamp header")
	}
	now := s.currentTime()
	signedAt := time.Unix(timestamp, 0)
	if age := now.Sub(signedAt); age > callWindow || age < -callWindow {
		return nil, fmt.Errorf("the timestamp is %s from the updater's clock, outside the %s window", age.Round(time.Second), callWindow)
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBody))
	if err != nil {
		return nil, errors.New("the body could not be read")
	}
	installKey, err := s.readInstallKey(r.Context())
	if err != nil || installKey == "" {
		return nil, errors.New("the install key could not be read from the PayRam container")
	}
	key, err := callKey(installKey)
	if err != nil {
		return nil, errors.New("the call key could not be derived")
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(callMessage(r.Method, r.URL.Path, timestamp, body)))
	if !hmac.Equal(mac.Sum(nil), signature) {
		return nil, errors.New("the signature does not match")
	}
	// Only a valid signature is remembered, so a forged call cannot use up
	// the real one.
	if !s.callsSeen.accept(hex.EncodeToString(signature), now, signedAt.Add(callWindow)) {
		return nil, errors.New("the signature was already used")
	}
	return body, nil
}
