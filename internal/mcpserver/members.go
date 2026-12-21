package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func (s *server) addGroupMemberTools(srv *mcp.Server) {
	desc := "List the people in a group. Pass a chat_id (or group_id) such as fb:live:group:900000000000001@g.us, " +
		"or the group name. Returns each person's display name, contact id, and admin flag when the roster has one, plus a count. " +
		"The live roster is used when it has been stored. Otherwise the result is the distinct senders seen in the archive, which is not the full member list."
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_group_members",
		Title:       "List group members",
		Description: desc,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, s.listGroupMembers)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_group_info",
		Title:       "Get group info and members (alias for list_group_members)",
		Description: desc,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, s.listGroupMembers)
}

type listGroupMembersInput struct {
	ChatID  string `json:"chat_id,omitempty" jsonschema:"Group conversation id, for example fb:live:group:900000000000001@g.us. A live JID such as 900000000000001@g.us is also accepted."`
	GroupID string `json:"group_id,omitempty" jsonschema:"Alias for chat_id."`
	Name    string `json:"name,omitempty" jsonschema:"Group name, when chat_id is not known. Case and diacritics are ignored. A placeholder such as Group: Sam Rivers matches the name after the prefix too."`
}

type groupMemberItem struct {
	ContactID string `json:"contact_id"`
	Name      string `json:"name"`
	Admin     bool   `json:"admin,omitempty"`
}

type memberSource string

const (
	memberSourceRoster memberSource = "roster"
	memberSourceSeen   memberSource = "seen"
)

type listGroupMembersOutput struct {
	ChatID  string            `json:"chat_id"`
	Name    string            `json:"name"`
	Source  string            `json:"source" jsonschema:"roster when the stored member list is used, seen when only people who have sent a message are known."`
	Count   int               `json:"count"`
	Members []groupMemberItem `json:"members"`
}

func (s *server) listGroupMembers(ctx context.Context, _ *mcp.CallToolRequest, in listGroupMembersInput) (*mcp.CallToolResult, listGroupMembersOutput, error) {
	if in.ChatID != "" && in.GroupID != "" && strings.TrimSpace(in.ChatID) != strings.TrimSpace(in.GroupID) {
		return nil, listGroupMembersOutput{}, errors.New("chat_id and group_id name the same thing and differ; pass only one")
	}
	chatID := strings.TrimSpace(in.ChatID)
	if chatID == "" {
		chatID = strings.TrimSpace(in.GroupID)
	}
	name := strings.TrimSpace(in.Name)
	if chatID == "" && name == "" {
		return nil, listGroupMembersOutput{}, errors.New("pass chat_id or name. Get a chat_id from list_chats or find_contacts")
	}
	chat, err := s.lookupGroup(ctx, chatID, name)
	if err != nil {
		return nil, listGroupMembersOutput{}, err
	}
	members, err := s.store.GroupMembers(ctx, chat.ID)
	if err != nil {
		return nil, listGroupMembersOutput{}, fmt.Errorf("read group members: %w", err)
	}
	source := memberSourceRoster
	if len(members) == 0 {
		members, err = s.store.SeenGroupSenders(ctx, chat.ID)
		if err != nil {
			return nil, listGroupMembersOutput{}, fmt.Errorf("read group senders: %w", err)
		}
		source = memberSourceSeen
	}
	out := listGroupMembersOutput{
		ChatID:  chat.ID,
		Name:    chat.Name,
		Source:  string(source),
		Count:   len(members),
		Members: make([]groupMemberItem, 0, len(members)),
	}
	for _, member := range members {
		out.Members = append(out.Members, groupMemberItem{
			ContactID: member.ID,
			Name:      memberLabel(member.ID, member.Name),
			Admin:     member.Admin,
		})
	}
	return textResult(renderGroupMembers(out, source)), out, nil
}

func (s *server) lookupGroup(ctx context.Context, chatID, name string) (*store.Chat, error) {
	if chatID != "" {
		chat, err := s.store.FindGroup(ctx, chatID)
		if err == nil || name == "" || !errors.Is(err, store.ErrNotFound) {
			if err != nil {
				return nil, groupLookupError(chatID, err)
			}
			return chat, nil
		}
	}
	chat, err := s.store.FindGroup(ctx, name)
	if err != nil {
		return nil, groupLookupError(name, err)
	}
	return chat, nil
}

func groupLookupError(query string, err error) error {
	var amb *store.AmbiguousGroupError
	switch {
	case errors.As(err, &amb):
		return fmt.Errorf("%d groups match %q. Pass chat_id from list_chats filter=groups", amb.N, amb.Query)
	case errors.Is(err, store.ErrNotGroup):
		return fmt.Errorf("chat_id %q is not a group. list_group_members only lists group participants", query)
	case errors.Is(err, store.ErrNotFound):
		return fmt.Errorf("group %q not found. Use list_chats filter=groups or find_contacts to get a chat_id", query)
	case errors.Is(err, store.ErrEmptyQuery):
		return errors.New("pass chat_id or name. Get a chat_id from list_chats or find_contacts")
	default:
		return fmt.Errorf("find group: %w", err)
	}
}

func memberLabel(id, name string) string {
	user := strings.TrimPrefix(id, "fbp:")
	numeric := ""
	if user != id {
		numeric = user
	}
	if !store.PlaceholderDisplayName(name, numeric) {
		return strings.TrimSpace(name)
	}
	if numeric != "" {
		return numeric
	}
	trimmed := strings.TrimSpace(name)
	if trimmed != "" && !strings.EqualFold(trimmed, "username") && !strings.EqualFold(trimmed, "unknown") {
		return trimmed
	}
	if id != "" {
		return id
	}
	return "(unnamed)"
}

func renderGroupMembers(out listGroupMembersOutput, source memberSource) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s  %s\n", displayName(out.Name), out.ChatID)
	switch source {
	case memberSourceRoster:
		fmt.Fprintf(&b, "%s.", count(out.Count, "participant", "participants"))
	case memberSourceSeen:
		if out.Count == 0 {
			b.WriteString("No participants stored, and no senders in the archive.")
		} else {
			fmt.Fprintf(&b, "%s, not the full roster.", count(out.Count, "seen sender", "seen senders"))
		}
	default:
		fmt.Fprintf(&b, "%s.", count(out.Count, "participant", "participants"))
	}
	for _, member := range out.Members {
		fmt.Fprintf(&b, "\n\n- %s  %s", displayName(member.Name), member.ContactID)
		if member.Admin {
			b.WriteString("  admin")
		}
	}
	return b.String()
}
