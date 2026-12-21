package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func (s *server) addFactTools(srv *mcp.Server) {
	local := &mcp.ToolAnnotations{
		ReadOnlyHint:    false,
		DestructiveHint: boolPtr(false),
		IdempotentHint:  true,
		OpenWorldHint:   boolPtr(false),
	}
	read := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)}

	mcp.AddTool(srv, &mcp.Tool{
		Name:  "upsert_contact_fact",
		Title: "Record a contact fact",
		Description: "Record one fact about a person in this archive: asked_about, promised, next_step, or detail. " +
			"The same open fact recorded again keeps the existing row. Pass id to revise an open fact. " +
			"Whitespace is collapsed. Nothing is sent to Facebook.",
		Annotations: local,
	}, s.upsertContactFact)

	mcp.AddTool(srv, &mcp.Tool{
		Name:  "resolve_next_step",
		Title: "Close a next step",
		Description: "Close one open next_step for a person. The row stays on the profile as resolved and drops off list_open_next_steps. " +
			"Closing it again changes nothing. A fact of another kind is left open. Nothing is sent to Facebook.",
		Annotations: local,
	}, s.resolveNextStep)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_open_next_steps",
		Title:       "List open next steps",
		Description: "People who have an open next step, the person with the oldest open step first. Each row has the open steps and how many of their messages are unread.",
		Annotations: read,
	}, s.listOpenNextSteps)
}

type factView struct {
	ID              int64  `json:"id"`
	Kind            string `json:"kind"`
	Text            string `json:"text"`
	Status          string `json:"status"`
	SourceChatID    string `json:"source_chat_id,omitempty"`
	SourceMessageID string `json:"source_message_id,omitempty"`
	CreatedAt       string `json:"created_at,omitempty"`
	CreatedMS       int64  `json:"created_at_ms"`
	UpdatedAt       string `json:"updated_at,omitempty"`
	UpdatedMS       int64  `json:"updated_at_ms,omitempty"`
	ResolvedAt      string `json:"resolved_at,omitempty"`
	ResolvedMS      int64  `json:"resolved_at_ms,omitempty"`
}

type contactSignalsView struct {
	LastIntent      string `json:"last_intent,omitempty"`
	LastIntentAt    string `json:"last_intent_at,omitempty"`
	LastIntentMS    int64  `json:"last_intent_at_ms,omitempty"`
	LastContactedAt string `json:"last_contacted_at,omitempty"`
	LastContactedMS int64  `json:"last_contacted_at_ms,omitempty"`
	LastFromMe      bool   `json:"last_from_me"`
	UnreadMessages  int    `json:"unread_messages"`
}

type profileMessageView struct {
	ChatID     string `json:"chat_id"`
	MessageID  string `json:"message_id"`
	SenderID   string `json:"sender_id"`
	SenderName string `json:"sender_name,omitempty"`
	FromMe     bool   `json:"from_me"`
	Time       string `json:"time,omitempty"`
	TS         int64  `json:"ts_ms"`
	Text       string `json:"text"`
	Kind       string `json:"kind,omitempty"`
	Intent     string `json:"intent,omitempty"`
	Truncated  bool   `json:"truncated,omitempty"`
	// Attachments and MediaNote describe a media message, as in read_messages.
	Attachments []mediaRef `json:"attachments,omitempty"`
	MediaNote   string     `json:"media_note,omitempty"`
}

func (s *server) factView(fact store.ContactFact) factView {
	return factView{
		ID:              fact.ID,
		Kind:            string(fact.Kind),
		Text:            fact.Text,
		Status:          string(fact.Status),
		SourceChatID:    fact.SourceChatID,
		SourceMessageID: fact.SourceMessageID,
		CreatedAt:       s.when(fact.CreatedAt),
		CreatedMS:       fact.CreatedAt,
		UpdatedAt:       s.when(fact.UpdatedAt),
		UpdatedMS:       fact.UpdatedAt,
		ResolvedAt:      s.when(fact.ResolvedAt),
		ResolvedMS:      fact.ResolvedAt,
	}
}

func (s *server) factViews(facts []store.ContactFact) []factView {
	out := make([]factView, 0, len(facts))
	for _, fact := range facts {
		out = append(out, s.factView(fact))
	}
	return out
}

func (s *server) chatViews(chats []store.ContactChat) []contactChatView {
	out := make([]contactChatView, 0, len(chats))
	for _, chat := range chats {
		out = append(out, contactChatView{
			ChatID:         chat.ID,
			Name:           chat.Name,
			Kind:           chat.Kind,
			LastActivity:   s.when(chat.LastActivity),
			LastActivityMS: chat.LastActivity,
		})
	}
	return out
}

func (s *server) signalView(sig store.ContactSignals) contactSignalsView {
	return contactSignalsView{
		LastIntent:      sig.LastIntent,
		LastIntentAt:    s.when(sig.LastIntentAt),
		LastIntentMS:    sig.LastIntentAt,
		LastContactedAt: s.when(sig.LastContactedAt),
		LastContactedMS: sig.LastContactedAt,
		LastFromMe:      sig.LastFromMe,
		UnreadMessages:  sig.UnreadMessages,
	}
}

func (s *server) profileOut(ctx context.Context, profile store.PersonProfile) (getContactOutput, error) {
	aliases := profile.Aliases
	if aliases == nil {
		aliases = []string{}
	}
	out := getContactOutput{
		ContactID:          profile.ID,
		Name:               profile.Name,
		FacebookID:         profile.FacebookID,
		Aliases:            aliases,
		Groups:             s.chatViews(profile.Groups),
		Tags:               s.tagViews(profile.Tags),
		Note:               profile.Note,
		UpdatedAt:          s.when(profile.NoteUpdatedAt),
		UpdatedMS:          profile.NoteUpdatedAt,
		Chats:              s.chatViews(profile.Chats),
		Signals:            s.signalView(profile.Signals),
		OpenNextSteps:      s.factViews(profile.OpenNextSteps()),
		OpenFacts:          s.factViews(profile.OpenFacts),
		OpenFactsTruncated: profile.FactsTruncated,
		ResolvedFacts:      s.factViews(profile.ResolvedFacts),
		Recent:             make([]profileMessageView, 0, len(profile.Recent)),
		MergedIDs:          profile.MergedIDs,
		PendingFacts:       s.proposalViews(profile.PendingFacts),
	}
	names, err := s.profileSenderNames(ctx, profile.Recent)
	if err != nil {
		return getContactOutput{}, err
	}
	media := make([]messageRef, 0, len(profile.Recent))
	for _, msg := range profile.Recent {
		media = append(media, messageRef{ID: msg.ID, ChatID: msg.ChatID, Kind: msg.Kind, Text: msg.Text})
	}
	if err = s.attachMedia(ctx, media); err != nil {
		return getContactOutput{}, fmt.Errorf("read media: %w", err)
	}
	for i, msg := range profile.Recent {
		text, truncated := clip(oneLine(msg.Text), snippetRunes)
		view := profileMessageView{
			Kind:        msg.Kind,
			Attachments: media[i].Attachments,
			MediaNote:   media[i].MediaNote,
			ChatID:      msg.ChatID,
			MessageID:   msg.ID,
			SenderID:    msg.SenderID,
			FromMe:      msg.FromMe,
			Time:        s.when(msg.TS),
			TS:          msg.TS,
			Text:        text,
			Intent:      msg.Intent,
			Truncated:   truncated,
		}
		if msg.FromMe {
			view.SenderName = "You"
		} else {
			view.SenderName = names[msg.SenderID]
		}
		out.Recent = append(out.Recent, view)
	}
	return out, nil
}

func (s *server) profileSenderNames(ctx context.Context, msgs []store.ProfileMessage) (map[string]string, error) {
	ids := make([]string, 0, len(msgs))
	for _, msg := range msgs {
		if !msg.FromMe {
			ids = append(ids, msg.SenderID)
		}
	}
	return s.store.ContactNames(ctx, ids)
}

func renderMemory(b *strings.Builder, out getContactOutput) {
	fmt.Fprintf(b, "\nsignals: last_intent=%s", orNone(out.Signals.LastIntent))
	if out.Signals.LastContactedAt != "" {
		who := "them"
		if out.Signals.LastFromMe {
			who = "you"
		}
		fmt.Fprintf(b, " last_contacted=%s from %s", out.Signals.LastContactedAt, who)
	} else {
		b.WriteString(" last_contacted=(none)")
	}
	fmt.Fprintf(b, " unread=%d", out.Signals.UnreadMessages)
	if len(out.PendingFacts) > 0 {
		b.WriteString("\nproposed facts (review with accept_fact_proposal or reject_fact_proposal):")
		for _, p := range out.PendingFacts {
			fmt.Fprintf(b, "\n- proposal=%d  %s  %s  (%s)", p.ID, p.Kind, p.Text, p.Reason)
		}
	}
	b.WriteString("\nopen next steps:")
	writeFactLines(b, out.OpenNextSteps)
	b.WriteString("\nfacts:")
	writeFactLines(b, otherOpenFacts(out.OpenFacts))
	if out.OpenFactsTruncated {
		b.WriteString("\nopen facts truncated")
	}
	b.WriteString("\nclosed:")
	writeFactLines(b, out.ResolvedFacts)
	b.WriteString("\nrecent:")
	if len(out.Recent) == 0 {
		b.WriteString(" (none)")
		return
	}
	for _, msg := range out.Recent {
		name := msg.SenderName
		if msg.FromMe {
			name = "You"
		} else if name == "" {
			name = msg.SenderID
		}
		body := displaySnippet(messageRef{
			Text: msg.Text, Kind: msg.Kind, Truncated: msg.Truncated,
			Attachments: msg.Attachments, MediaNote: msg.MediaNote,
		})
		fmt.Fprintf(b, "\n- %s  %s  %s: %s%s", msg.Time, msg.ChatID, name, body, intentNote(msg.Intent))
	}
}

func otherOpenFacts(facts []factView) []factView {
	out := []factView{}
	for _, fact := range facts {
		if fact.Kind != string(store.FactNextStep) {
			out = append(out, fact)
		}
	}
	return out
}

func writeFactLines(b *strings.Builder, facts []factView) {
	if len(facts) == 0 {
		b.WriteString(" (none)")
		return
	}
	for _, fact := range facts {
		fmt.Fprintf(b, "\n- id=%d  %s  %s", fact.ID, fact.Kind, fact.Text)
		if fact.Status != "" && fact.Status != string(store.FactOpen) {
			fmt.Fprintf(b, "  %s", fact.Status)
		}
	}
}

func nameList(names []string) string {
	if len(names) == 0 {
		return "(none)"
	}
	return strings.Join(names, ", ")
}

func groupList(groups []contactChatView) string {
	if len(groups) == 0 {
		return "(none)"
	}
	parts := make([]string, len(groups))
	for i, group := range groups {
		parts[i] = group.ChatID + " " + displayName(group.Name)
	}
	return strings.Join(parts, ", ")
}

func orNone(value string) string {
	if value == "" {
		return "(none)"
	}
	return value
}

type upsertFactInput struct {
	ContactID       string `json:"contact_id" jsonschema:"Contact id from find_contacts or get_contact."`
	Kind            string `json:"kind" jsonschema:"asked_about, promised, next_step, or detail."`
	Text            string `json:"text" jsonschema:"What they asked, what was promised, the next step, or a detail. At most 500 characters. The same open text is stored once."`
	ID              int64  `json:"id,omitempty" jsonschema:"Fact id to revise. Omit to record a fact, or to keep the open fact that already has this text."`
	SourceChatID    string `json:"source_chat_id,omitempty" jsonschema:"Chat of the message this fact came from. Set together with source_message_id."`
	SourceMessageID string `json:"source_message_id,omitempty" jsonschema:"Message this fact came from. Set together with source_chat_id."`
}

type factWriteOutput struct {
	ContactID string   `json:"contact_id"`
	Outcome   string   `json:"outcome"`
	Fact      factView `json:"fact"`
}

func (s *server) upsertContactFact(ctx context.Context, _ *mcp.CallToolRequest, in upsertFactInput) (*mcp.CallToolResult, factWriteOutput, error) {
	contactID := strings.TrimSpace(in.ContactID)
	if contactID == "" {
		return nil, factWriteOutput{}, errors.New("contact_id is required; use find_contacts to get one")
	}
	result, err := s.store.UpsertContactFact(ctx, store.FactInput{
		ID:              in.ID,
		ContactID:       contactID,
		Kind:            in.Kind,
		Text:            in.Text,
		SourceChatID:    in.SourceChatID,
		SourceMessageID: in.SourceMessageID,
	})
	if err != nil {
		return nil, factWriteOutput{}, factWriteError(err, contactID)
	}
	out := factWriteOutput{ContactID: contactID, Outcome: string(result.Outcome), Fact: s.factView(result.Fact)}
	return textResult(renderFactWrite(contactID, result)), out, nil
}

type resolveNextStepInput struct {
	ContactID string `json:"contact_id" jsonschema:"Contact the next step belongs to."`
	FactID    int64  `json:"fact_id" jsonschema:"Id of an open next_step from get_contact or list_open_next_steps."`
}

func (s *server) resolveNextStep(ctx context.Context, _ *mcp.CallToolRequest, in resolveNextStepInput) (*mcp.CallToolResult, factWriteOutput, error) {
	contactID := strings.TrimSpace(in.ContactID)
	if contactID == "" {
		return nil, factWriteOutput{}, errors.New("contact_id is required; use find_contacts to get one")
	}
	result, err := s.store.ResolveNextStep(ctx, contactID, in.FactID)
	if err != nil {
		return nil, factWriteOutput{}, factWriteError(err, contactID)
	}
	out := factWriteOutput{ContactID: contactID, Outcome: string(result.Outcome), Fact: s.factView(result.Fact)}
	return textResult(renderResolve(contactID, result)), out, nil
}

func factWriteError(err error, contactID string) error {
	var missing *store.MissingFactError
	if errors.As(err, &missing) {
		return fmt.Errorf("fact %d not found; use get_contact or list_open_next_steps", missing.ID)
	}
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("contact_id %q not found; use find_contacts to get a valid one", contactID)
	}
	return err
}

func renderFactWrite(contactID string, result store.FactWriteResult) string {
	fact := result.Fact
	switch result.Outcome {
	case store.OutcomeCreated:
		return fmt.Sprintf("Recorded %s id=%d on %s: %s", fact.Kind, fact.ID, contactID, fact.Text)
	case store.OutcomeUnchanged:
		return fmt.Sprintf("%s id=%d is already open on %s: %s", fact.Kind, fact.ID, contactID, fact.Text)
	case store.OutcomeUpdated:
		return fmt.Sprintf("Updated %s id=%d on %s: %s", fact.Kind, fact.ID, contactID, fact.Text)
	default:
		return fmt.Sprintf("%s id=%d on %s: %s", fact.Kind, fact.ID, contactID, fact.Text)
	}
}

func renderResolve(contactID string, result store.FactWriteResult) string {
	switch result.Outcome {
	case store.OutcomeResolved:
		return fmt.Sprintf("Closed next step id=%d on %s.", result.Fact.ID, contactID)
	case store.OutcomeAlreadyResolved:
		return fmt.Sprintf("Next step id=%d on %s is already closed.", result.Fact.ID, contactID)
	default:
		return fmt.Sprintf("Next step id=%d on %s is %s.", result.Fact.ID, contactID, result.Fact.Status)
	}
}

type listOpenNextStepsInput struct {
	Limit int `json:"limit,omitempty" jsonschema:"How many people to return, 1-100. Default 50. The person with the oldest open step is first."`
}

type waitingContact struct {
	ContactID      string     `json:"contact_id"`
	Name           string     `json:"name"`
	UnreadMessages int        `json:"unread_messages"`
	NextSteps      []factView `json:"next_steps"`
}

type listOpenNextStepsOutput struct {
	Contacts []waitingContact `json:"contacts"`
}

func (s *server) listOpenNextSteps(ctx context.Context, _ *mcp.CallToolRequest, in listOpenNextStepsInput) (*mcp.CallToolResult, listOpenNextStepsOutput, error) {
	limit := clampInt(in.Limit, 50, 100)
	contacts, err := s.openNextStepViews(ctx, limit)
	if err != nil {
		return nil, listOpenNextStepsOutput{}, err
	}
	out := listOpenNextStepsOutput{Contacts: contacts}
	return textResult(renderOpenNextSteps(out)), out, nil
}

func (s *server) openNextStepViews(ctx context.Context, limit int) ([]waitingContact, error) {
	found, err := s.store.ListOpenNextSteps(ctx, limit)
	if err != nil {
		return nil, err
	}
	contacts := make([]waitingContact, 0, len(found))
	for _, person := range found {
		contacts = append(contacts, waitingContact{
			ContactID:      person.ID,
			Name:           person.Name,
			UnreadMessages: person.UnreadMessages,
			NextSteps:      s.factViews(person.Steps),
		})
	}
	return contacts, nil
}

func renderOpenNextSteps(out listOpenNextStepsOutput) string {
	if len(out.Contacts) == 0 {
		return "No open next steps."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s with an open next step.", count(len(out.Contacts), "person", "people"))
	for _, person := range out.Contacts {
		fmt.Fprintf(&b, "\n\n- %s  %s  unread=%d", person.ContactID, displayName(person.Name), person.UnreadMessages)
		for _, step := range person.NextSteps {
			fmt.Fprintf(&b, "\n  id=%d  %s", step.ID, step.Text)
			if step.CreatedAt != "" {
				fmt.Fprintf(&b, "  since=%s", step.CreatedAt)
			}
		}
	}
	return b.String()
}
