package policy

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestFetchSigned(t *testing.T) {
	public, private, _ := ed25519.GenerateKey(nil)
	key := base64.StdEncoding.EncodeToString(public)
	_, otherPrivate, _ := ed25519.GenerateKey(nil)
	sign := func(k ed25519.PrivateKey, message []byte) string {
		return base64.StdEncoding.EncodeToString(ed25519.Sign(k, message)) + "\n"
	}
	body := []byte(`{"sequence":3,"latest":"3.15.0","releases":["3.15.0"]}`)
	noSequence := []byte(`{"latest":"3.15.0"}`)
	badSequence := []byte(`{"sequence":"3","latest":"3.15.0"}`)

	tests := map[string]struct {
		body      []byte
		signature string
		status    int
		key       string
		untrusted bool
		fails     bool
	}{
		"signed":                          {body, sign(private, SignedMessage(body)), 200, key, false, false},
		"no signature file":               {body, "", 404, key, true, true},
		"changed after signing":           {append([]byte(" "), body...), sign(private, SignedMessage(body)), 200, key, true, true},
		"signed by another key":           {body, sign(otherPrivate, SignedMessage(body)), 200, key, true, true},
		"signed without the header":       {body, sign(private, body), 200, key, true, true},
		"signature is not one":            {body, "hello", 200, key, true, true},
		"no sequence":                     {noSequence, sign(private, SignedMessage(noSequence)), 200, key, true, true},
		"unreadable sequence":             {badSequence, sign(private, SignedMessage(badSequence)), 200, key, true, true},
		"no key built in":                 {body, sign(private, SignedMessage(body)), 200, "", true, true},
		"signature server error is a try": {body, "", 503, key, false, true},
	}
	for name, tt := range tests {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/policy.json.sig" {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.signature))
				return
			}
			_, _ = w.Write(tt.body)
		}))
		got, err := NewClient(5*time.Second).FetchSigned(context.Background(), srv.URL+"/policy.json", tt.key)
		srv.Close()
		if (err != nil) != tt.fails || errors.Is(err, ErrUntrusted) != tt.untrusted {
			t.Errorf("%s: err = %v", name, err)
		}
		if err == nil && (got.Latest != "3.15.0" || got.Sequence != 3) {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// The new fields must never stop a policy from being read: the dashboard's
// Update button depends on it.
func TestPolicyIsReadWhateverTheNewFieldsHold(t *testing.T) {
	for _, extra := range []string{
		`"release_info":null`, `"release_info":[]`, `"release_info":"x"`, `"release_info":{"3.15.0":5}`,
		`"sequence":null`, `"sequence":"x"`, `"sequence":-1`, `"sequence":1.5`, `"sequence":{}`,
	} {
		var p Policy
		if err := json.Unmarshal([]byte(`{"latest":"3.15.0",`+extra+`}`), &p); err != nil || p.Latest != "3.15.0" {
			t.Errorf("%s: %v", extra, err)
		}
		if p.Info("3.15.0").AutoUpdate || p.Sequence != 0 {
			t.Errorf("%s: read as %+v", extra, p)
		}
	}
}

func TestReleaseInfoTextsAndLinks(t *testing.T) {
	var p Policy
	if err := json.Unmarshal([]byte(`{"release_info":{"v3.15.0":{"auto_update":"allowed","summary":" Two\n lines ","published_at":"2027-01-20T10:00:00Z","notes_url":"https://docs.payram.com/x"}}}`), &p); err != nil {
		t.Fatal(err)
	}
	info := p.Info("3.15.0-arm64")
	if !info.AutoUpdate || info.Summary != "Two lines" || info.PublishedAt.IsZero() || info.NotesURL != "https://docs.payram.com/x" {
		t.Fatalf("%+v", info)
	}
	for _, address := range []string{"http://docs.payram.com/x", "https://payram.com.evil.io/x", "https://evilpayram.com", "javascript:alert(1)", "https://a@payram.com/", "//payram.com"} {
		if got := payramURL(address); got != "" {
			t.Errorf("%s is linked as %s", address, got)
		}
	}
}

func TestReleasesBetween(t *testing.T) {
	p := Policy{Releases: []string{"3.14.0", "3.16.0", "3.15.0", "v3.15.0", "develop", "3.9.0", "3.17.0"}}
	got, ok := p.ReleasesBetween("3.14.0", "3.16.0")
	if !ok || len(got) != 2 || got[0] != "3.16.0" || got[1] != "3.15.0" {
		t.Fatalf("%v, %v", got, ok)
	}
	if _, ok := p.ReleasesBetween("3.14.0", "3.16.1"); ok {
		t.Error("3.16.1 is not published")
	}
	if _, ok := p.ReleasesBetween("develop", "3.16.0"); ok {
		t.Error("a branch is not a version")
	}
}
