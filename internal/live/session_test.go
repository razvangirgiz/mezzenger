package live

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	"go.mau.fi/mautrix-meta/pkg/messagix/types"
)

func TestParseCookies(t *testing.T) {
	cases := map[string]string{
		"header":   "xs=abc; c_user=123; datr=xyz",
		"json":     `{"xs":"abc","c_user":123,"datr":"xyz"}`,
		"array":    `[{"name":"xs","value":"abc"},{"name":"c_user","value":"123"},{"name":"datr","value":"xyz"}]`,
		"curl":     `curl 'https://www.messenger.com/' -H 'cookie: xs=abc; c_user=123; datr=xyz'`,
		"curl -b":  `curl 'https://www.messenger.com/' -b 'xs=abc; c_user=123; datr=xyz'`,
		"netscape": "# Netscape HTTP Cookie File\n.messenger.com\tTRUE\t/\tTRUE\t0\txs\tabc\n.messenger.com\tTRUE\t/\tTRUE\t0\tc_user\t123\n.messenger.com\tTRUE\t/\tTRUE\t0\tdatr\txyz\n",
	}
	for name, input := range cases {
		got, err := ParseCookies([]byte(input))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got["xs"] != "abc" || got["c_user"] != "123" || got["datr"] != "xyz" {
			t.Fatalf("%s: %#v", name, got)
		}
	}
}

func TestParseCookiesRejectsEmpty(t *testing.T) {
	for _, input := range []string{"", "   ", "not a cookie"} {
		if _, err := ParseCookies([]byte(input)); err == nil {
			t.Fatalf("accepted %q", input)
		}
	}
}

func TestValidateCookies(t *testing.T) {
	good := map[string]string{"xs": "a", "c_user": "123", "datr": "d"}
	if err := ValidateCookies(good); err != nil {
		t.Fatal(err)
	}
	if err := ValidateCookies(map[string]string{"xs": "a"}); err == nil || !strings.Contains(err.Error(), "c_user") {
		t.Fatalf("missing cookies: %v", err)
	}
	bad := map[string]string{"xs": "a", "c_user": "ana", "datr": "d"}
	if err := ValidateCookies(bad); err == nil || !strings.Contains(err.Error(), "numeric") {
		t.Fatalf("bad c_user: %v", err)
	}
}

func TestSessionRoundTrip(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix file permissions")
	}
	path := filepath.Join(t.TempDir(), "session.json")
	want := &Session{
		Platform: "messenger",
		Cookies:  map[string]string{"xs": "a", "c_user": "123", "datr": "d"},
		UserID:   123,
		Name:     "Test User",
		SavedAt:  time.Unix(1700000000, 0),
	}
	if err := SaveSession(path, want); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("mode %o, want 600", mode)
	}
	got, err := LoadSession(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != want.Name || got.UserID != want.UserID || got.Cookies["xs"] != "a" {
		t.Fatalf("round trip: %+v", got)
	}
}

func TestDefaultSessionPath(t *testing.T) {
	if got := DefaultSessionPath("/data/mezzenger.db"); got != "/data/session.json" {
		t.Fatalf("path: %q", got)
	}
	if got := DefaultSessionPath(""); got != "session.json" {
		t.Fatalf("empty path: %q", got)
	}
}

func TestMetaCookiesPlatforms(t *testing.T) {
	cookies := map[string]string{"xs": "a", "c_user": "123", "datr": "d"}
	for platform, want := range map[string]types.Platform{
		"":          types.Messenger,
		"messenger": types.Messenger,
		"facebook":  types.Facebook,
	} {
		s := &Session{Platform: platform, Cookies: cookies}
		got, err := s.metaCookies()
		if err != nil {
			t.Fatalf("%q: %v", platform, err)
		}
		if got.Platform != want {
			t.Fatalf("%q: platform %v, want %v", platform, got.Platform, want)
		}
	}
	s := &Session{Platform: "telegram", Cookies: cookies}
	if _, err := s.metaCookies(); err == nil {
		t.Fatal("accepted an unknown platform")
	}
}

func TestFriendlyLoginError(t *testing.T) {
	err := friendlyLoginError(httpclient.ErrTokenInvalidated)
	if err == nil || !strings.Contains(err.Error(), "rejected the cookies") || !SessionRejected(err) {
		t.Fatalf("token error: %v", err)
	}
	err = friendlyLoginError(errors.New("checkpoint required"))
	if err == nil || !strings.Contains(err.Error(), "security check") {
		t.Fatalf("checkpoint error: %v", err)
	}
	if friendlyLoginError(nil) != nil {
		t.Fatal("nil error changed")
	}
}

func TestTableCounts(t *testing.T) {
	tbl := &table.LSTable{
		LSVerifyThreadExists: []*table.LSVerifyThreadExists{{}, {}},
		LSInsertMessage:      []*table.LSInsertMessage{{}, {}, {}},
	}
	threads, messages := tableCounts(tbl)
	if threads != 2 || messages != 3 {
		t.Fatalf("counts: %d %d", threads, messages)
	}
}

func TestLoginWithoutCookies(t *testing.T) {
	s := &Session{Platform: "messenger", Cookies: map[string]string{}}
	if _, err := Login(context.Background(), s, zerolog.Nop()); err == nil {
		t.Fatal("Login accepted empty cookies")
	}
}

func TestSessionWatchSeesOnlyANewLogin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.json")
	cookies := map[string]string{"xs": "a", "c_user": "1000", "datr": "d"}
	first := &Session{Platform: "facebook", Cookies: cookies, UserID: 1000, SavedAt: time.Now()}
	if err := SaveSession(path, first); err != nil {
		t.Fatal(err)
	}
	w := WatchSession(path)
	w.every = 5 * time.Millisecond
	w.Mark()

	renewed := func(d time.Duration) bool {
		ctx, cancel := context.WithTimeout(context.Background(), d)
		defer cancel()
		return w.Renewed(ctx)
	}
	first.WADeviceID = 7 // what registering the encrypted device writes
	if err := SaveSession(path, first); err != nil {
		t.Fatal(err)
	}
	if renewed(60 * time.Millisecond) {
		t.Fatal("storing the device id was taken for a new login")
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if renewed(60 * time.Millisecond) {
		t.Fatal("a broken file was taken for a new login")
	}
	second := &Session{Platform: "facebook", Cookies: cookies, UserID: 1000, SavedAt: first.SavedAt.Add(time.Second)}
	if err := SaveSession(path, second); err != nil {
		t.Fatal(err)
	}
	if !renewed(2 * time.Second) {
		t.Fatal("the new login was not seen")
	}
	w.Mark()
	if renewed(60 * time.Millisecond) {
		t.Fatal("the marked login was reported again")
	}
}
