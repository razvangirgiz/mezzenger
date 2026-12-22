package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"

	"github.com/razvangirgiz/mezzenger/internal/live"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestLoginSavesOnlyTheSameAccount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.json")
	cookies := map[string]string{"xs": "x", "c_user": "1000", "datr": "d"}
	account := live.Account{UserID: 1000, Name: "Sam Rivers"}
	var checkErr error
	l := loginTo{path: path, platform: "facebook", check: func(context.Context, *live.Session) (live.Account, error) {
		return account, checkErr
	}}

	checkErr = errors.New("security check")
	if _, err := l.save(t.Context(), cookies); !errors.Is(err, checkErr) {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused login was saved: %v", err)
	}

	checkErr = nil
	if _, err := l.save(t.Context(), cookies); err != nil {
		t.Fatal(err)
	}
	saved, err := live.LoadSession(path)
	if err != nil || saved.UserID != 1000 || saved.Name != "Sam Rivers" || saved.SavedAt.IsZero() || saved.WADeviceID != 0 {
		t.Fatalf("session %+v, %v", saved, err)
	}

	l.owner = 1000
	account.UserID = 2000
	if _, err = l.save(t.Context(), cookies); !errors.Is(err, errOtherAccount) {
		t.Fatal(err)
	}
	if again, err := live.LoadSession(path); err != nil || !again.SavedAt.Equal(saved.SavedAt) {
		t.Fatalf("another account replaced the session: %v", err)
	}
}

func TestLiveStateHookTellsTheOwnerOnce(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "archive.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	shown := 0
	tracker := live.NewStatusTracker(filepath.Join(t.TempDir(), "live-status.json"))
	tracker.OnChange(liveStateHook(t.Context(), st, func(title, text string) { shown++ }))
	tracker.Set(live.StatusConnected, "")
	tracker.Set(live.StatusDisconnected, "socket disconnected")
	if shown != 0 {
		t.Fatal("a dropped socket is not an expired session")
	}
	tracker.Set(live.StatusExpired, "cookies rejected")
	tracker.Set(live.StatusExpired, "cookies rejected again")
	tracker.Set(live.StatusConnected, "")
	if shown != 1 {
		t.Fatalf("notifications %d, want 1", shown)
	}
	tracker.Set(live.StatusExpired, "logged out")
	if shown != 2 {
		t.Fatalf("notifications %d, want 2", shown)
	}
}

// A server whose session was rejected connects by itself after a new login.
func TestServePicksUpANewLogin(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "mezzenger.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	path := live.DefaultSessionPath(dbPath)
	session := &live.Session{Platform: "facebook", Cookies: map[string]string{"xs": "old", "c_user": "1000", "datr": "d"}, UserID: 1000, SavedAt: time.Now().Add(-time.Hour)}
	if err = live.SaveSession(path, session); err != nil {
		t.Fatal(err)
	}
	starts := make(chan string, 4)
	prev := startLiveFn
	defer func() { startLiveFn = prev }()
	startLiveFn = func(_ context.Context, _ *store.Store, path string, _ zerolog.Logger) (*live.Syncer, func(), error) {
		used, err := live.LoadSession(path)
		if err != nil {
			t.Error(err)
			return nil, nil, err
		}
		starts <- used.Cookies["xs"]
		return nil, nil, httpclient.ErrTokenInvalidated
	}
	ctx, cancel := context.WithCancel(t.Context())
	serverSide, clientSide := mcp.NewInMemoryTransports()
	served := make(chan error, 1)
	go func() {
		served <- runServe(ctx, serveConfig{DBPath: dbPath, SessionPath: path, Store: st, Transport: serverSide})
	}()
	client, err := mcp.NewClient(&mcp.Implementation{Name: "login-test", Version: "1"}, nil).Connect(ctx, clientSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	next := func(want string) {
		t.Helper()
		select {
		case got := <-starts:
			if got != want {
				t.Fatalf("connected with %q, want %q", got, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("no connection with the %q login", want)
		}
	}
	next("old")
	session.Cookies["xs"], session.SavedAt = "new", time.Now()
	if err = live.SaveSession(path, session); err != nil {
		t.Fatal(err)
	}
	next("new")
	cancel()
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not stop")
	}
	if len(starts) != 0 {
		t.Fatal("a rejected login was tried again")
	}
}
