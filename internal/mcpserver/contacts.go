package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func (s *server) addContactTools(srv *mcp.Server) {
	suggested := strings.Join(store.SuggestedContactTags(), ", ")
	local := &mcp.ToolAnnotations{
		ReadOnlyHint:    false,
		DestructiveHint: boolPtr(false),
		IdempotentHint:  true,
		OpenWorldHint:   boolPtr(false),
	}
	read := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)}

	mcp.AddTool(srv, &mcp.Tool{
		Name:  "set_contact_tag",
		Title: "Tag a contact",
		Description: "Add a local tag to a person, not to a conversation. Suggested tags: " + suggested + ". " +
			"The tag is lowercased and stored in this archive only. Adding it again changes nothing. Nothing is sent to Facebook.",
		Annotations: local,
	}, s.setContactTag)

	mcp.AddTool(srv, &mcp.Tool{
		Name:  "remove_contact_tag",
		Title: "Remove a contact tag",
		Description: "Remove a local tag from a person. Removing a tag that is not set changes nothing. " +
			"Nothing is sent to Facebook.",
		Annotations: local,
	}, s.removeContactTag)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "set_contact_note",
		Title:       "Set a contact note",
		Description: "Replace the local note on a person. Blank text clears it. Nothing is sent to Facebook.",
		Annotations: local,
	}, s.setContactNote)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_contact",
		Title:       "Get a contact",
		Description: "One person's profile: name, Facebook id, aliases, groups, tags, note, facts, open next steps, and recent messages. Tags, the note and facts live in this archive only.",
		Annotations: read,
	}, s.getContact)

	mcp.AddTool(srv, &mcp.Tool{
		Name:  "list_contacts_by_tag",
		Title: "List contacts by tag",
		Description: "People who have this local tag, for example " + suggested + ". " +
			"The tag is lowercased. Nothing is read from Facebook.",
		Annotations: read,
	}, s.listContactsByTag)

	mcp.AddTool(srv, &mcp.Tool{
		Name:  "suggest_contact_tags",
		Title: "Suggest contact tags",
		Description: "Scan messages and group membership and store tag proposals. A proposal is not a tag. " +
			"adoption_request suggests adoptator. price_question suggests buyer. Keywords such as rescue, adopt, adopție, dog, câine, transport and furnizor suggest the matching tag. " +
			"Spam is not evidence. personal is never suggested. Accept or reject the ids from list_tag_suggestions. Nothing is sent to Facebook.",
		Annotations: local,
	}, s.suggestContactTags)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_tag_suggestions",
		Title:       "List tag suggestions",
		Description: "Pending contact tag proposals, with the reason and confidence. Accepted and rejected rows are omitted.",
		Annotations: read,
	}, s.listTagSuggestions)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "accept_tag_suggestion",
		Title:       "Accept tag suggestions",
		Description: "Turn one or more pending proposals into real contact tags. Pass id or ids. Nothing is sent to Facebook.",
		Annotations: local,
	}, s.acceptTagSuggestion)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "reject_tag_suggestion",
		Title:       "Reject tag suggestions",
		Description: "Mark one or more proposals rejected. A tag that was applied only by accepting a suggestion is removed. A tag set by hand stays. Nothing is sent to Facebook.",
		Annotations: local,
	}, s.rejectTagSuggestion)
}

func optionalContactTag(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	tag, err := store.ParseContactTag(raw)
	if err != nil {
		return "", err
	}
	return tag.String(), nil
}

type contactTagInput struct {
	ContactID string `json:"contact_id" jsonschema:"Contact id from find_contacts or get_contact."`
	Tag       string `json:"tag" jsonschema:"Tag to add or remove. Lowercased. Letters, digits, spaces, hyphens and underscores, up to 32 characters. Suggested: rescue, adoptator, buyer, personal, transport, furnizor."`
}

type contactTagView struct {
	Tag       string `json:"tag"`
	Source    string `json:"source"`
	CreatedAt string `json:"created_at,omitempty"`
	CreatedMS int64  `json:"created_at_ms"`
}

type contactTagOutput struct {
	ContactID string           `json:"contact_id"`
	Tag       string           `json:"tag"`
	Tags      []contactTagView `json:"tags"`
}

func (s *server) setContactTag(ctx context.Context, _ *mcp.CallToolRequest, in contactTagInput) (*mcp.CallToolResult, contactTagOutput, error) {
	return s.changeContactTag(ctx, in, true)
}

func (s *server) removeContactTag(ctx context.Context, _ *mcp.CallToolRequest, in contactTagInput) (*mcp.CallToolResult, contactTagOutput, error) {
	return s.changeContactTag(ctx, in, false)
}

func (s *server) changeContactTag(ctx context.Context, in contactTagInput, add bool) (*mcp.CallToolResult, contactTagOutput, error) {
	contactID := strings.TrimSpace(in.ContactID)
	if contactID == "" {
		return nil, contactTagOutput{}, errors.New("contact_id is required; use find_contacts to get one")
	}
	var (
		tags []store.ContactTagRecord
		err  error
	)
	if add {
		tags, err = s.store.SetContactTag(ctx, contactID, in.Tag)
	} else {
		tags, err = s.store.RemoveContactTag(ctx, contactID, in.Tag)
	}
	if errors.Is(err, store.ErrNotFound) {
		return nil, contactTagOutput{}, fmt.Errorf("contact_id %q not found; use find_contacts to get a valid one", contactID)
	}
	if err != nil {
		return nil, contactTagOutput{}, err
	}
	normalized, err := store.ParseContactTag(in.Tag)
	if err != nil {
		return nil, contactTagOutput{}, err
	}
	out := contactTagOutput{ContactID: contactID, Tag: normalized.String(), Tags: s.tagViews(tags)}
	verb := "added"
	if !add {
		verb = "removed"
	}
	text := fmt.Sprintf("Tag %q %s on %s. Tags: %s.", normalized.String(), verb, contactID, tagList(out.Tags))
	return textResult(text), out, nil
}

func (s *server) tagViews(tags []store.ContactTagRecord) []contactTagView {
	out := make([]contactTagView, 0, len(tags))
	for _, tag := range tags {
		out = append(out, contactTagView{
			Tag:       tag.Tag.String(),
			Source:    string(tag.Source),
			CreatedAt: s.when(tag.CreatedAt),
			CreatedMS: tag.CreatedAt,
		})
	}
	return out
}

func tagList(tags []contactTagView) string {
	if len(tags) == 0 {
		return "(none)"
	}
	parts := make([]string, len(tags))
	for i, tag := range tags {
		parts[i] = tag.Tag + " (" + tag.Source + ")"
	}
	return strings.Join(parts, ", ")
}

type contactNoteInput struct {
	ContactID string `json:"contact_id" jsonschema:"Contact id from find_contacts or get_contact."`
	Note      string `json:"note" jsonschema:"Note text. Blank clears the note. At most 4000 characters."`
}

type contactNoteOutput struct {
	ContactID string `json:"contact_id"`
	Note      string `json:"note,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
	UpdatedMS int64  `json:"updated_at_ms,omitempty"`
}

func (s *server) setContactNote(ctx context.Context, _ *mcp.CallToolRequest, in contactNoteInput) (*mcp.CallToolResult, contactNoteOutput, error) {
	contactID := strings.TrimSpace(in.ContactID)
	if contactID == "" {
		return nil, contactNoteOutput{}, errors.New("contact_id is required; use find_contacts to get one")
	}
	note, updated, err := s.store.SetContactNote(ctx, contactID, in.Note)
	if errors.Is(err, store.ErrNotFound) {
		return nil, contactNoteOutput{}, fmt.Errorf("contact_id %q not found; use find_contacts to get a valid one", contactID)
	}
	if err != nil {
		return nil, contactNoteOutput{}, err
	}
	out := contactNoteOutput{ContactID: contactID, Note: note, UpdatedAt: s.when(updated), UpdatedMS: updated}
	text := fmt.Sprintf("Note cleared on %s.", contactID)
	if note != "" {
		text = fmt.Sprintf("Note set on %s.", contactID)
	}
	return textResult(text), out, nil
}

type getContactInput struct {
	ContactID string `json:"contact_id" jsonschema:"Contact id from find_contacts."`
}

type contactChatView struct {
	ChatID         string `json:"chat_id"`
	Name           string `json:"name"`
	Kind           string `json:"kind"`
	LastActivity   string `json:"last_activity,omitempty"`
	LastActivityMS int64  `json:"last_activity_ms,omitempty"`
}

type getContactOutput struct {
	ContactID          string               `json:"contact_id"`
	Name               string               `json:"name"`
	FacebookID         string               `json:"fb_id,omitempty"`
	Aliases            []string             `json:"aliases"`
	Groups             []contactChatView    `json:"groups"`
	Tags               []contactTagView     `json:"tags"`
	Note               string               `json:"note,omitempty"`
	UpdatedAt          string               `json:"note_updated_at,omitempty"`
	UpdatedMS          int64                `json:"note_updated_at_ms,omitempty"`
	Chats              []contactChatView    `json:"chats"`
	Signals            contactSignalsView   `json:"signals"`
	OpenNextSteps      []factView           `json:"open_next_steps"`
	OpenFacts          []factView           `json:"open_facts"`
	OpenFactsTruncated bool                 `json:"open_facts_truncated,omitempty"`
	ResolvedFacts      []factView           `json:"resolved_facts"`
	Recent             []profileMessageView `json:"recent_messages"`
	// MergedIDs are older ids now folded into contact_id. Either id finds
	// this person.
	MergedIDs []string `json:"merged_ids,omitempty"`
	// PendingFacts are proposals the local rules found in new messages.
	PendingFacts []factProposalView `json:"pending_fact_proposals,omitempty"`
}

func (s *server) getContact(ctx context.Context, _ *mcp.CallToolRequest, in getContactInput) (*mcp.CallToolResult, getContactOutput, error) {
	contactID := strings.TrimSpace(in.ContactID)
	if contactID == "" {
		return nil, getContactOutput{}, errors.New("contact_id is required; use find_contacts to get one")
	}
	profile, err := s.store.GetContactProfile(ctx, contactID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, getContactOutput{}, fmt.Errorf("contact_id %q not found; use find_contacts to get a valid one", contactID)
	}
	if err != nil {
		return nil, getContactOutput{}, err
	}
	out, err := s.profileOut(ctx, profile)
	if err != nil {
		return nil, getContactOutput{}, err
	}
	return textResult(renderContact(out)), out, nil
}

func renderContact(out getContactOutput) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s  %s", out.ContactID, displayName(out.Name))
	if len(out.MergedIDs) > 0 {
		fmt.Fprintf(&b, "\nmerged ids: %s", strings.Join(out.MergedIDs, ", "))
	}
	if out.FacebookID != "" {
		fmt.Fprintf(&b, "\nfb_id: %s", out.FacebookID)
	}
	fmt.Fprintf(&b, "\naliases: %s", nameList(out.Aliases))
	fmt.Fprintf(&b, "\ngroups: %s", groupList(out.Groups))
	fmt.Fprintf(&b, "\ntags: %s", tagList(out.Tags))
	if out.Note != "" {
		fmt.Fprintf(&b, "\nnote: %s", oneLine(out.Note))
	} else {
		b.WriteString("\nnote: (none)")
	}
	if len(out.Chats) == 0 {
		b.WriteString("\nchats: (none)")
	} else {
		b.WriteString("\nchats:")
		for _, chat := range out.Chats {
			fmt.Fprintf(&b, "\n- %s  %s  %s", chat.ChatID, displayName(chat.Name), chat.Kind)
		}
	}
	renderMemory(&b, out)
	return b.String()
}

type listContactsByTagInput struct {
	Tag   string `json:"tag" jsonschema:"Tag to match. Lowercased. Suggested: rescue, adoptator, buyer, personal, transport, furnizor."`
	Limit int    `json:"limit,omitempty" jsonschema:"How many people to return, 1-100. Default 50."`
}

type taggedContact struct {
	ContactID string           `json:"contact_id"`
	Name      string           `json:"name"`
	Tags      []contactTagView `json:"tags"`
	Note      string           `json:"note,omitempty"`
}

type listContactsByTagOutput struct {
	Tag      string          `json:"tag"`
	Contacts []taggedContact `json:"contacts"`
}

func (s *server) listContactsByTag(ctx context.Context, _ *mcp.CallToolRequest, in listContactsByTagInput) (*mcp.CallToolResult, listContactsByTagOutput, error) {
	tag, err := store.ParseContactTag(in.Tag)
	if err != nil {
		return nil, listContactsByTagOutput{}, err
	}
	limit := clampInt(in.Limit, 50, 100)
	profiles, err := s.store.ListContactsByTag(ctx, tag.String(), limit)
	if err != nil {
		return nil, listContactsByTagOutput{}, err
	}
	out := listContactsByTagOutput{Tag: tag.String(), Contacts: make([]taggedContact, 0, len(profiles))}
	for _, profile := range profiles {
		out.Contacts = append(out.Contacts, taggedContact{
			ContactID: profile.ID,
			Name:      profile.Name,
			Tags:      s.tagViews(profile.Tags),
			Note:      profile.Note,
		})
	}
	return textResult(renderTaggedContacts(out)), out, nil
}

func renderTaggedContacts(out listContactsByTagOutput) string {
	if len(out.Contacts) == 0 {
		return fmt.Sprintf("No contacts tagged %s.", out.Tag)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s tagged %s.", count(len(out.Contacts), "contact", "contacts"), out.Tag)
	for _, c := range out.Contacts {
		fmt.Fprintf(&b, "\n\n- %s  %s  tags=%s", c.ContactID, displayName(c.Name), tagList(c.Tags))
		if c.Note != "" {
			fmt.Fprintf(&b, "\n  %s", oneLine(c.Note))
		}
	}
	return b.String()
}

type suggestInput struct {
	ContactID string `json:"contact_id,omitempty" jsonschema:"Scan this contact only. Omit to scan every contact."`
}

type suggestionItem struct {
	ID         int64   `json:"id"`
	ContactID  string  `json:"contact_id"`
	Name       string  `json:"name,omitempty"`
	Tag        string  `json:"tag"`
	Reason     string  `json:"reason"`
	Confidence float64 `json:"confidence"`
	Status     string  `json:"status"`
}

type suggestionListOutput struct {
	Suggestions []suggestionItem `json:"suggestions"`
}

func (s *server) suggestContactTags(ctx context.Context, _ *mcp.CallToolRequest, in suggestInput) (*mcp.CallToolResult, suggestionListOutput, error) {
	found, err := s.store.SuggestContactTags(ctx, in.ContactID)
	if errors.Is(err, store.ErrNotFound) {
		id := strings.TrimSpace(in.ContactID)
		return nil, suggestionListOutput{}, fmt.Errorf("contact_id %q not found; use find_contacts to get a valid one", id)
	}
	if err != nil {
		return nil, suggestionListOutput{}, err
	}
	out, err := s.suggestionOut(ctx, found)
	if err != nil {
		return nil, suggestionListOutput{}, err
	}
	return textResult(renderSuggestions(out.Suggestions, "pending")), out, nil
}

type listSuggestionsInput struct {
	ContactID string `json:"contact_id,omitempty" jsonschema:"Only proposals for this contact."`
	Tag       string `json:"tag,omitempty" jsonschema:"Only proposals for this tag."`
}

func (s *server) listTagSuggestions(ctx context.Context, _ *mcp.CallToolRequest, in listSuggestionsInput) (*mcp.CallToolResult, suggestionListOutput, error) {
	found, err := s.store.ListTagSuggestions(ctx, in.ContactID, in.Tag)
	if errors.Is(err, store.ErrNotFound) {
		return nil, suggestionListOutput{}, fmt.Errorf("contact_id %q not found; use find_contacts to get a valid one", strings.TrimSpace(in.ContactID))
	}
	if err != nil {
		return nil, suggestionListOutput{}, err
	}
	out, err := s.suggestionOut(ctx, found)
	if err != nil {
		return nil, suggestionListOutput{}, err
	}
	return textResult(renderSuggestions(out.Suggestions, "pending")), out, nil
}

func (s *server) suggestionOut(ctx context.Context, found []store.TagSuggestion) (suggestionListOutput, error) {
	ids := make([]string, len(found))
	for i, sug := range found {
		ids[i] = sug.ContactID
	}
	names, err := s.store.ContactNames(ctx, ids)
	if err != nil {
		return suggestionListOutput{}, err
	}
	out := suggestionListOutput{Suggestions: make([]suggestionItem, 0, len(found))}
	for _, sug := range found {
		out.Suggestions = append(out.Suggestions, suggestionItem{
			ID:         sug.ID,
			ContactID:  sug.ContactID,
			Name:       names[sug.ContactID],
			Tag:        sug.Tag.String(),
			Reason:     sug.Reason,
			Confidence: sug.Confidence,
			Status:     string(sug.Status),
		})
	}
	return out, nil
}

func renderSuggestions(items []suggestionItem, status string) string {
	if len(items) == 0 {
		return "No " + status + " tag suggestions."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s.", count(len(items), status+" tag suggestion", status+" tag suggestions"))
	for _, item := range items {
		fmt.Fprintf(&b, "\n\n- id=%d  %s  %s  %s  confidence=%.2f", item.ID, item.ContactID, displayName(item.Name), item.Tag, item.Confidence)
		if item.Reason != "" {
			fmt.Fprintf(&b, "\n  %s", item.Reason)
		}
	}
	return b.String()
}

type suggestionDecisionInput struct {
	ID  int64   `json:"id,omitempty" jsonschema:"One suggestion id from list_tag_suggestions."`
	IDs []int64 `json:"ids,omitempty" jsonschema:"Several suggestion ids. Use this or id."`
}

func (in suggestionDecisionInput) ids() ([]int64, error) {
	ids := make([]int64, 0, len(in.IDs)+1)
	if in.ID != 0 {
		ids = append(ids, in.ID)
	}
	ids = append(ids, in.IDs...)
	if len(ids) == 0 {
		return nil, errors.New("pass id or ids from list_tag_suggestions")
	}
	return ids, nil
}

func (s *server) acceptTagSuggestion(ctx context.Context, _ *mcp.CallToolRequest, in suggestionDecisionInput) (*mcp.CallToolResult, suggestionListOutput, error) {
	return s.decideSuggestions(ctx, in, true)
}

func (s *server) rejectTagSuggestion(ctx context.Context, _ *mcp.CallToolRequest, in suggestionDecisionInput) (*mcp.CallToolResult, suggestionListOutput, error) {
	return s.decideSuggestions(ctx, in, false)
}

func (s *server) decideSuggestions(ctx context.Context, in suggestionDecisionInput, accept bool) (*mcp.CallToolResult, suggestionListOutput, error) {
	ids, err := in.ids()
	if err != nil {
		return nil, suggestionListOutput{}, err
	}
	var found []store.TagSuggestion
	if accept {
		found, err = s.store.AcceptTagSuggestions(ctx, ids)
	} else {
		found, err = s.store.RejectTagSuggestions(ctx, ids)
	}
	if err != nil {
		var missing *store.MissingSuggestionError
		if errors.As(err, &missing) {
			return nil, suggestionListOutput{}, fmt.Errorf("suggestion %d not found; use list_tag_suggestions", missing.ID)
		}
		return nil, suggestionListOutput{}, err
	}
	out, err := s.suggestionOut(ctx, found)
	if err != nil {
		return nil, suggestionListOutput{}, err
	}
	return textResult(renderSuggestions(out.Suggestions, stringStatus(accept))), out, nil
}

func stringStatus(accept bool) string {
	if accept {
		return "accepted"
	}
	return "rejected"
}
