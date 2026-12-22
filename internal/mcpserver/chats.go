package mcpserver

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func (s *server) addChatTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:  "catch_up",
		Title: "Catch up on unread conversations",
		Description: "Unread conversations whose last message came from someone else. Shows recent unread " +
			"messages, a compact older backlog, and how fresh the archive is.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, s.catchUp)

	mcp.AddTool(srv, &mcp.Tool{
		Name:  "list_chats",
		Title: "List conversations",
		Description: "Browse conversations by recency, optionally only those with unread messages, only groups, " +
			"only one-to-one chats, only those with a local label, or only those involving a person with a contact tag. " +
			"Each row includes the newest message's intent. Older conversations come from the returned cursor.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, s.listChats)
}

const catchUpMaxChats = 50

type catchUpInput struct {
	Limit    int    `json:"limit,omitempty" jsonschema:"How many conversations to return, 1-50. Default 15."`
	Since    string `json:"since,omitempty" jsonschema:"Start of the recent window, inclusive: RFC3339, local date and time, or local date. Cannot be combined with hours."`
	Timezone string `json:"timezone,omitempty" jsonschema:"IANA time zone for dates and local times, e.g. Europe/Berlin. Defaults to server local. RFC3339 offsets take precedence."`
	Hours    *int   `json:"hours,omitempty" jsonschema:"Recent window in hours, a positive integer. Default 24 if since is also omitted."`
}

type catchUpMessage struct {
	messageRef
	MediaSummary string `json:"media_summary,omitempty"`
}

type catchUpSource struct {
	inboxSource
	NewestMessage string `json:"newest_message,omitempty"`
	NewestAge     string `json:"newest_age,omitempty"`
}

type catchUpChat struct {
	ChatID         string           `json:"chat_id"`
	Name           string           `json:"name"`
	Kind           string           `json:"kind"`
	Unread         int              `json:"unread"`
	RecentUnread   int              `json:"recent_unread"`
	AwaitingReply  bool             `json:"awaiting_reply"`
	LastActivity   string           `json:"last_activity"`
	LastActivityMS int64            `json:"last_activity_ms"`
	Latest         catchUpMessage   `json:"latest"`
	Preview        []catchUpMessage `json:"preview,omitempty"`
}

type catchUpOutput struct {
	Since          string        `json:"since"`
	UnreadChats    int           `json:"unread_chats"`
	UnreadMessages int           `json:"unread_messages"`
	RecentChats    int           `json:"recent_chats"`
	RecentMessages int           `json:"recent_messages"`
	Chats          []catchUpChat `json:"chats"`
	More           bool          `json:"more"`
	Source         catchUpSource `json:"source"`
}

func (s *server) catchUpSince(in catchUpInput, now time.Time) (int64, error) {
	loc, err := s.filterLocation(in.Timezone)
	if err != nil {
		return 0, err
	}
	if in.Since != "" {
		if in.Hours != nil {
			return 0, fmt.Errorf("use either since or hours, not both")
		}
		return parseFilterTime(in.Since, loc, false)
	}
	hours := 24
	if in.Hours != nil {
		hours = *in.Hours
		if hours <= 0 || int64(hours) > math.MaxInt64/int64(time.Hour) {
			return 0, fmt.Errorf("hours must be a positive integer within the supported time range")
		}
	}
	return now.Add(-time.Duration(hours) * time.Hour).UnixMilli(), nil
}

func (s *server) catchUp(ctx context.Context, _ *mcp.CallToolRequest, in catchUpInput) (*mcp.CallToolResult, catchUpOutput, error) {
	now := time.Now()
	since, err := s.catchUpSince(in, now)
	if err != nil {
		return nil, catchUpOutput{}, err
	}
	limit := clampInt(in.Limit, 15, catchUpMaxChats)
	inbox, err := s.store.CatchUp(ctx, since, limit)
	if err != nil {
		return nil, catchUpOutput{}, fmt.Errorf("read unread chats: %w", err)
	}
	newest, err := s.store.LatestMessageTS(ctx)
	if err != nil {
		return nil, catchUpOutput{}, fmt.Errorf("read newest archive message: %w", err)
	}

	var messages []store.Message
	for _, c := range inbox.Chats {
		messages = append(messages, c.Preview...)
	}
	names, err := s.senderNames(ctx, messages)
	if err != nil {
		return nil, catchUpOutput{}, fmt.Errorf("read sender names: %w", err)
	}
	views := make([]messageRef, 0, len(messages))
	for _, m := range messages {
		views = append(views, s.snippetView(m, names, snippetRunes))
	}
	// A file lookup error must not hide the unread messages.
	_ = s.attachMedia(ctx, views)
	_ = s.attachMediaText(ctx, views, false)

	var mediaKeys []store.MessageKey
	for _, v := range views {
		if len(v.Attachments) > 0 {
			mediaKeys = append(mediaKeys, store.MessageKey{ChatID: v.ChatID, MessageID: v.ID})
		}
	}
	downloads, _ := s.store.DownloadsForMessages(ctx, mediaKeys)

	out := catchUpOutput{
		Since:          time.UnixMilli(since).In(s.loc).Format(time.RFC3339Nano),
		UnreadChats:    inbox.UnreadChats,
		UnreadMessages: inbox.UnreadMessages,
		RecentChats:    inbox.RecentChats,
		RecentMessages: inbox.RecentMessages,
		Chats:          make([]catchUpChat, 0, len(inbox.Chats)),
		More:           inbox.UnreadChats > len(inbox.Chats),
		Source:         catchUpSource{s.inboxSource(), s.when(newest), messageAge(now, newest)},
	}
	for _, c := range inbox.Chats {
		latest := compactCatchUpMessage(views[0], downloads)
		item := catchUpChat{
			ChatID:         c.ID,
			Name:           c.Name,
			Kind:           c.Kind,
			Unread:         c.Unread,
			RecentUnread:   c.Recent,
			AwaitingReply:  true,
			LastActivity:   latest.Time,
			LastActivityMS: latest.TS,
			Latest:         latest,
		}
		if c.Recent > 0 {
			item.Preview = make([]catchUpMessage, 0, len(c.Preview))
			for i := len(c.Preview) - 1; i > 0; i-- {
				item.Preview = append(item.Preview, compactCatchUpMessage(views[i], downloads))
			}
			item.Preview = append(item.Preview, latest)
		}
		views = views[len(c.Preview):]
		out.Chats = append(out.Chats, item)
	}
	return textResult(renderCatchUp(out)), out, nil
}

func compactCatchUpMessage(v messageRef, downloads map[store.MessageKey]store.MediaDownload) catchUpMessage {
	var summary string
	if messageHasMedia(v.Kind) {
		kinds := make(map[string]int)
		for _, a := range v.Attachments {
			kind := a.Kind
			if kind == "" || kind == "media" {
				kind = mediaKindFromMime(a.Mime)
			}
			if kind == "photo" {
				kind = "image"
			}
			kinds[kind]++
		}
		parts := make([]string, 0, len(kinds))
		for kind := range kinds {
			parts = append(parts, kind)
		}
		sort.Strings(parts)
		for i, kind := range parts {
			plural := kind + "s"
			switch kind {
			case "audio":
				plural = "audio clips"
			case "media":
				plural = "media items"
			}
			parts[i] = count(kinds[kind], kind, plural)
		}
		if len(parts) == 0 {
			parts = append(parts, v.Kind)
			if v.Kind == "photo" {
				parts[0] = "image"
			}
		} else if len(v.Attachments) == 1 {
			parts[0] = strings.TrimPrefix(parts[0], "1 ")
		}
		summary = strings.Join(parts, ", ")
		if len(v.Attachments) > 0 {
			if d, ok := downloads[store.MessageKey{ChatID: v.ChatID, MessageID: v.ID}]; ok && d.State != store.DownloadDone {
				summary += "; download incomplete"
			}
		}
		summary = "[" + summary + "]"
	}
	v.Attachments, v.MediaNote = nil, ""
	return catchUpMessage{messageRef: v, MediaSummary: summary}
}

func (m catchUpMessage) snippet() string {
	if m.MediaSummary == "" {
		return displaySnippet(m.messageRef)
	}
	extra := mediaTextSuffix(m.messageRef)
	if m.Text == "" {
		return m.MediaSummary + extra
	}
	return m.MediaSummary + " " + displaySnippet(m.messageRef)
}

func renderCatchUp(out catchUpOutput) string {
	var b strings.Builder
	if out.UnreadChats == 0 {
		b.WriteString("No unread conversations in the local archive.")
	} else {
		fmt.Fprintf(&b, "%s, %s waiting.",
			count(out.UnreadChats, "unread chat", "unread chats"),
			count(out.UnreadMessages, "message", "messages"))
	}
	if out.RecentChats > 0 {
		fmt.Fprintf(&b, "\n\nRecent unread (since %s): %s in %s.",
			out.Since, count(out.RecentMessages, "message", "messages"), count(out.RecentChats, "chat", "chats"))
		for _, c := range out.Chats {
			if c.RecentUnread == 0 {
				break
			}
			fmt.Fprintf(&b, "\n\n- %s  %s  %s  unread=%d  awaiting reply  last=%s",
				c.ChatID, displayName(c.Name), c.Kind, c.Unread, c.LastActivity)
			if older := c.Unread - c.RecentUnread; older > 0 {
				fmt.Fprintf(&b, "  (%d older)", older)
			}
			if hidden := c.RecentUnread - len(c.Preview); hidden > 0 {
				fmt.Fprintf(&b, "\n  … %s in this window", count(hidden, "earlier message", "earlier messages"))
			}
			for _, m := range c.Preview {
				fmt.Fprintf(&b, "\n  %s: %s%s  (id %s)", senderLabel(m.messageRef), m.snippet(), intentNote(m.Intent), m.ID)
			}
		}
	}
	if older := out.UnreadMessages - out.RecentMessages; older > 0 {
		fmt.Fprintf(&b, "\n\nOlder unread (before %s): %s, including %s with only older messages.",
			out.Since, count(older, "message", "messages"), count(out.UnreadChats-out.RecentChats, "chat", "chats"))
		for _, c := range out.Chats {
			if c.RecentUnread == 0 {
				fmt.Fprintf(&b, "\n- %s  %s  %s  unread=%d  awaiting reply  last=%s — %s: %s  (id %s)",
					c.ChatID, displayName(c.Name), c.Kind, c.Unread, c.LastActivity, senderLabel(c.Latest.messageRef), c.Latest.snippet(), c.Latest.ID)
			}
		}
	}
	if out.More {
		fmt.Fprintf(&b, "\n\nShowing %d of %d unread chats.", len(out.Chats), out.UnreadChats)
		if len(out.Chats) < catchUpMaxChats {
			fmt.Fprintf(&b, " Raise limit (max %d) to see more.", catchUpMaxChats)
		} else {
			b.WriteString(" To browse more, page with list_chats filter=unread, which also includes chats you last replied to.")
		}
	}
	b.WriteString("\n\nSource: local archive.")
	if out.Source.NewestMessage != "" {
		fmt.Fprintf(&b, " Newest stored message: %s (%s).", out.Source.NewestMessage, out.Source.NewestAge)
	}
	if out.Source.LiveState == "not configured" {
		b.WriteString(" Live connection status unavailable here.")
	} else {
		fmt.Fprintf(&b, " Messenger live %s.", out.Source.LiveState)
	}
	if out.Source.LastSync != "" {
		fmt.Fprintf(&b, " Last live data recorded: %s.", out.Source.LastSync)
	}
	for _, note := range out.Source.Missing {
		b.WriteString(" " + note)
	}
	return b.String()
}

type listChatsInput struct {
	Filter     string `json:"filter,omitempty" jsonschema:"What to list: all, unread, groups, or individual. Default all. Combined with label and contact_tag, every one must match."`
	Label      string `json:"label,omitempty" jsonschema:"Only conversations with this local chat tag. Spaces become hyphens. Combined with filter and contact_tag, every one must match."`
	ContactTag string `json:"contact_tag,omitempty" jsonschema:"Only conversations involving a person with this contact tag. Lowercased. Combined with filter and label, every one must match."`
	Tag        string `json:"tag,omitempty" jsonschema:"Alias for contact_tag (leading # optional)."`
	Limit      int    `json:"limit,omitempty" jsonschema:"How many conversations to return, 1-50. Default 20."`
	Cursor     string `json:"cursor,omitempty" jsonschema:"Cursor from a previous list_chats result. Omit for the newest conversations."`
}

type chatItem struct {
	ChatID         string   `json:"chat_id"`
	Name           string   `json:"name"`
	Kind           string   `json:"kind"`
	Unread         int      `json:"unread"`
	Encrypted      bool     `json:"encrypted,omitempty"`
	LastActivity   string   `json:"last_activity"`
	LastActivityMS int64    `json:"last_activity_ms"`
	Snippet        string   `json:"snippet,omitempty"`
	Intent         string   `json:"intent,omitempty"`
	Labels         []string `json:"labels,omitempty"`
}

type listChatsOutput struct {
	Chats      []chatItem `json:"chats"`
	NextCursor string     `json:"next_cursor,omitempty"`
	ContactTag string     `json:"contact_tag,omitempty"`
}

func (s *server) listChats(ctx context.Context, _ *mcp.CallToolRequest, in listChatsInput) (*mcp.CallToolResult, listChatsOutput, error) {
	filter := strings.TrimSpace(in.Filter)
	if filter == "" {
		filter = "all"
	}
	switch filter {
	case "all", "unread", "groups", "individual":
	default:
		return nil, listChatsOutput{}, fmt.Errorf("filter %q: use all, unread, groups, or individual", in.Filter)
	}
	after := store.ChatCursor{}
	if in.Cursor != "" {
		ts, id, err := decodeCursor(in.Cursor)
		if err != nil {
			return nil, listChatsOutput{}, err
		}
		after = store.ChatCursor{LastActivity: ts, ID: id}
	}

	rawTag := strings.TrimPrefix(strings.TrimSpace(in.ContactTag), "#")
	rawAlias := strings.TrimPrefix(strings.TrimSpace(in.Tag), "#")
	if rawTag != "" && rawAlias != "" && !strings.EqualFold(rawTag, rawAlias) {
		return nil, listChatsOutput{}, fmt.Errorf("contact_tag and tag name the same thing and differ; pass only one")
	}
	if rawTag == "" {
		rawTag = rawAlias
	}
	contactTag, err := optionalContactTag(rawTag)
	if err != nil {
		return nil, listChatsOutput{}, err
	}
	limit := clampInt(in.Limit, 20, 50)
	chats, err := s.store.QueryChats(ctx, store.ChatQuery{
		Filter: filter, Label: in.Label, ContactTag: contactTag, After: after, Limit: limit + 1,
	})
	if err != nil {
		return nil, listChatsOutput{}, fmt.Errorf("read chats: %w", err)
	}
	out := listChatsOutput{Chats: make([]chatItem, 0, limit), ContactTag: contactTag}
	if len(chats) > limit {
		last := chats[limit-1]
		out.NextCursor = encodeCursor(last.LastActivity, last.ID)
		chats = chats[:limit]
	}
	for _, c := range chats {
		snippet, _ := clip(oneLine(c.Snippet), snippetRunes)
		out.Chats = append(out.Chats, chatItem{
			ChatID:         c.ID,
			Name:           c.Name,
			Kind:           c.Kind,
			Unread:         c.UnreadMessages,
			Encrypted:      c.Encrypted,
			LastActivity:   s.when(c.LastActivity),
			LastActivityMS: c.LastActivity,
			Snippet:        snippet,
			Intent:         c.LatestIntent,
			Labels:         c.Labels,
		})
	}
	return textResult(renderChats(out)), out, nil
}

func renderChats(out listChatsOutput) string {
	if len(out.Chats) == 0 {
		if out.ContactTag != "" {
			return fmt.Sprintf("No conversations for contact tag %s.", out.ContactTag)
		}
		return "No conversations."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s, newest first.", count(len(out.Chats), "chat", "chats"))
	if out.ContactTag != "" {
		fmt.Fprintf(&b, " contact tag: %s.", out.ContactTag)
	}
	for _, c := range out.Chats {
		fmt.Fprintf(&b, "\n\n- %s  %s  %s", c.ChatID, displayName(c.Name), c.Kind)
		if c.Unread > 0 {
			fmt.Fprintf(&b, "  unread=%d", c.Unread)
		}
		if c.Encrypted {
			b.WriteString("  encrypted")
		}
		if len(c.Labels) > 0 {
			fmt.Fprintf(&b, "  labels=%s", strings.Join(c.Labels, ","))
		}
		if c.LastActivity != "" {
			fmt.Fprintf(&b, "  last=%s", c.LastActivity)
		}
		if c.Snippet != "" {
			fmt.Fprintf(&b, "\n  %s%s", c.Snippet, intentNote(c.Intent))
		} else if note := intentNote(c.Intent); note != "" {
			fmt.Fprintf(&b, "\n  %s", strings.TrimSpace(note))
		}
	}
	if out.NextCursor != "" {
		fmt.Fprintf(&b, "\n\nOlder chats: cursor=%s", out.NextCursor)
	}
	return b.String()
}
