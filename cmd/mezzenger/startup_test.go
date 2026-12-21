package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rs/zerolog"

	"github.com/razvangirgiz/mezzenger/internal/embed"
	"github.com/razvangirgiz/mezzenger/internal/live"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

// TestHandshakeDuringSlowLive proves initialize and tools/list return while
// the live Messenger connect is still blocked. The host drops a server that
// misses that window, which is what happened when inbox load ran first.
func TestHandshakeDuringSlowLive(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mezzenger.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	sessionPath := live.DefaultSessionPath(dbPath)
	if err = os.WriteFile(sessionPath, []byte(`{"platform":"messenger"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	prev := startLiveFn
	startLiveFn = func(ctx context.Context, _ *store.Store, _ string, _ zerolog.Logger) (*live.Syncer, func(), error) {
		close(started)
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-release:
			return nil, nil, errors.New("test release")
		}
	}
	t.Cleanup(func() {
		startLiveFn = prev
		select {
		case <-release:
		default:
			close(release)
		}
	})

	serverReader, clientWriter := io.Pipe()
	clientReader, serverWriter := io.Pipe()
	serveCtx, stopServe := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServe(serveCtx, serveConfig{
			DBPath:      dbPath,
			SessionPath: sessionPath,
			Store:       st,
			Transport: &mcp.IOTransport{
				Reader: serverReader,
				Writer: serverWriter,
			},
		})
	}()
	t.Cleanup(func() {
		stopServe()
		_ = clientWriter.Close()
		_ = serverWriter.Close()
		select {
		case <-errCh:
		case <-time.After(5 * time.Second):
			t.Error("serve did not exit")
		}
		_ = st.Close()
	})

	handCtx, cancelHand := context.WithTimeout(context.Background(), time.Second)
	defer cancelHand()
	startedAt := time.Now()
	client := mcp.NewClient(&mcp.Implementation{Name: "handshake-test", Version: "1"}, nil)
	session, err := client.Connect(handCtx, &mcp.IOTransport{
		Reader: clientReader,
		Writer: clientWriter,
	}, nil)
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	sawOverview := false
	sawSend := false
	for tool, err := range session.Tools(handCtx, nil) {
		if err != nil {
			t.Fatalf("tools/list: %v", err)
		}
		switch tool.Name {
		case "archive_overview":
			sawOverview = true
		case "send_message":
			sawSend = true
		}
	}
	if elapsed := time.Since(startedAt); elapsed > time.Second {
		t.Fatalf("initialize and tools/list took %s", elapsed)
	}
	if !sawOverview {
		t.Fatal("tools/list omitted archive_overview")
	}
	if sawSend {
		t.Fatal("send_message is registered without the opt-in")
	}

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("live connect was not started")
	}

	overCtx, cancelOver := context.WithTimeout(context.Background(), time.Second)
	defer cancelOver()
	overStarted := time.Now()
	res, err := session.CallTool(overCtx, &mcp.CallToolParams{
		Name:      "archive_overview",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("archive_overview: %v", err)
	}
	if time.Since(overStarted) > time.Second {
		t.Fatal("archive_overview blocked on the live connect")
	}
	if res.IsError {
		t.Fatalf("archive_overview error: %s", toolText(t, res))
	}
	text := toolText(t, res)
	if !strings.Contains(text, "live: connecting") {
		t.Fatalf("overview while connect is blocked:\n%s", text)
	}
}

func toolText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if res == nil || len(res.Content) == 0 {
		t.Fatal("empty tool result")
	}
	text, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("content type %T", res.Content[0])
	}
	return text.Text
}

// The encrypted socket closes before handlers are awaited, and handlers
// finish before the syncer's context ends: otherwise a message could be
// acknowledged after its write was cut short.
func TestShutdownLiveOrder(t *testing.T) {
	var got []string
	step := func(name string) func() { return func() { got = append(got, name) } }
	shutdownLive(liveShutdown{
		disconnect: step("disconnect"),
		waitEvents: step("waitEvents"),
		stopSync:   step("stopSync"),
		waitMedia:  step("waitMedia"),
		closeStore: step("closeStore"),
	})
	want := "disconnect,waitEvents,stopSync,waitMedia,closeStore"
	if s := strings.Join(got, ","); s != want {
		t.Fatalf("order %s, want %s", s, want)
	}
}

func TestBackgroundEmbeddingStaysLocal(t *testing.T) {
	t.Setenv("MEZZENGER_EMBED", "")
	t.Setenv("MEZZENGER_EMBED_CMD", "")
	for _, tc := range []struct {
		url   string
		local bool
	}{
		{"", false},
		{"http://127.0.0.1:8080/v1/embeddings", true},
		{"http://[::1]:8080/v1/embeddings", true},
		{"http://localhost:9000", true},
		{"https://remote.invalid/v1", false},
		{"http://localhost.remote.invalid", false},
		{"http://127.0.0.1@remote.invalid/v1", false},
	} {
		t.Setenv("MEZZENGER_EMBED_URL", tc.url)
		emb, off := embed.FromEnv()
		bg := backgroundEmbedder(emb, off)
		if (bg != nil) != tc.local {
			t.Errorf("%q background enabled = %v", tc.url, bg != nil)
		}
		if tc.local && bg != nil {
			h := bg.(*embed.HTTPEmbedder)
			if h.Client == nil || h.Client.CheckRedirect == nil || h.Client.CheckRedirect(nil, nil) == nil {
				t.Error("automatic embeddings may follow redirects")
			}
		}
	}
	t.Setenv("MEZZENGER_EMBED_CMD", "local-model")
	emb, off := embed.FromEnv()
	if backgroundEmbedder(emb, off) == nil || backgroundEmbedder(emb, true) != nil {
		t.Fatal("command or disabled mode changed")
	}
}
