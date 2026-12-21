package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func (s *server) addDigestTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:  "unread_digest",
		Title: "Unread digest",
		Description: "Every conversation, newest first, with its unread count and a short preview of the latest message. " +
			"Read conversations are included with unread 0. Pass contact_tag to keep chats involving a person with that tag. One call for a routine that wants the whole inbox.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, s.unreadDigest)
}

type digestInput struct {
	Limit      int    `json:"limit,omitempty" jsonschema:"How many conversations to return, 1-100. Default 50."`
	ContactTag string `json:"contact_tag,omitempty" jsonschema:"Only conversations involving a person with this contact tag. Lowercased. Totals then cover the matching chats."`
	Tag        string `json:"tag,omitempty" jsonschema:"Alias for contact_tag (leading # optional)."`
}

type digestChat struct {
	ChatID         string      `json:"chat_id"`
	Name           string      `json:"name"`
	Kind           string      `json:"kind"`
	Unread         int         `json:"unread"`
	LastActivity   string      `json:"last_activity,omitempty"`
	LastActivityMS int64       `json:"last_activity_ms,omitempty"`
	LastAge        string      `json:"last_age,omitempty"`
	Labels         []string    `json:"labels,omitempty"`
	Preview        *messageRef `json:"preview,omitempty"`
}

type digestOutput struct {
	Chats          int          `json:"chats"`
	Messages       int          `json:"messages"`
	UnreadChats    int          `json:"unread_chats"`
	UnreadMessages int          `json:"unread_messages"`
	Items          []digestChat `json:"items"`
	More           bool         `json:"more"`
	ContactTag     string       `json:"contact_tag,omitempty"`
}

func (s *server) unreadDigest(ctx context.Context, _ *mcp.CallToolRequest, in digestInput) (*mcp.CallToolResult, digestOutput, error) {
	rawTag := strings.TrimPrefix(strings.TrimSpace(in.ContactTag), "#")
	rawAlias := strings.TrimPrefix(strings.TrimSpace(in.Tag), "#")
	if rawTag != "" && rawAlias != "" && !strings.EqualFold(rawTag, rawAlias) {
		return nil, digestOutput{}, fmt.Errorf("contact_tag and tag name the same thing and differ; pass only one")
	}
	if rawTag == "" {
		rawTag = rawAlias
	}
	contactTag, err := optionalContactTag(rawTag)
	if err != nil {
		return nil, digestOutput{}, err
	}
	limit := clampInt(in.Limit, 50, 100)
	var counts store.Counts
	var chats []store.DigestChat
	var more bool
	if contactTag == "" {
		counts, err = s.store.Counts(ctx)
		if err != nil {
			return nil, digestOutput{}, fmt.Errorf("read archive totals: %w", err)
		}
		chats, err = s.store.Digest(ctx, limit)
		if err != nil {
			return nil, digestOutput{}, fmt.Errorf("read digest: %w", err)
		}
		more = counts.Chats > len(chats)
	} else {
		page, err := s.store.QueryDigest(ctx, store.DigestQuery{ContactTag: contactTag, Limit: limit})
		if err != nil {
			return nil, digestOutput{}, fmt.Errorf("read digest: %w", err)
		}
		chats = page.Items
		counts.Chats = page.MatchingChats
		counts.Messages = page.MatchingMessages
		counts.UnreadChats = page.MatchingUnreadChats
		counts.UnreadMessages = page.MatchingUnreadMessages
		more = page.MatchingChats > len(chats)
	}
	latest := make([]store.Message, 0, len(chats))
	for _, c := range chats {
		if c.Latest != nil {
			latest = append(latest, *c.Latest)
		}
	}
	names, err := s.senderNames(ctx, latest)
	if err != nil {
		return nil, digestOutput{}, fmt.Errorf("read sender names: %w", err)
	}
	latestViews := make([]messageRef, len(latest))
	for i, m := range latest {
		latestViews[i] = s.snippetView(m, names, snippetRunes)
	}
	_ = s.attachMedia(ctx, latestViews)
	_ = s.attachMediaText(ctx, latestViews, false)

	out := digestOutput{
		Chats:          counts.Chats,
		Messages:       counts.Messages,
		UnreadChats:    counts.UnreadChats,
		UnreadMessages: counts.UnreadMessages,
		Items:          make([]digestChat, 0, len(chats)),
		More:           more,
		ContactTag:     contactTag,
	}
	vi := 0
	for _, c := range chats {
		item := digestChat{
			ChatID:         c.ID,
			Name:           c.Name,
			Kind:           c.Kind,
			Unread:         c.UnreadMessages,
			LastActivity:   s.when(c.LastActivity),
			LastActivityMS: c.LastActivity,
			LastAge:        messageAge(time.Now(), c.LastActivity),
			Labels:         c.Labels,
		}
		if c.Latest != nil {
			view := latestViews[vi]
			vi++
			item.Preview = &view
		}
		out.Items = append(out.Items, item)
	}
	return textResult(renderDigest(out)), out, nil
}

func renderDigest(out digestOutput) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s, %s, %s waiting.",
		count(out.Chats, "chat", "chats"),
		count(out.UnreadChats, "unread", "unread"),
		count(out.UnreadMessages, "message", "messages"))
	if out.ContactTag != "" {
		fmt.Fprintf(&b, " contact tag: %s.", out.ContactTag)
	}
	if len(out.Items) == 0 {
		b.WriteString("\n\nNo conversations.")
		return b.String()
	}
	for _, c := range out.Items {
		fmt.Fprintf(&b, "\n\n- %s  %s  %s  unread=%d", c.ChatID, displayName(c.Name), c.Kind, c.Unread)
		if c.LastActivity != "" {
			fmt.Fprintf(&b, "  %s", c.LastActivity)
			if c.LastAge != "" {
				fmt.Fprintf(&b, " (%s)", c.LastAge)
			}
		}
		if len(c.Labels) > 0 {
			fmt.Fprintf(&b, "  labels=%s", strings.Join(c.Labels, ","))
		}
		if c.Preview != nil {
			fmt.Fprintf(&b, "\n  %s: %s%s", senderLabel(*c.Preview), displaySnippet(*c.Preview), intentNote(c.Preview.Intent))
		}
	}
	if out.More {
		fmt.Fprintf(&b, "\n\nShowing %d of %d chats; raise limit (max 100).", len(out.Items), out.Chats)
	}
	return b.String()
}
