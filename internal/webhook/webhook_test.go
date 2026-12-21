package webhook

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func env(kv map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) { v, ok := kv[name]; return v, ok }
}

// The vector published by the Standard Webhooks specification.
func TestSignatureMatchesStandardWebhooks(t *testing.T) {
	key, err := base64.StdEncoding.DecodeString("MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw")
	if err != nil {
		t.Fatal(err)
	}
	got := Signature("msg_p5jXN8AQM9LWM0D4loKWxJek", "1614265330", []byte(`{"test": 2432232314}`), key)
	if want := "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE="; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestParseRefusesClearTextToTheInternet(t *testing.T) {
	secret := strings.Repeat("s", minSecret)
	for raw, ok := range map[string]bool{
		"https://example.com/hook":     true,
		"http://127.0.0.1:8644/hook":   true,
		"http://[::1]:8644/hook":       true,
		"http://localhost/hook":        true,
		"http://192.168.1.20/hook":     true,
		"http://100.64.0.9/hook":       true,
		"http://box.tail1234.ts.net/h": true,
		"http://example.com/hook":      false,
		"http://8.8.8.8/hook":          false,
		"http://intranet/hook":         false,
		"http://localhost.example.com": false,
		"ftp://127.0.0.1/hook":         false,
		"not a url":                    false,
	} {
		_, err := parse(env(map[string]string{"MEZZENGER_WEBHOOK_URL": raw, "MEZZENGER_WEBHOOK_SECRET": secret}))
		if (err == nil) != ok {
			t.Errorf("%s: err=%v, want accepted=%v", raw, err, ok)
		}
	}
}

func TestParseSecretsAndEvents(t *testing.T) {
	base := map[string]string{"MEZZENGER_WEBHOOK_URL": "https://example.com/hook"}
	with := func(k, v string) func(string) (string, bool) {
		m := map[string]string{"MEZZENGER_WEBHOOK_SECRET": strings.Repeat("s", minSecret)}
		for name, value := range base {
			m[name] = value
		}
		m[k] = v
		return env(m)
	}
	for name, lookup := range map[string]func(string) (string, bool){
		"missing secret":    env(base),
		"short secret":      with("MEZZENGER_WEBHOOK_SECRET", "short"),
		"whsec not base64":  with("MEZZENGER_WEBHOOK_SECRET", "whsec_***"),
		"whsec short key":   with("MEZZENGER_WEBHOOK_SECRET", "whsec_AAAA"),
		"unknown event":     with("MEZZENGER_WEBHOOK_EVENTS", "message_deleted"),
		"header injection":  with("MEZZENGER_WEBHOOK_AUTH", "Bearer a\r\nX-Evil: 1"),
		"invalid tag value": with("MEZZENGER_WEBHOOK_TAG", "a/b"),
	} {
		if _, err := parse(lookup); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if c, err := parse(env(nil)); err != nil || c.Enabled() {
		t.Errorf("no URL must mean off: %+v %v", c, err)
	}
	c, err := parse(with("MEZZENGER_WEBHOOK_EVENTS", "live, message_received"))
	if err != nil || strings.Join(c.Events, ",") != "message_received,live" {
		t.Errorf("events: %v %v", c.Events, err)
	}
}

func TestPostSignsAndClassifies(t *testing.T) {
	for _, tc := range []struct {
		code            int
		ok, retry, down bool
	}{
		{200, true, false, false},
		{204, true, false, false},
		{302, false, false, false},
		{400, false, false, false},
		{401, false, true, true},
		{404, false, true, true},
		{429, false, true, true},
		{500, false, true, false},
		{503, false, true, true},
	} {
		key, now := []byte(strings.Repeat("k", minSecret)), time.Unix(1_700_000_000, 0)
		var hits int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			body, _ := io.ReadAll(r.Body)
			want := Signature("mz_7", "1700000000", body, key)
			if r.Header.Get("webhook-signature") != want || r.Header.Get("webhook-id") != "mz_7" || r.Header.Get("Authorization") != "Bearer t" {
				t.Errorf("headers: %v", r.Header)
			}
			w.Header().Set("Location", "/elsewhere")
			w.WriteHeader(tc.code)
		}))
		p := NewPoster(Config{URL: srv.URL, Key: key, Auth: "Bearer t"}, "test")
		p.Now = func() time.Time { return now }
		res := p.Post(context.Background(), "message_received", DeliveryID(7), []byte(`{"text":"hi"}`))
		srv.Close()
		if res.OK() != tc.ok || res.Retry != tc.retry || res.Down != tc.down || hits != 1 {
			t.Errorf("%d: %+v after %d requests", tc.code, res, hits)
		}
	}
}
