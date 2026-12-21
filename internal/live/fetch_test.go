package live

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHTTPFetcherRefusesNonHTTP(t *testing.T) {
	f := HTTPFetcher{}
	for _, raw := range []string{"file:///etc/passwd", "javascript:alert(1)", "http://", "/tmp/a.jpg", ""} {
		if _, err := f.Fetch(context.Background(), raw, 100); err == nil {
			t.Fatalf("accepted %q", raw)
		}
	}
}

func TestHTTPFetcherCapsBody(t *testing.T) {
	body := []byte("0123456789abcdef")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			t.Errorf("fetch sent a cookie")
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)

	f := HTTPFetcher{}
	if _, err := f.Fetch(context.Background(), srv.URL, 8); err == nil {
		t.Fatal("oversized body was returned")
	}
	got, err := f.Fetch(context.Background(), srv.URL, int64(len(body)))
	if err != nil || string(got) != string(body) {
		t.Fatalf("body: %q %v", got, err)
	}
}

func TestHTTPFetcherEmptyBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)
	if _, err := (HTTPFetcher{}).Fetch(context.Background(), srv.URL, 100); err == nil {
		t.Fatal("empty body was accepted")
	}
}
