package fetch

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.Write([]byte("12345"))
		case "/big":
			w.Write([]byte(strings.Repeat("x", 6)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	get := func(path string) ([]byte, error) {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		return Get(srv.Client(), req, 5)
	}
	if body, err := get("/ok"); err != nil || string(body) != "12345" {
		t.Fatalf("a body of exactly the limit: %q, %v", body, err)
	}
	if _, err := get("/big"); !errors.Is(err, ErrTooBig) {
		t.Errorf("a body over the limit: %v", err)
	}
	if _, err := get("/missing"); !errors.Is(err, ErrNon200Status) || !strings.Contains(err.Error(), "404") {
		t.Errorf("a 404: %v", err)
	}
}
