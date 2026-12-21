package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/intent"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

// Snippet and body limits. Text is cut in runes, never in bytes.
const (
	snippetRunes = 160
	searchRunes  = 300
	messageRunes = 1200
	// readBudgetRunes bounds one page of a conversation, so a run of long
	// messages cannot flood the agent. Older messages stay behind the cursor.
	readBudgetRunes = 12000
)

// messageRef is the shared shape of a message in every tool result.
type messageRef struct {
	ID         string        `json:"id"`
	ChatID     string        `json:"chat_id"`
	SenderID   string        `json:"sender_id"`
	SenderName string        `json:"sender_name,omitempty"`
	FromMe     bool          `json:"from_me"`
	Time       string        `json:"time"`
	TS         int64         `json:"ts_ms"`
	Text       string        `json:"text"`
	Kind       string        `json:"kind"`
	Intent     string        `json:"intent,omitempty"`
	Truncated  bool          `json:"truncated,omitempty"`
	FullLength int           `json:"full_length,omitempty"`
	Edited     string        `json:"edited,omitempty"`
	EditedMS   int64         `json:"edited_ms,omitempty"`
	Reactions  []reactionRef `json:"reactions,omitempty"`
	// Attachments are the stored files of a media message: type, mime,
	// filename, size, pixel size for images, and the local path. The
	// message text is the caption. MediaNote says why a media message has
	// no file, for example an archive export that did not include it.
	Attachments []mediaRef `json:"attachments,omitempty"`
	MediaNote   string     `json:"media_note,omitempty"`
	// OCRText, DocText, and Transcript carry locally extracted media text
	// (compact single-line excerpts in list views, full text in get_message / full_text).
	OCRText    string `json:"ocr_text,omitempty"`
	DocText    string `json:"doc_text,omitempty"`
	Transcript string `json:"transcript,omitempty"`
}

type reactionRef struct {
	Emoji      string `json:"emoji"`
	SenderID   string `json:"sender_id"`
	SenderName string `json:"sender_name,omitempty"`
	Time       string `json:"time,omitempty"`
	TS         int64  `json:"ts_ms,omitempty"`
}

func (s *server) when(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).In(s.loc).Format(time.RFC3339)
}

// messageAge is how long ago a stored timestamp is, in coarse units an assistant
// can quote without doing the arithmetic. A timestamp in the future is clock skew.
func messageAge(now time.Time, ms int64) string {
	if ms <= 0 {
		return ""
	}
	d := now.Sub(time.UnixMilli(ms))
	switch {
	case d < 0:
		return "in the future"
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return count(int(d/time.Minute), "minute", "minutes") + " ago"
	case d < 24*time.Hour:
		return count(int(d/time.Hour), "hour", "hours") + " ago"
	default:
		return count(int(d/(24*time.Hour)), "day", "days") + " ago"
	}
}

// textResult returns the human-readable half of a tool result. The structured
// half is filled by the SDK from the handler's output value.
func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

func displayName(name string) string {
	if strings.TrimSpace(name) == "" {
		return "(unnamed)"
	}
	return name
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func clip(s string, max int) (string, bool) {
	if utf8.RuneCountInString(s) <= max {
		return s, false
	}
	return string([]rune(s)[:max]), true
}

func emptyText(kind string) string {
	if kind == "" || kind == "text" {
		return "(empty message)"
	}
	return "[" + kind + "]"
}

// count formats a number with the right noun, so results do not say "1 matches".
func count(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%d %s", n, many)
}

func senderLabel(v messageRef) string {
	switch {
	case v.Kind == "system":
		// "X added Y", "You pinned a message": an event, not a person speaking.
		return "[group event]"
	case v.FromMe:
		return "You"
	case v.SenderName != "":
		return v.SenderName
	case v.SenderID != "":
		return v.SenderID
	}
	return "unknown"
}

func formatBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

func (s *server) baseView(m store.Message, names map[string]string) messageRef {
	v := messageRef{
		ID:       m.ID,
		ChatID:   m.ChatID,
		SenderID: m.SenderID,
		FromMe:   m.FromMe,
		Time:     s.when(m.TS),
		TS:       m.TS,
		Text:     m.Text,
		Kind:     m.Kind,
		Intent:   m.Intent,
	}
	if !m.FromMe {
		v.SenderName = names[m.SenderID]
	}
	if m.EditedTS > 0 {
		v.EditedMS = m.EditedTS
		v.Edited = s.when(m.EditedTS)
	}
	return v
}

// snippetView collapses whitespace, for one-line previews in lists.
func (s *server) snippetView(m store.Message, names map[string]string, max int) messageRef {
	v := s.baseView(m, names)
	text, truncated := clip(oneLine(m.Text), max)
	v.Text = text
	if truncated {
		v.Truncated = true
		v.FullLength = utf8.RuneCountInString(m.Text)
	}
	return v
}

// fullView keeps the message layout and cuts only at max runes when max > 0.
func (s *server) fullView(m store.Message, names map[string]string, max int) messageRef {
	v := s.baseView(m, names)
	if max > 0 {
		if text, truncated := clip(m.Text, max); truncated {
			v.Text = text
			v.Truncated = true
			v.FullLength = utf8.RuneCountInString(m.Text)
		}
	}
	return v
}

// attachReactions fills the reactions for a page of messages and resolves the
// reactor names in one query each.
func (s *server) attachReactions(ctx context.Context, chatID string, views []messageRef) error {
	if len(views) == 0 {
		return nil
	}
	ids := make([]string, 0, len(views))
	for _, v := range views {
		ids = append(ids, v.ID)
	}
	reactions, err := s.store.ReactionsForMessages(ctx, chatID, ids)
	if err != nil {
		return err
	}
	var senderIDs []string
	for _, list := range reactions {
		for _, r := range list {
			senderIDs = append(senderIDs, r.SenderID)
		}
	}
	names, err := s.store.ContactNames(ctx, senderIDs)
	if err != nil {
		return err
	}
	for i := range views {
		for _, r := range reactions[views[i].ID] {
			views[i].Reactions = append(views[i].Reactions, reactionRef{
				Emoji:      r.Emoji,
				SenderID:   r.SenderID,
				SenderName: names[r.SenderID],
				Time:       s.when(r.TS),
				TS:         r.TS,
			})
		}
	}
	return nil
}

func renderReactions(reactions []reactionRef) string {
	const max = 8
	parts := make([]string, 0, len(reactions))
	for i, r := range reactions {
		if i == max {
			parts = append(parts, fmt.Sprintf("+%d", len(reactions)-max))
			break
		}
		name := r.SenderName
		if name == "" {
			name = r.SenderID
		}
		parts = append(parts, r.Emoji+" "+name)
	}
	return strings.Join(parts, ", ")
}

const compactMediaTextRunes = 220

// compactExtraText formats OCR, document, or transcript text: single-line
// excerpt (joined with " · ", capped at 220 runes) in list views, uncut when full is true.
func compactExtraText(text string, full bool) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	if full {
		return text
	}
	var lines []string
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		if t := strings.Join(strings.Fields(line), " "); t != "" {
			lines = append(lines, t)
		}
	}
	single := strings.Join(lines, " · ")
	clipped, truncated := clip(single, compactMediaTextRunes)
	if truncated {
		return clipped + "…"
	}
	return clipped
}

func applyMediaTextToView(v *messageRef, mt store.MediaText, full bool) {
	if mt.OCR != "" {
		v.OCRText = compactExtraText(mt.OCR, full)
	}
	if mt.Doc != "" {
		v.DocText = compactExtraText(mt.Doc, full)
	}
	if mt.Transcript != "" {
		v.Transcript = compactExtraText(mt.Transcript, full)
	}
}

// attachMediaText loads locally extracted OCR, document, and transcript text
// for a batch of message views in one chunked query per chat.
func (s *server) attachMediaText(ctx context.Context, views []messageRef, full bool) error {
	if len(views) == 0 {
		return nil
	}
	keys := make([]store.MessageKey, 0, len(views))
	for _, v := range views {
		if v.ChatID != "" && v.ID != "" {
			keys = append(keys, store.MessageKey{ChatID: v.ChatID, MessageID: v.ID})
		}
	}
	if len(keys) == 0 {
		return nil
	}
	mtMap, err := s.store.MediaTextForMessages(ctx, keys)
	if err != nil {
		return err
	}
	for i := range views {
		k := store.MessageKey{ChatID: views[i].ChatID, MessageID: views[i].ID}
		if mt, ok := mtMap[k]; ok {
			applyMediaTextToView(&views[i], mt, full)
		}
	}
	return nil
}

func mediaTextSuffix(v messageRef) string {
	var parts []string
	if v.Transcript != "" {
		parts = append(parts, "transcript: "+oneLine(v.Transcript))
	}
	if v.OCRText != "" {
		parts = append(parts, "ocr: "+oneLine(v.OCRText))
	}
	if v.DocText != "" {
		parts = append(parts, "doc: "+oneLine(v.DocText))
	}
	if len(parts) == 0 {
		return ""
	}
	return "  [" + strings.Join(parts, " | ") + "]"
}

func displaySnippet(v messageRef) string {
	text := oneLine(v.Text)
	if v.Truncated && text != "" {
		text += "..."
	}
	label := mediaLabel(v)
	extra := mediaTextSuffix(v)
	switch {
	case label != "" && text != "":
		return label + " " + text + extra
	case label != "":
		return label + extra
	case text == "":
		if extra != "" {
			return emptyText(v.Kind) + extra
		}
		return emptyText(v.Kind)
	}
	return text + extra
}

func displayBody(v messageRef) string {
	label := mediaLabel(v)
	body := strings.TrimRight(strings.ReplaceAll(v.Text, "\n", "\n  "), "\n")
	if strings.TrimSpace(v.Text) == "" {
		body = ""
	}
	var out string
	switch {
	case label == "" && body == "":
		out = emptyText(v.Kind)
	case label == "":
		out = body
	default:
		out = label
		if body != "" {
			out += " " + body
		}
		for _, a := range v.Attachments {
			out += "\n  file: " + a.Path
			if a.Missing {
				out += " (missing)"
			}
		}
		if len(v.Attachments) > 0 {
			out += "\n  get_media message_id=" + v.ID + " chat_id=" + v.ChatID
		}
	}
	if v.Transcript != "" {
		out += "\n  transcript: " + strings.ReplaceAll(v.Transcript, "\n", "\n  ")
	}
	if v.OCRText != "" {
		out += "\n  ocr: " + strings.ReplaceAll(v.OCRText, "\n", "\n  ")
	}
	if v.DocText != "" {
		out += "\n  doc: " + strings.ReplaceAll(v.DocText, "\n", "\n  ")
	}
	return out
}

// mediaLabel describes a media message in one bracket, so a voice note reads
// as "[audio audio/ogg 119.9 KB voice.m4a]" rather than "[media]". It is empty
// for a message that is not media.
func mediaLabel(v messageRef) string {
	if len(v.Attachments) == 0 {
		if v.MediaNote != "" {
			return "[" + v.Kind + ": " + v.MediaNote + "]"
		}
		return ""
	}
	parts := make([]string, 0, len(v.Attachments))
	for _, a := range v.Attachments {
		parts = append(parts, describeMedia(a))
	}
	return "[" + strings.Join(parts, "; ") + "]"
}

func describeMedia(a mediaRef) string {
	kind := a.Kind
	if kind == "" || kind == "media" {
		kind = mediaKindFromMime(a.Mime)
	}
	fields := []string{kind}
	if a.Mime != "" {
		fields = append(fields, a.Mime)
	}
	if a.Width > 0 && a.Height > 0 {
		fields = append(fields, fmt.Sprintf("%dx%d", a.Width, a.Height))
	}
	if a.Size > 0 {
		fields = append(fields, formatBytes(a.Size))
	}
	if a.Filename != "" {
		fields = append(fields, a.Filename)
	}
	return strings.Join(fields, " ")
}

func mediaKindFromMime(mime string) string {
	switch {
	case strings.HasPrefix(mime, "image/gif"):
		return "gif"
	case strings.HasPrefix(mime, "image/"):
		return "image"
	case strings.HasPrefix(mime, "video/"):
		return "video"
	case strings.HasPrefix(mime, "audio/"):
		return "audio"
	case mime == "":
		return "media"
	}
	return "file"
}

// truncationNote points at the tool that returns the full message.
func intentNote(label string) string {
	if label == "" || label == intent.Other {
		return ""
	}
	return " [" + label + "]"
}

func normalizeIntent(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return "", nil
	}
	if !intent.Valid(value) {
		return "", fmt.Errorf("intent %q: use %s", value, strings.Join(intent.All(), ", "))
	}
	return value, nil
}

func truncationNote(v messageRef) string {
	if !v.Truncated {
		return ""
	}
	return fmt.Sprintf(" [+%d chars; get_message chat_id=%s message_id=%s]",
		v.FullLength-utf8.RuneCountInString(v.Text), v.ChatID, v.ID)
}

// trimToBudget keeps the newest messages that fit in budget and reports whether
// older ones were left out.
func trimToBudget(msgs []messageRef, budget int) ([]messageRef, bool) {
	total := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		cost := utf8.RuneCountInString(msgs[i].Text) + 80
		if total+cost > budget && i < len(msgs)-1 {
			return msgs[i+1:], true
		}
		total += cost
	}
	return msgs, false
}

// trimToBudgetFromStart keeps the oldest messages within budget, for a page
// read forward.
func trimToBudgetFromStart(msgs []messageRef, budget int) ([]messageRef, bool) {
	total := 0
	for i := range msgs {
		cost := utf8.RuneCountInString(msgs[i].Text) + 80
		if total+cost > budget && i > 0 {
			return msgs[:i], true
		}
		total += cost
	}
	return msgs, false
}

// senderNames resolves display names in one query for every message received
// from someone else. The user's own messages are labelled "You" and need none.
func (s *server) senderNames(ctx context.Context, msgs []store.Message) (map[string]string, error) {
	ids := make([]string, 0, len(msgs))
	for _, m := range msgs {
		if !m.FromMe {
			ids = append(ids, m.SenderID)
		}
	}
	return s.store.ContactNames(ctx, ids)
}
