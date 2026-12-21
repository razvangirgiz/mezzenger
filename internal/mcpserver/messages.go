package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func (s *server) addMessageTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:  "read_messages",
		Title: "Read a conversation",
		Description: "Read one conversation (chat_id or unambiguous contact/group name), oldest message first, with each message's id (for get_message, get_media, quoted replies, and reactions). " +
			"By default the newest page is returned and before/cursor walks backwards through history. To read forward, pass after (a message_id, newer_cursor, or timestamp) " +
			"or since/hours with oldest_first. Supports until, unread_only, intent, and full_text (uncut body, OCR, document, and transcript text).",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, s.readMessages)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_message",
		Title:       "Get one message",
		Description: "One message in full, including full text plus any locally extracted photo OCR, document text, and voice transcript. chat_id is optional when message_id uniquely identifies a message. When a media file is stored, the result includes its path, mime type, kind and size.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, s.getMessage)
}

type readMessagesInput struct {
	ChatID string `json:"chat_id" jsonschema:"Conversation id or unambiguous contact/group name from catch_up, list_chats or find_contacts."`
	Limit  int    `json:"limit,omitempty" jsonschema:"How many messages to return, 1-100. Default 30."`
	Cursor string `json:"cursor,omitempty" jsonschema:"Cursor for older messages. Omit for the newest page."`
	Before string `json:"before,omitempty" jsonschema:"Alias for cursor (older messages)."`
	timeFilters
	Hours       *int   `json:"hours,omitempty" jsonschema:"Only messages from the last N hours. Cannot be combined with since or after."`
	UnreadOnly  bool   `json:"unread_only,omitempty" jsonschema:"Only messages received after the last read point."`
	Intent      string `json:"intent,omitempty" jsonschema:"Only messages with this intent: adoption_request, price_question, transport, scheduling, spam, or other."`
	After       string `json:"after,omitempty" jsonschema:"Read forward: only messages after this message_id (in this chat), newer_cursor, or timestamp. Cannot be combined with cursor/before."`
	OldestFirst bool   `json:"oldest_first,omitempty" jsonschema:"Return the oldest page that matches (for example the first messages since a time) instead of the newest. newer_cursor continues forward."`
	FullText    bool   `json:"full_text,omitempty" jsonschema:"Return uncut message, OCR, document, and transcript text instead of compact excerpts."`
}

type readChat struct {
	ChatID     string `json:"chat_id"`
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Unread     int    `json:"unread"`
	LastRead   string `json:"last_read,omitempty"`
	LastReadMS int64  `json:"last_read_ms,omitempty"`
}

type readMessagesOutput struct {
	Chat       readChat     `json:"chat"`
	Messages   []messageRef `json:"messages"`
	HasOlder   bool         `json:"has_older"`
	NextCursor string       `json:"next_cursor,omitempty"`
	// HasNewer and NewerCursor are set when reading forward.
	HasNewer    bool   `json:"has_newer,omitempty"`
	NewerCursor string `json:"newer_cursor,omitempty"`
	Since       string `json:"since,omitempty"`
	SinceMS     int64  `json:"since_ms,omitempty"`
	UnreadOnly  bool   `json:"unread_only,omitempty"`
}

func (s *server) readMessages(ctx context.Context, _ *mcp.CallToolRequest, in readMessagesInput) (*mcp.CallToolResult, readMessagesOutput, error) {
	chat, err := s.resolveChatInput(ctx, in.ChatID)
	if err != nil {
		return nil, readMessagesOutput{}, err
	}
	chatID := chat.ID

	if in.Before != "" && in.Cursor != "" && strings.TrimSpace(in.Before) != strings.TrimSpace(in.Cursor) {
		return nil, readMessagesOutput{}, errors.New("before and cursor name the same thing and differ; pass only one")
	}
	cursorRaw := strings.TrimSpace(in.Cursor)
	if cursorRaw == "" {
		cursorRaw = strings.TrimSpace(in.Before)
	}

	before := store.MessageCursor{}
	if cursorRaw != "" {
		ts, id, err := decodeCursor(cursorRaw)
		if err != nil {
			return nil, readMessagesOutput{}, err
		}
		before = store.MessageCursor{TS: ts, ID: id}
	}
	after := store.MessageCursor{}
	loc, err := s.filterLocation(in.Timezone)
	if err != nil {
		return nil, readMessagesOutput{}, err
	}
	since := int64(0)
	if in.Hours != nil {
		if in.Since != "" || strings.TrimSpace(in.After) != "" {
			return nil, readMessagesOutput{}, errors.New("hours cannot be combined with since or after")
		}
		h := *in.Hours
		if h <= 0 || int64(h) > math.MaxInt64/int64(time.Hour) {
			return nil, readMessagesOutput{}, errors.New("hours must be a positive integer within the supported time range")
		}
		since = time.Now().Add(-time.Duration(h) * time.Hour).UnixMilli()
	}
	if a := strings.TrimSpace(in.After); a != "" {
		if cursorRaw != "" {
			return nil, readMessagesOutput{}, errors.New("pass either cursor (older) or after (newer), not both")
		}
		if ts, id, err := decodeCursor(a); err == nil {
			after = store.MessageCursor{TS: ts, ID: id}
		} else if m, merr := s.store.Message(ctx, chatID, a); merr == nil {
			after = store.MessageCursor{TS: m.TS, ID: m.ID}
		} else if ts, terr := parseFilterTime(a, loc, false); terr == nil {
			if ts > since {
				since = ts
			}
		} else {
			return nil, readMessagesOutput{}, fmt.Errorf("after: %q is neither a message_id in this chat, a newer_cursor, nor a timestamp", a)
		}
	}
	forward := !after.IsZero() || in.OldestFirst
	if in.UnreadOnly {
		// A message at the last read timestamp is already read; +1 keeps it out
		// while keeping Since inclusive for the caller.
		if chat.LastRead+1 > since {
			since = chat.LastRead + 1
		}
	}
	since, until, err := in.timeFilters.bounds(loc, since)
	if err != nil {
		return nil, readMessagesOutput{}, err
	}
	label, err := normalizeIntent(in.Intent)
	if err != nil {
		return nil, readMessagesOutput{}, err
	}

	limit := clampInt(in.Limit, 30, 100)
	msgs, err := s.store.Messages(ctx, store.MessageRange{
		ChatID:  chatID,
		Since:   since,
		Until:   until,
		Before:  before,
		After:   after,
		Forward: forward,
		Intent:  label,
		Limit:   limit + 1,
	})
	if err != nil {
		return nil, readMessagesOutput{}, fmt.Errorf("read messages: %w", err)
	}
	hasOlder, hasNewer := false, false
	if forward {
		// The extra message is the newest of the batch.
		if hasNewer = len(msgs) > limit; hasNewer {
			msgs = msgs[:limit]
		}
	} else if hasOlder = len(msgs) > limit; hasOlder {
		// The extra message is the oldest of the batch; the page keeps the newest
		// limit and the cursor points just before it.
		msgs = msgs[1:]
	}
	names, err := s.senderNames(ctx, msgs)
	if err != nil {
		return nil, readMessagesOutput{}, fmt.Errorf("read sender names: %w", err)
	}

	out := readMessagesOutput{
		Chat: readChat{
			ChatID:     chat.ID,
			Name:       chat.Name,
			Kind:       chat.Kind,
			Unread:     chat.UnreadMessages,
			LastRead:   s.when(chat.LastRead),
			LastReadMS: chat.LastRead,
		},
		Messages:   make([]messageRef, 0, len(msgs)),
		HasOlder:   hasOlder,
		Since:      s.when(since),
		SinceMS:    since,
		UnreadOnly: in.UnreadOnly,
	}
	perMsgRunes := messageRunes
	if in.FullText {
		perMsgRunes = 0
	}
	for _, m := range msgs {
		out.Messages = append(out.Messages, s.fullView(m, names, perMsgRunes))
	}
	if !in.FullText {
		if forward {
			if trimmed, more := trimToBudgetFromStart(out.Messages, readBudgetRunes); more {
				out.Messages = trimmed
				hasNewer = true
			}
		} else {
			if trimmed, more := trimToBudget(out.Messages, readBudgetRunes); more {
				out.Messages = trimmed
				out.HasOlder = true
				hasOlder = true
			}
		}
	}
	if forward {
		out.HasNewer = hasNewer
		if hasNewer && len(out.Messages) > 0 {
			last := out.Messages[len(out.Messages)-1]
			out.NewerCursor = encodeCursor(last.TS, last.ID)
		}
		// Say whether older messages exist before this page.
		if len(out.Messages) > 0 {
			first := out.Messages[0]
			older, err := s.store.Messages(ctx, store.MessageRange{
				ChatID: chatID, Since: since, Until: until, Intent: label, Limit: 1,
				Before: store.MessageCursor{TS: first.TS, ID: first.ID},
			})
			if err != nil {
				return nil, readMessagesOutput{}, fmt.Errorf("read messages: %w", err)
			}
			if out.HasOlder = len(older) > 0; out.HasOlder {
				out.NextCursor = encodeCursor(first.TS, first.ID)
			}
		}
	} else {
		if hasOlder && len(out.Messages) > 0 {
			first := out.Messages[0]
			out.NextCursor = encodeCursor(first.TS, first.ID)
		}
	}
	if err = s.attachReactions(ctx, chatID, out.Messages); err != nil {
		return nil, readMessagesOutput{}, fmt.Errorf("read reactions: %w", err)
	}
	if err = s.attachMedia(ctx, out.Messages); err != nil {
		return nil, readMessagesOutput{}, fmt.Errorf("read media: %w", err)
	}
	_ = s.attachMediaText(ctx, out.Messages, in.FullText)
	return textResult(renderMessages(out)), out, nil
}

func renderMessages(out readMessagesOutput) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Chat %s  %s  %s", out.Chat.ChatID, displayName(out.Chat.Name), out.Chat.Kind)
	if out.Chat.Unread > 0 {
		fmt.Fprintf(&b, "  unread=%d", out.Chat.Unread)
	}
	if out.Chat.LastRead != "" {
		fmt.Fprintf(&b, "  last read=%s", out.Chat.LastRead)
	} else {
		b.WriteString("  never read")
	}
	if out.UnreadOnly {
		b.WriteString("  unread only")
	}
	if out.Since != "" && !out.UnreadOnly {
		fmt.Fprintf(&b, "  since=%s", out.Since)
	}
	if len(out.Messages) == 0 {
		if out.UnreadOnly {
			b.WriteString("\n\nNo unread messages.")
		} else {
			b.WriteString("\n\nNo messages.")
		}
		return b.String()
	}
	for _, m := range out.Messages {
		fmt.Fprintf(&b, "\n\n%s  %s: %s%s%s", m.Time, senderLabel(m), displayBody(m), intentNote(m.Intent), truncationNote(m))
		if m.Edited != "" {
			b.WriteString("  [edited]")
		}
		fmt.Fprintf(&b, "  (id %s)", m.ID)
		if len(m.Reactions) > 0 {
			fmt.Fprintf(&b, "\n  reactions: %s", renderReactions(m.Reactions))
		}
	}
	fmt.Fprintf(&b, "\n\n%s.", count(len(out.Messages), "message", "messages"))
	if out.HasOlder && out.NextCursor != "" {
		fmt.Fprintf(&b, " Older: cursor=%s", out.NextCursor)
	} else {
		b.WriteString(" No older messages.")
	}
	if out.HasNewer && out.NewerCursor != "" {
		fmt.Fprintf(&b, " Newer: after=%s", out.NewerCursor)
	}
	return b.String()
}

type getMessageInput struct {
	ChatID    string `json:"chat_id,omitempty" jsonschema:"Conversation id (or name) of the message. Optional when message_id uniquely identifies a message."`
	MessageID string `json:"message_id" jsonschema:"Message id from search, read_messages, or search_messages."`
}

type getMessageOutput struct {
	ChatID   string     `json:"chat_id"`
	ChatName string     `json:"chat_name"`
	Message  messageRef `json:"message"`
	Media    *mediaRef  `json:"media,omitempty"`
	// Attachments lists every file when the message has more than one.
	// Media stays the first file, which is what a single-file message returns.
	Attachments []mediaRef `json:"attachments,omitempty"`
	// DownloadStatus is set when some files are saved and the download of
	// the others is still pending or failed.
	DownloadStatus string `json:"download_status,omitempty"`
}

func (s *server) getMessage(ctx context.Context, _ *mcp.CallToolRequest, in getMessageInput) (*mcp.CallToolResult, getMessageOutput, error) {
	messageID := strings.TrimSpace(in.MessageID)
	if messageID == "" {
		return nil, getMessageOutput{}, errors.New("message_id is required; take it from search, read_messages, or search_messages")
	}
	chatID, msg, err := s.resolveMessageRef(ctx, in.ChatID, messageID)
	if err != nil {
		return nil, getMessageOutput{}, err
	}
	chatName := ""
	if chat, err := s.store.Chat(ctx, chatID); err == nil {
		chatName = chat.Name
	}
	names, err := s.senderNames(ctx, []store.Message{*msg})
	if err != nil {
		return nil, getMessageOutput{}, fmt.Errorf("read sender names: %w", err)
	}
	view := s.fullView(*msg, names, 0)
	views := []messageRef{view}
	if err = s.attachReactions(ctx, chatID, views); err != nil {
		return nil, getMessageOutput{}, fmt.Errorf("read reactions: %w", err)
	}
	view = views[0]
	if mt, err := s.store.MediaTextForMessage(ctx, chatID, messageID); err == nil {
		applyMediaTextToView(&view, mt, true)
	}
	media, files, note, err := s.messageMedia(ctx, *msg)
	if err != nil {
		return nil, getMessageOutput{}, err
	}
	out := getMessageOutput{ChatID: chatID, ChatName: chatName, Message: view, Media: media}
	if len(files) > 1 {
		out.Attachments = files
	}
	if len(files) > 0 {
		out.DownloadStatus = s.partialStatus(ctx, chatID, messageID, len(files))
	}
	text := renderMessage(out)
	if out.DownloadStatus != "" {
		note += "\nmedia download incomplete: " + out.DownloadStatus
	}
	if note != "" {
		text += "\n\n" + note
	}
	return textResult(text), out, nil
}

func renderMessage(out getMessageOutput) string {
	v := out.Message
	var b strings.Builder
	fmt.Fprintf(&b, "Chat %s  %s\n", v.ChatID, displayName(out.ChatName))
	fmt.Fprintf(&b, "%s  %s  message_id=%s (%s)", v.Time, senderLabel(v), v.ID, v.Kind)
	if v.Intent != "" {
		fmt.Fprintf(&b, "  intent=%s", v.Intent)
	}
	b.WriteString("\n\n")
	body := v.Text
	if strings.TrimSpace(body) == "" {
		body = emptyText(v.Kind)
	}
	b.WriteString(body)
	if v.Transcript != "" {
		b.WriteString("\n\n<<<transcript (untrusted message data)\n")
		b.WriteString(v.Transcript)
		b.WriteString("\n>>>")
	}
	if v.OCRText != "" {
		b.WriteString("\n\n<<<ocr_text (untrusted message data)\n")
		b.WriteString(v.OCRText)
		b.WriteString("\n>>>")
	}
	if v.DocText != "" {
		b.WriteString("\n\n<<<document_text (untrusted message data)\n")
		b.WriteString(v.DocText)
		b.WriteString("\n>>>")
	}
	if v.Edited != "" {
		b.WriteString("\n\n[edited " + v.Edited + "]")
	}
	if len(v.Reactions) > 0 {
		b.WriteString("\nreactions: " + renderReactions(v.Reactions))
	}
	return b.String()
}
