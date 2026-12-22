package policy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	goversion "github.com/hashicorp/go-version"

	"github.com/payram/payram-updater/internal/fetch"
)

const maxResponseSize = 1 * 1024 * 1024 // 1MB

var (
	ErrNon200Status   = fetch.ErrNon200Status
	ErrResponseTooBig = fetch.ErrTooBig
	ErrInvalidJSON    = errors.New("invalid JSON response")
)

// Breakpoint represents a version that requires an automatic stepping-stone
// upgrade: the dashboard will stop at the highest release below this version,
// then on the next run advance through it automatically. No SSH needed.
type Breakpoint struct {
	Version string `json:"version"`
	Reason  string `json:"reason"`
	Docs    string `json:"docs"`
}

// StopPoint represents a version that requires a manual SSH upgrade.
// The dashboard will stop at the highest release below this version and
// return MANUAL_UPGRADE_REQUIRED — the operator must SSH and upgrade
// through this version before the dashboard can continue.
//
// MinUpdater names the first payram-updater release that knows how to take
// PayRam through this version. An updater at or above it passes the stop
// point as if it were not there; every older updater, which does not know
// the field, stops at it as it always did. That is how a release that needs
// a newer updater is kept from the ones that cannot handle it: a top-level
// "minimum updater" field would simply be ignored by them.
type StopPoint struct {
	Version    string `json:"version"`
	Reason     string `json:"reason"`
	Docs       string `json:"docs"`
	MinUpdater string `json:"min_updater,omitempty"`
}

// PassedBy reports whether an updater at updaterVersion passes this stop
// point: it names a minimum updater, and this one is at or above it. "dev"
// (a local build) passes; a version that is empty or cannot be read does not.
func (sp StopPoint) PassedBy(updaterVersion string) bool {
	minimum := strings.TrimPrefix(strings.TrimSpace(sp.MinUpdater), "v")
	if minimum == "" {
		return false
	}
	have := strings.TrimPrefix(strings.TrimSpace(updaterVersion), "v")
	if have == "dev" {
		return true
	}
	haveVer, err := goversion.NewVersion(have)
	if err != nil {
		return false
	}
	minVer, err := goversion.NewVersion(minimum)
	if err != nil {
		return false
	}
	return haveVer.GreaterThanOrEqual(minVer)
}

// Policy represents the update policy fetched from GitHub.
type Policy struct {
	Latest                string            `json:"latest"`
	UpdaterAPIInitVersion string            `json:"updater_api_init_version"`
	Releases              []string          `json:"releases"`
	Breakpoints           []Breakpoint      `json:"breakpoints"`
	StopPoints            []StopPoint       `json:"stop_points"`
	ArchSupport           map[string]string `json:"arch_support,omitempty"` // e.g. {"arm64": "1.9.1"}
	// UpdaterLatest is the newest payram-updater release (a tag, "v0.4.0"):
	// what GET /updater/status calls latest and a self-update installs.
	// Updaters before it ignore the field.
	UpdaterLatest string `json:"updater_latest,omitempty"`
	// Sequence rises with every change of the file, so an old signed copy
	// cannot be served again (see FetchSigned). 0 when missing or unreadable.
	Sequence Sequence `json:"sequence,omitempty"`
	// ReleaseInfo says, per version, whether an update may install by itself
	// and what is in it (see ReleaseInfo). Updaters before it ignore it.
	ReleaseInfo ReleaseInfoMap `json:"release_info,omitempty"`
}

// Client is an HTTP client for fetching policy data.
type Client struct {
	httpClient *http.Client
	timeout    time.Duration
}

// NewClient creates a new policy client with the specified timeout.
func NewClient(timeout time.Duration) *Client {
	return &Client{
		httpClient: &http.Client{
			Timeout: timeout,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("too many redirects")
				}
				return checkFetchURL(req.URL)
			},
		},
		timeout: timeout,
	}
}

// checkFetchURL allows https, and plain http only to this machine (local test
// servers). The policy decides which image and version every merchant's next
// update runs, so it must not be readable or replaceable on the way.
func checkFetchURL(u *url.URL) error {
	if u.Scheme == "https" {
		return nil
	}
	if u.Scheme == "http" {
		switch u.Hostname() {
		case "127.0.0.1", "localhost", "::1":
			return nil
		}
	}
	return fmt.Errorf("refusing to fetch the policy from %s: only https:// addresses are allowed", u.Redacted())
}

// Fetch retrieves and parses the policy from the given URL or local file path.
// Local file support is provided for development and testing.
// If the URL starts with "http://" or "https://", it is fetched via HTTP.
// Otherwise, it is treated as a local file path.
func (c *Client) Fetch(ctx context.Context, url string) (*Policy, error) {
	body, err := c.fetchBody(ctx, url)
	if err != nil {
		return nil, err
	}
	return parse(body)
}

// fetchBody reads the file at url (http(s) address or local path).
func (c *Client) fetchBody(ctx context.Context, url string) ([]byte, error) {
	if strings.HasPrefix(url, "http://") || strings.HasPrefix(url, "https://") {
		return c.fetchHTTP(ctx, url)
	}
	return c.fetchLocal(url)
}

func parse(body []byte) (*Policy, error) {
	var policy Policy
	if err := json.Unmarshal(body, &policy); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidJSON, err)
	}

	return &policy, nil
}

// fetchHTTP retrieves policy data from an HTTP(S) URL.
func (c *Client) fetchHTTP(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	if err := checkFetchURL(req.URL); err != nil {
		return nil, err
	}

	body, err := fetch.Get(c.httpClient, req, maxResponseSize)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch policy: %w", err)
	}
	return body, nil
}

// fetchLocal retrieves policy data from a local file path.
func (c *Client) fetchLocal(path string) ([]byte, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read local policy file: %w", err)
	}

	if len(body) > maxResponseSize {
		return nil, ErrResponseTooBig
	}

	return body, nil
}
