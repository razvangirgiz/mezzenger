package mcpserver

import (
	"context"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func (s *server) addTriageTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:  "triage_inbox",
		Title: "Triage the inbox",
		Description: "Scan recent or unread conversations, fill any message that has no intent yet, and refresh contact tag proposals for the people who wrote. " +
			"adoption_request proposes adoptator. price_question proposes buyer. A scheduling thread is reported as a signal and does not propose a tag. " +
			"Spam is not evidence. personal is never suggested. A proposal is not a tag until accept_tag_suggestion. Nothing is sent to Facebook.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: boolPtr(false),
			IdempotentHint:  true,
			OpenWorldHint:   boolPtr(false),
		},
	}, s.triageInbox)
}

type triageInput struct {
	Scope string `json:"scope,omitempty" jsonschema:"recent or unread. Default recent. unread only scans conversations with messages after the last read point."`
	Limit int    `json:"limit,omitempty" jsonschema:"How many conversations to scan, 1-100. Default 50."`
}

type triageIntent struct {
	Intent string `json:"intent"`
	Count  int    `json:"count"`
}

type triageChat struct {
	ChatID string `json:"chat_id"`
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Intent string `json:"intent,omitempty"`
}

type triageContact struct {
	ContactID string `json:"contact_id"`
	Name      string `json:"name,omitempty"`
	Signal    string `json:"signal,omitempty"`
}

type triageOutput struct {
	Scope       string           `json:"scope"`
	Classified  int              `json:"classified"`
	Intents     []triageIntent   `json:"intents"`
	Chats       []triageChat     `json:"chats"`
	Contacts    []triageContact  `json:"contacts"`
	Suggestions []suggestionItem `json:"suggestions"`
}

func (s *server) triageInbox(ctx context.Context, _ *mcp.CallToolRequest, in triageInput) (*mcp.CallToolResult, triageOutput, error) {
	result, err := s.store.TriageInbox(ctx, store.TriageQuery{Scope: in.Scope, Limit: in.Limit})
	if err != nil {
		return nil, triageOutput{}, err
	}
	named, err := s.suggestionOut(ctx, result.Suggestions)
	if err != nil {
		return nil, triageOutput{}, err
	}
	ids := make([]string, len(result.Contacts))
	for i, c := range result.Contacts {
		ids[i] = c.ContactID
	}
	names, err := s.store.ContactNames(ctx, ids)
	if err != nil {
		return nil, triageOutput{}, fmt.Errorf("read contact names: %w", err)
	}
	out := triageOutput{
		Scope:       result.Scope,
		Classified:  result.Classified,
		Intents:     make([]triageIntent, 0, len(result.Intents)),
		Chats:       make([]triageChat, 0, len(result.Chats)),
		Contacts:    make([]triageContact, 0, len(result.Contacts)),
		Suggestions: named.Suggestions,
	}
	for _, item := range result.Intents {
		out.Intents = append(out.Intents, triageIntent{Intent: item.Intent, Count: item.Count})
	}
	for _, chat := range result.Chats {
		out.Chats = append(out.Chats, triageChat{
			ChatID: chat.ID, Name: chat.Name, Kind: chat.Kind, Intent: chat.Intent,
		})
	}
	for _, c := range result.Contacts {
		out.Contacts = append(out.Contacts, triageContact{
			ContactID: c.ContactID, Name: names[c.ContactID], Signal: c.Signal,
		})
	}
	return textResult(renderTriage(out)), out, nil
}

func renderTriage(out triageOutput) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Scanned %s, scope %s. Classified %s.",
		count(len(out.Chats), "chat", "chats"),
		out.Scope,
		count(out.Classified, "message", "messages"))
	if len(out.Intents) == 0 {
		b.WriteString("\nNo inbound messages.")
	} else {
		parts := make([]string, len(out.Intents))
		for i, item := range out.Intents {
			parts[i] = fmt.Sprintf("%s=%d", item.Intent, item.Count)
		}
		fmt.Fprintf(&b, "\nIntents: %s.", strings.Join(parts, ", "))
	}
	for _, chat := range out.Chats {
		fmt.Fprintf(&b, "\n\n- %s  %s  %s", chat.ChatID, displayName(chat.Name), chat.Kind)
		if chat.Intent != "" {
			fmt.Fprintf(&b, "  intent=%s", chat.Intent)
		}
	}
	if len(out.Contacts) > 0 {
		b.WriteString("\n\nContacts:")
		for _, c := range out.Contacts {
			fmt.Fprintf(&b, "\n- %s  %s  signal=%s", c.ContactID, displayName(c.Name), orNone(c.Signal))
		}
	}
	b.WriteString("\n\n")
	b.WriteString(renderSuggestions(out.Suggestions, "pending"))
	b.WriteString("\nA suggestion is not a tag until accept_tag_suggestion.")
	return b.String()
}
