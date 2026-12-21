package mcpserver

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func (s *server) addSearchTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:  "search_messages",
		Title: "Search messages",
		Description: "Exact substring search across message text plus locally extracted OCR, document, and transcript text, ignoring case and diacritics; every word must match, newest first. " +
			"Accepts a single chat_id (or contact/group name) or an array of up to 10 chats. For natural-language questions, prefer search.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, s.searchMessages)

	findDesc := "Find people and groups by name, alias, tag, description or relationship. Matches cite the profile evidence. Mentions are unverified statements about a relative, with a source and no recipient ID. Use search_chat_ids for read-only history across confirmed direct chats."
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "find_contacts",
		Title:       "Find contacts and groups",
		Description: findDesc,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, s.findContacts)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "find_contact",
		Title:       "Find contacts and groups (alias for find_contacts)",
		Description: findDesc,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, s.findContacts)
}

type searchMessagesInput struct {
	Query    string `json:"query" jsonschema:"Words to find. Every word must appear; case and diacritics are ignored."`
	ChatID   any    `json:"chat_id,omitempty" jsonschema:"Chat id, unambiguous contact/group name, or array of up to 10 chat ids/names. Omit to search all."`
	SenderID string `json:"sender_id,omitempty" jsonschema:"Only messages from this contact id, as returned by find_contacts."`
	From     string `json:"from,omitempty" jsonschema:"Alias for sender_id: 'me', a contact_id, or an unambiguous person name."`
	Tag      string `json:"tag,omitempty" jsonschema:"Only conversations involving a person with this contact tag."`
	timeFilters
	Intent   string `json:"intent,omitempty" jsonschema:"Only messages with this intent: adoption_request, price_question, transport, scheduling, spam, or other."`
	Cursor   string `json:"cursor,omitempty" jsonschema:"Cursor from a previous search result, for older matches."`
	Before   string `json:"before,omitempty" jsonschema:"Alias for cursor."`
	Limit    int    `json:"limit,omitempty" jsonschema:"How many matches to return, 1-50. Default 20."`
	FullText bool   `json:"full_text,omitempty" jsonschema:"Return uncut message, OCR, document, and transcript text."`
}

type searchHit struct {
	ChatID   string     `json:"chat_id"`
	ChatName string     `json:"chat_name"`
	ChatKind string     `json:"chat_kind"`
	Message  messageRef `json:"message"`
}

type searchOutput struct {
	Query      string      `json:"query"`
	Matches    []searchHit `json:"matches"`
	HasMore    bool        `json:"has_more"`
	NextCursor string      `json:"next_cursor,omitempty"`
}

func (s *server) searchMessages(ctx context.Context, _ *mcp.CallToolRequest, in searchMessagesInput) (*mcp.CallToolResult, searchOutput, error) {
	query := strings.TrimSpace(in.Query)
	if query == "" {
		return nil, searchOutput{}, errors.New("query is empty; pass at least one word")
	}
	chatIDs, err := s.resolveChatListInput(ctx, in.ChatID)
	if err != nil {
		return nil, searchOutput{}, err
	}
	if in.From != "" && in.SenderID != "" && strings.TrimSpace(in.From) != strings.TrimSpace(in.SenderID) {
		return nil, searchOutput{}, errors.New("from and sender_id name the same thing and differ; pass only one")
	}
	rawSender := strings.TrimSpace(in.From)
	if rawSender == "" {
		rawSender = strings.TrimSpace(in.SenderID)
	}
	senderID, err := s.resolveSenderInput(ctx, rawSender)
	if err != nil {
		return nil, searchOutput{}, err
	}
	tag, err := optionalSearchTag(in.Tag)
	if err != nil {
		return nil, searchOutput{}, err
	}
	since, until, err := s.timeRange(in.timeFilters)
	if err != nil {
		return nil, searchOutput{}, err
	}
	label, err := normalizeIntent(in.Intent)
	if err != nil {
		return nil, searchOutput{}, err
	}
	if in.Before != "" && in.Cursor != "" && strings.TrimSpace(in.Before) != strings.TrimSpace(in.Cursor) {
		return nil, searchOutput{}, errors.New("before and cursor name the same thing and differ; pass only one")
	}
	cursorRaw := strings.TrimSpace(in.Cursor)
	if cursorRaw == "" {
		cursorRaw = strings.TrimSpace(in.Before)
	}
	before := store.SearchCursor{}
	if cursorRaw != "" {
		base, chat, hasChat := strings.Cut(cursorRaw, ".")
		ts, id, err := decodeCursor(base)
		if err != nil {
			return nil, searchOutput{}, err
		}
		before.MessageCursor = store.MessageCursor{TS: ts, ID: id}
		if hasChat {
			decoded, err := base64.RawURLEncoding.DecodeString(chat)
			if err != nil || len(decoded) == 0 {
				return nil, searchOutput{}, cursorError(cursorRaw)
			}
			before.ChatID = string(decoded)
		}
	}

	limit := clampInt(in.Limit, 20, 50)
	rules, private, muted, err := s.searchVisibility(ctx, chatIDs, senderID, tag, query)
	if err != nil {
		return nil, searchOutput{}, err
	}
	hiddenChats, hiddenAuthors := combinedSearchExclusions(private, muted), excludedAuthors(rules, chatIDs, senderID)
	msgs, err := s.store.Search(ctx, store.SearchQuery{
		Text:             query,
		ExcludeChatIDs:   hiddenChats,
		ExcludeSenderIDs: hiddenAuthors,
		ChatIDs:          chatIDs,
		SenderID:         senderID,
		ContactTag:       tag,
		Since:            since,
		Until:            until,
		Before:           before,
		Intent:           label,
		Limit:            limit + 1,
	})
	if err != nil {
		return nil, searchOutput{}, fmt.Errorf("search messages: %w", err)
	}
	out := searchOutput{Query: query, Matches: make([]searchHit, 0, limit), HasMore: len(msgs) > limit}
	if out.HasMore {
		msgs = msgs[:limit]
		oldest := msgs[len(msgs)-1]
		out.NextCursor = encodeCursor(oldest.TS, oldest.ID)
		if len(chatIDs) != 1 {
			out.NextCursor += "." + base64.RawURLEncoding.EncodeToString([]byte(oldest.ChatID))
		}
	}

	chatIDList := make([]string, 0, len(msgs))
	for _, m := range msgs {
		chatIDList = append(chatIDList, m.ChatID)
	}
	chats, err := s.store.ChatsByID(ctx, chatIDList)
	if err != nil {
		return nil, searchOutput{}, fmt.Errorf("read chats: %w", err)
	}
	names, err := s.senderNames(ctx, msgs)
	if err != nil {
		return nil, searchOutput{}, fmt.Errorf("read sender names: %w", err)
	}
	views := make([]messageRef, 0, len(msgs))
	for _, m := range msgs {
		if in.FullText {
			views = append(views, s.fullView(m, names, 0))
		} else {
			views = append(views, s.snippetView(m, names, searchRunes))
		}
	}
	if err := s.attachMedia(ctx, views); err != nil {
		for i := range views {
			views[i] = s.withMedia(ctx, views[i])
		}
	}
	_ = s.attachMediaText(ctx, views, in.FullText)
	for i, m := range msgs {
		chat := chats[m.ChatID]
		out.Matches = append(out.Matches, searchHit{
			ChatID:   m.ChatID,
			ChatName: chat.Name,
			ChatKind: chat.Kind,
			Message:  views[i],
		})
	}
	return textResult(renderSearch(out)), out, nil
}

func renderSearch(out searchOutput) string {
	if len(out.Matches) == 0 {
		return fmt.Sprintf("No matches for %q.", out.Query)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s for %q, newest first.", count(len(out.Matches), "match", "matches"), out.Query)
	for _, h := range out.Matches {
		fmt.Fprintf(&b, "\n\n- %s  %s [%s]", h.Message.Time, displayName(h.ChatName), h.ChatID)
		if h.ChatKind == "group" || h.Message.FromMe {
			fmt.Fprintf(&b, "  %s:", senderLabel(h.Message))
		}
		fmt.Fprintf(&b, " %s%s%s  (id %s)", displaySnippet(h.Message), intentNote(h.Message.Intent), truncationNote(h.Message), h.Message.ID)
	}
	if out.HasMore && out.NextCursor != "" {
		fmt.Fprintf(&b, "\n\nOlder matches: cursor=%s", out.NextCursor)
	}
	return b.String()
}

type findContactsInput struct {
	Name  string `json:"name,omitempty" jsonschema:"Full or partial name, alias, description or relationship with a person's name. Ignores case and diacritics and supports Romanian inflections and diminutives."`
	Query string `json:"query,omitempty" jsonschema:"Alias for name."`
	Kind  string `json:"kind,omitempty" jsonschema:"Filter by kind: 'any' (default), 'person' (or 'contact'), or 'group'."`
	Tag   string `json:"tag,omitempty" jsonschema:"Filter to contacts carrying this tag (may be passed without name)."`
	Limit int    `json:"limit,omitempty" jsonschema:"How many matches to return, 1-25. Default 10."`
}

type findContactsOutput struct {
	Query string `json:"query"`
	store.ContactLookup
}

func (s *server) findContacts(ctx context.Context, _ *mcp.CallToolRequest, in findContactsInput) (*mcp.CallToolResult, findContactsOutput, error) {
	if in.Name != "" && in.Query != "" && strings.TrimSpace(in.Name) != strings.TrimSpace(in.Query) {
		return nil, findContactsOutput{}, errors.New("name and query name the same thing and differ; pass only one")
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = strings.TrimSpace(in.Query)
	}
	tag, err := optionalSearchTag(in.Tag)
	if err != nil {
		return nil, findContactsOutput{}, err
	}
	if name == "" && tag == "" {
		return nil, findContactsOutput{}, errors.New("name is empty; pass a person or group name (or a tag)")
	}
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	switch kind {
	case "", "any":
		kind = ""
	case "person", "contact":
		kind = "contact"
	case "group":
		kind = "group"
	default:
		return nil, findContactsOutput{}, fmt.Errorf("kind %q: use any, person, or group", in.Kind)
	}
	limit := clampInt(in.Limit, 10, 25)

	found, err := s.store.LookupContacts(ctx, name, kind, tag, limit)
	if err != nil {
		return nil, findContactsOutput{}, fmt.Errorf("find contacts: %w", err)
	}
	if name == "" {
		name = "#" + tag
	}
	out := findContactsOutput{Query: name, ContactLookup: found}
	return textResult(s.renderContacts(out)), out, nil
}

func (s *server) renderContacts(out findContactsOutput) string {
	if len(out.Matches) == 0 && len(out.Mentions) == 0 {
		return fmt.Sprintf("No contacts or groups matching %q.", out.Query)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s for %q.", count(len(out.Matches), "profile or group", "profiles or groups"), out.Query)
	source := func(e store.ContactEvidence) {
		fmt.Fprintf(&b, "\n  %s: %s", e.Kind, oneLine(e.Text))
		if e.FactID != 0 {
			fmt.Fprintf(&b, "  fact_id=%d", e.FactID)
		}
		if e.SourceChatID != "" {
			fmt.Fprintf(&b, "  source_chat_id=%s", e.SourceChatID)
		}
		if e.SourceMessageID != "" {
			fmt.Fprintf(&b, "  source_message_id=%s", e.SourceMessageID)
		}
		if e.SenderID != "" {
			fmt.Fprintf(&b, "  sender_id=%s", e.SenderID)
		}
		if e.TS != 0 {
			fmt.Fprintf(&b, "  %s", s.when(e.TS))
		}
	}
	for _, c := range out.Matches {
		fmt.Fprintf(&b, "\n\n- %s  contact_id=%s", displayName(c.Name), c.ContactID)
		if c.Kind == "group" {
			b.WriteString("  group")
		}
		if c.ChatID != "" {
			fmt.Fprintf(&b, "  chat_id=%s", c.ChatID)
		} else {
			b.WriteString("  no chat")
		}
		if len(c.SearchChatIDs) > 0 {
			fmt.Fprintf(&b, "  search_chat_ids=%s", strings.Join(c.SearchChatIDs, ","))
		}
		if c.Evidence.Kind != "name" && c.Evidence.Kind != "tag" {
			source(c.Evidence)
		}
		if len(c.Tags) > 0 {
			fmt.Fprintf(&b, "  tags=%s", strings.Join(c.Tags, ","))
		}
		if c.Note != "" && c.Evidence.Kind != "note" {
			fmt.Fprintf(&b, "\n  note: %s", oneLine(c.Note))
		}
	}
	if len(out.Mentions) > 0 {
		b.WriteString("\n\nUnverified mentions (no recipient identified):")
		for _, m := range out.Mentions {
			fmt.Fprintf(&b, "\n- %s of %s [anchor_contact_id=%s]", m.Relation, displayName(m.AnchorName), m.AnchorID)
			if m.Name != "" {
				fmt.Fprintf(&b, " — %s", m.Name)
			}
			source(m.Evidence)
		}
	}
	if out.HasMore {
		b.WriteString("\n\nMore matches exist; raise limit or use a longer name.")
	}
	return b.String()
}
