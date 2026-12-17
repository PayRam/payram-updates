// Package fetch downloads a small document over HTTP with a size limit: the
// release policy, the runtime manifest and a release's checksums and script.
package fetch

import (
	"errors"
	"fmt"
	"io"
	"net/http"
)

var (
	// ErrNon200Status: the server answered something other than 200 OK.
	ErrNon200Status = errors.New("non-200 HTTP status")
	// ErrTooBig: the body is larger than the limit.
	ErrTooBig = errors.New("response exceeds the size limit")
)

// Get sends req with client and returns the body of a 200 answer, refusing
// one larger than limit bytes (it reads at most limit+1).
func Get(client *http.Client, req *http.Request, limit int64) ([]byte, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: got %d", ErrNon200Status, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("%w (%d bytes)", ErrTooBig, limit)
	}
	return body, nil
}
