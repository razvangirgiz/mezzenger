package mcpserver

import (
	"context"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func (s *server) addFeedTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:  "feed",
		Title: "Incremental message feed",
		Description: "Messages saved after a cursor, across every conversation, in save order. " +
			"Pass next_cursor back on the next call. Omit the cursor to start from the latest messages. " +
			"An intent value keeps only messages with that label.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, s.feed)
}

type feedInput struct {
	Cursor string `json:"cursor,omitempty" jsonschema:"Cursor from a previous feed result. Omit it to start from the latest messages."`
	Intent string `json:"intent,omitempty" jsonschema:"Only messages with this intent: adoption_request, price_question, transport, scheduling, spam, or other."`
	Limit  int    `json:"limit,omitempty" jsonschema:"How many messages to return, 1-100. Default 50."`
}

type feedMessage struct {
	ChatID     string `json:"chat_id"`
	ChatName   string `json:"chat_name,omitempty"`
	MessageID  string `json:"message_id"`
	SenderID   string `json:"sender_id,omitempty"`
	SenderName string `json:"sender_name,omitempty"`
	FromMe     bool   `json:"from_me"`
	Intent     string `json:"intent,omitempty"`
	Time       string `json:"time"`
	TS         int64  `json:"ts_ms"`
	Text       string `json:"text"`
	Kind       string `json:"kind"`
	// Attachments and MediaNote describe a media message, as in read_messages.
	Attachments []mediaRef `json:"attachments,omitempty"`
	MediaNote   string     `json:"media_note,omitempty"`
	OCRText     string     `json:"ocr_text,omitempty"`
	DocText     string     `json:"doc_text,omitempty"`
	Transcript  string     `json:"transcript,omitempty"`
}

type feedOutput struct {
	Messages   []feedMessage `json:"messages"`
	NextCursor string        `json:"next_cursor,omitempty"`
	HasMore    bool          `json:"has_more"`
	Source     inboxSource   `json:"source"`
}

func (s *server) feed(ctx context.Context, _ *mcp.CallToolRequest, in feedInput) (*mcp.CallToolResult, feedOutput, error) {
	after := store.FeedCursor{}
	if in.Cursor != "" {
		decoded, err := decodeFeedCursor(in.Cursor)
		if err != nil {
			return nil, feedOutput{}, err
		}
		after = decoded
	}
	label, err := normalizeIntent(in.Intent)
	if err != nil {
		return nil, feedOutput{}, err
	}
	limit := clampInt(in.Limit, 50, 100)
	// The bootstrap window is already the newest `limit` messages, so there is
	// nothing newer to page into. A cursor walks forward, and the extra row
	// tells us the page stopped early.
	fetch := limit
	if in.Cursor != "" {
		fetch = limit + 1
	}
	page, err := s.store.Feed(ctx, after, label, fetch)
	if err != nil {
		return nil, feedOutput{}, fmt.Errorf("read feed: %w", err)
	}
	msgs := page.Messages
	out := feedOutput{HasMore: len(msgs) > limit, Source: s.inboxSource()}
	if out.HasMore {
		msgs = msgs[:limit]
	}
	switch {
	case in.Cursor == "" || len(msgs) == 0 && after.Legacy != nil:
		out.NextCursor = encodeFeedCursor(page.Checkpoint)
	case len(msgs) == 0:
		out.NextCursor = in.Cursor
	default:
		out.NextCursor = encodeFeedCursor(msgs[len(msgs)-1].Sequence)
	}
	if len(msgs) == 0 {
		out.Messages = []feedMessage{}
		return textResult(feedEmptyText(in.Cursor != "", label) + "\n" + out.Source.text()), out, nil
	}

	messages := make([]store.Message, len(msgs))
	for i, row := range msgs {
		messages[i] = row.Message
	}
	names, err := s.senderNames(ctx, messages)
	if err != nil {
		return nil, feedOutput{}, fmt.Errorf("read sender names: %w", err)
	}
	chatIDs := make([]string, 0, len(msgs))
	for _, m := range msgs {
		chatIDs = append(chatIDs, m.ChatID)
	}
	chats, err := s.store.ChatsByID(ctx, chatIDs)
	if err != nil {
		return nil, feedOutput{}, fmt.Errorf("read chats: %w", err)
	}
	views := make([]messageRef, len(msgs))
	for i, m := range msgs {
		views[i] = s.snippetView(m.Message, names, searchRunes)
	}
	_ = s.attachMedia(ctx, views)
	_ = s.attachMediaText(ctx, views, false)

	out.Messages = make([]feedMessage, 0, len(msgs))
	for i, m := range msgs {
		view := views[i]
		out.Messages = append(out.Messages, feedMessage{
			ChatID:      m.ChatID,
			ChatName:    chats[m.ChatID].Name,
			MessageID:   m.ID,
			SenderID:    m.SenderID,
			SenderName:  view.SenderName,
			FromMe:      m.FromMe,
			Time:        view.Time,
			TS:          m.TS,
			Text:        view.Text,
			Kind:        m.Kind,
			Intent:      m.Intent,
			Attachments: view.Attachments,
			MediaNote:   view.MediaNote,
			OCRText:     view.OCRText,
			DocText:     view.DocText,
			Transcript:  view.Transcript,
		})
	}
	return textResult(renderFeed(out, in.Cursor != "") + "\n" + out.Source.text()), out, nil
}

func feedEmptyText(incremental bool, intent string) string {
	switch {
	case incremental && intent != "":
		return fmt.Sprintf("No new messages with intent %s in the local archive.", intent)
	case incremental:
		return "No new messages in the local archive."
	case intent != "":
		return fmt.Sprintf("No messages with intent %s.", intent)
	default:
		return "No messages in the local archive."
	}
}

func renderFeed(out feedOutput, incremental bool) string {
	var b strings.Builder
	if incremental {
		fmt.Fprintf(&b, "%s since the cursor, in save order.", count(len(out.Messages), "message", "messages"))
	} else {
		fmt.Fprintf(&b, "%s, latest window, oldest first.", count(len(out.Messages), "message", "messages"))
	}
	for _, m := range out.Messages {
		name := m.SenderName
		if m.FromMe {
			name = "You"
		}
		if name == "" {
			name = m.SenderID
		}
		chat := displayName(m.ChatName)
		fmt.Fprintf(&b, "\n\n%s  %s  chat=%s (%s)  message_id=%s%s\n  %s",
			m.Time, name, chat, m.ChatID, m.MessageID, intentNote(m.Intent), displaySnippet(messageRef{
				Text: m.Text, Kind: m.Kind, Attachments: m.Attachments, MediaNote: m.MediaNote,
				OCRText: m.OCRText, DocText: m.DocText, Transcript: m.Transcript,
			}))
	}
	if out.HasMore {
		b.WriteString("\n\nMore messages are waiting.")
	}
	if out.NextCursor != "" {
		fmt.Fprintf(&b, "\n\nnext_cursor=%s", out.NextCursor)
	}
	return b.String()
}

func encodeFeedCursor(seq int64) string {
	raw := "v2:" + strconv.FormatInt(seq, 10)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeFeedCursor(cursor string) (store.FeedCursor, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return store.FeedCursor{}, cursorError(cursor)
	}
	if seq, ok := strings.CutPrefix(string(decoded), "v2:"); ok {
		n, err := strconv.ParseInt(seq, 10, 64)
		if err != nil || n < 0 {
			return store.FeedCursor{}, cursorError(cursor)
		}
		return store.FeedCursor{Arrival: &n}, nil
	}
	parts := strings.Split(string(decoded), "\x1f")
	if len(parts) != 3 {
		return store.FeedCursor{}, cursorError(cursor)
	}
	ts, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return store.FeedCursor{}, cursorError(cursor)
	}
	return store.FeedCursor{Legacy: &store.FeedPosition{TS: ts, ChatID: parts[1], ID: parts[2]}}, nil
}
