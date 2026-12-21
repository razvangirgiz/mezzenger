package mcpserver

import (
	"context"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/embed"
)

const (
	// Model servers commonly unload an idle model after some minutes, and
	// loading it again can take seconds.
	warmAfter   = 5 * time.Minute
	warmTimeout = 30 * time.Second
	warmText    = "warm up"
)

// embedWarmer loads a local embedding model in the background when the user
// starts working, so that a search a moment later does not wait for it.
type embedWarmer struct {
	emb embed.Embedder

	mu   sync.Mutex
	last time.Time
}

// precedesSearch names the tools an agent tends to call before it searches.
// search wakes the model itself. Tools that scripts poll (feed, get_status) are
// left out, so a poller does not keep the model in memory all day.
func precedesSearch(tool string) bool {
	switch tool {
	case "catch_up", "work_inbox", "triage_inbox", "unread_digest", "list_chats",
		"read_messages", "get_message", "get_media", "get_attachment",
		"find_contacts", "find_contact", "get_contact", "get_group_info",
		"summarize_chat", "suggest_reply":
		return true
	}
	return false
}

// due reports whether to warm the model now, at most once per warmAfter.
func (w *embedWarmer) due(now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.last.IsZero() && now.Sub(w.last) < warmAfter {
		return false
	}
	w.last = now
	return true
}

func (w *embedWarmer) middleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if call, ok := req.(*mcp.CallToolRequest); ok && precedesSearch(call.Params.Name) && w.due(time.Now()) {
			go func() {
				// The tool call does not wait, and a failure only means that
				// the next search loads the model, as it would anyway.
				ctx, cancel := context.WithTimeout(context.Background(), warmTimeout)
				defer cancel()
				_, _ = w.emb.Embed(ctx, []string{warmText})
			}()
		}
		return next(ctx, method, req)
	}
}
