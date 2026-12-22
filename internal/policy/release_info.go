package policy

import (
	"encoding/json"
	"net/url"
	"sort"
	"strings"
	"time"

	goversion "github.com/hashicorp/go-version"
)

const (
	// autoUpdateAllowed is the only value of auto_update that lets a release
	// install by itself. Missing, "manual" or anything else does not.
	autoUpdateAllowed = "allowed"

	defaultWaitHours = 24
	// minWaitHours keeps time to pull a bad release back.
	minWaitHours = 1
	maxWaitHours = 30 * 24

	maxTextLength = 1000
)

// Sequence is a number that reads as 0 when the file holds anything else:
// a mistake in it stops automatic updates, never the dashboard's button.
type Sequence int64

func (s *Sequence) UnmarshalJSON(data []byte) error {
	var n int64
	if json.Unmarshal(data, &n) != nil || n < 0 {
		n = 0
	}
	*s = Sequence(n)
	return nil
}

// ReleaseInfo is what the policy says about one release.
type ReleaseInfo struct {
	PublishedAt time.Time
	// AutoUpdate: the release may install by itself.
	AutoUpdate bool
	// ManualReason tells the merchant why it may not.
	ManualReason string
	// Wait is how long after a server first sees the release it may install.
	Wait time.Duration
	// Summary is a sentence or two for the merchant, plain text.
	Summary string
	// NotesURL is the full release notes, on a PayRam address ("" otherwise).
	NotesURL string
}

// ReleaseInfoMap holds ReleaseInfo by version. Reading it never fails: an
// entry that cannot be read is left out, and a release without an entry is
// not installed by itself.
type ReleaseInfoMap map[string]ReleaseInfo

func (m *ReleaseInfoMap) UnmarshalJSON(data []byte) error {
	*m = nil
	var entries map[string]json.RawMessage
	if json.Unmarshal(data, &entries) != nil {
		return nil
	}
	out := ReleaseInfoMap{}
	for version, raw := range entries {
		var entry struct {
			PublishedAt  string   `json:"published_at"`
			AutoUpdate   string   `json:"auto_update"`
			ManualReason string   `json:"manual_reason"`
			WaitHours    *float64 `json:"wait_hours"`
			Summary      string   `json:"summary"`
			NotesURL     string   `json:"notes_url"`
		}
		if json.Unmarshal(raw, &entry) != nil {
			continue
		}
		hours := float64(defaultWaitHours)
		if entry.WaitHours != nil {
			hours = min(max(*entry.WaitHours, minWaitHours), maxWaitHours)
		}
		published, _ := time.Parse(time.RFC3339, entry.PublishedAt)
		// Two entries for one release ("3.15.0" and "v3.15.0"): a person decides.
		_, twice := out[normalizeVersion(version)]
		out[normalizeVersion(version)] = ReleaseInfo{
			PublishedAt:  published,
			AutoUpdate:   entry.AutoUpdate == autoUpdateAllowed && !twice,
			ManualReason: plainText(entry.ManualReason),
			Wait:         time.Duration(hours * float64(time.Hour)),
			Summary:      plainText(entry.Summary),
			NotesURL:     payramURL(entry.NotesURL),
		}
	}
	for version, info := range out {
		if info.AutoUpdate {
			info.ManualReason = ""
			out[version] = info
		}
	}
	*m = out
	return nil
}

// Info returns what the policy says about version. A release without a
// readable entry gets the zero value, which does not install by itself.
func (p *Policy) Info(version string) ReleaseInfo {
	return p.ReleaseInfo[normalizeVersion(version)]
}

// ReleasesBetween lists the published releases after current, up to and
// including target, newest first. ok is false when either is not a version or
// target is not published.
func (p *Policy) ReleasesBetween(current, target string) (between []string, ok bool) {
	cur, err1 := ParseVersion(current)
	tgt, err2 := ParseVersion(target)
	if err1 != nil || err2 != nil {
		return nil, false
	}
	var versions goversion.Collection
	published := false
	seen := map[string]bool{}
	for _, release := range p.Releases {
		v, err := ParseVersion(release)
		if err != nil || seen[v.String()] || !v.GreaterThan(cur) || v.GreaterThan(tgt) {
			continue
		}
		seen[v.String()] = true
		published = published || v.Equal(tgt)
		versions = append(versions, v)
	}
	sort.Sort(sort.Reverse(versions))
	for _, v := range versions {
		between = append(between, v.Original())
	}
	return between, published
}

// StopPointBetween returns the lowest stop point an update from current to
// target meets that an updater at updaterVersion does not pass, or nil.
func (p *Policy) StopPointBetween(current, target, updaterVersion string) *StopPoint {
	cur, err1 := ParseVersion(current)
	tgt, err2 := ParseVersion(target)
	if err1 != nil || err2 != nil {
		return nil
	}
	var first *StopPoint
	var firstVersion *goversion.Version
	for i := range p.StopPoints {
		v, err := ParseVersion(p.StopPoints[i].Version)
		if err != nil || p.StopPoints[i].PassedBy(updaterVersion) || !cur.LessThan(v) || tgt.LessThan(v) {
			continue
		}
		if first == nil || v.LessThan(firstVersion) {
			first, firstVersion = &p.StopPoints[i], v
		}
	}
	return first
}

// BreakpointBetween returns the lowest breakpoint an update from current to
// target has to pass, or nil.
func (p *Policy) BreakpointBetween(current, target string) *Breakpoint {
	cur, err1 := ParseVersion(current)
	tgt, err2 := ParseVersion(target)
	if err1 != nil || err2 != nil {
		return nil
	}
	var first *Breakpoint
	var firstVersion *goversion.Version
	for i := range p.Breakpoints {
		v, err := ParseVersion(p.Breakpoints[i].Version)
		if err != nil || !cur.LessThan(v) || tgt.LessThan(v) {
			continue
		}
		if first == nil || v.LessThan(firstVersion) {
			first, firstVersion = &p.Breakpoints[i], v
		}
	}
	return first
}

// HighestReleaseBelow returns the newest published release older than version,
// or nil: the stepping stone before a breakpoint or a stop point.
func (p *Policy) HighestReleaseBelow(version *goversion.Version) *goversion.Version {
	var highest *goversion.Version
	for _, release := range p.Releases {
		v, err := ParseVersion(release)
		if err == nil && v.LessThan(version) && (highest == nil || v.GreaterThan(highest)) {
			highest = v
		}
	}
	return highest
}

// NextStep is the one release an update from current towards target installs
// first: the stepping stone before the next breakpoint, the breakpoint itself
// when PayRam is on the stepping stone, or target when there is none on the way.
func (p *Policy) NextStep(current, target string) string {
	breakpoint := p.BreakpointBetween(current, target)
	if breakpoint == nil {
		return target
	}
	cur, _ := ParseVersion(current)
	at, _ := ParseVersion(breakpoint.Version)
	if stone := p.HighestReleaseBelow(at); stone != nil && stone.GreaterThan(cur) {
		return stone.Original()
	}
	return breakpoint.Version
}

// ParseVersion reads a release version; "v3.9.0" and the arm64 build
// "3.9.0-arm64" read as 3.9.0.
func ParseVersion(version string) (*goversion.Version, error) {
	return goversion.NewVersion(normalizeVersion(version))
}

func normalizeVersion(version string) string {
	return strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(version), "v"), "-arm64")
}

// plainText keeps one line of printable text of a bounded length.
func plainText(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if runes := []rune(text); len(runes) > maxTextLength {
		text = string(runes[:maxTextLength])
	}
	return text
}

// payramURL returns address when it is https on payram.com, else "": the
// dashboard links to it, and the file it comes from may not be signed.
func payramURL(address string) string {
	u, err := url.Parse(strings.TrimSpace(address))
	if err != nil || u.Scheme != "https" || u.User != nil {
		return ""
	}
	host := u.Hostname()
	if host != "payram.com" && !strings.HasSuffix(host, ".payram.com") {
		return ""
	}
	return u.String()
}
