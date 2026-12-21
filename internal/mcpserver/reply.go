package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/intent"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

const (
	replyModeNoModel = "no_model"
	replyModeDraft   = "draft"
	replyModeError   = "draft_error"

	replySourceTemplate = "template"
	replySourceModel    = "model"

	replyDefaultLimit = 20
	replyMaxLimit     = 40

	// replyRules is the only instruction a drafter is given besides the brief.
	replyRules = "Use only contact, messages, intent and target_message_id in this object. Do not add a price, a date, a time, or a promise that is not written there. If what you need is missing, ask for it or leave the draft blank and set needs_input."
)

// ReplyGenerator drafts replies from a brief. The brief is the only context
// it receives. A nil generator leaves suggest_reply on the template.
type ReplyGenerator interface {
	Draft(ctx context.Context, brief []byte) (string, error)
}

func (s *server) addReplyTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:  "suggest_reply",
		Title: "Suggest a reply",
		Description: "Draft a reply from one conversation and that person's profile: recent messages, name, tags, note, facts, open next steps, and the intent of the latest inbound message. " +
			"Drafts use only that context. A missing price, time, or detail is asked for or left blank. Nothing is sent. " +
			"Without a reply hook the result is a template marked no_model.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, s.suggestReply)
}

type suggestReplyInput struct {
	ChatID    string `json:"chat_id" jsonschema:"Conversation id from catch_up, list_chats or find_contacts."`
	MessageID string `json:"message_id,omitempty" jsonschema:"Draft for this message. Omit to use the latest message from the other person."`
	Limit     int    `json:"limit,omitempty" jsonschema:"How many recent messages to include, 1-40. Default 20."`
}

type replyFactView struct {
	ID     int64  `json:"id"`
	Kind   string `json:"kind"`
	Text   string `json:"text"`
	Status string `json:"status"`
}

type replyContactView struct {
	ID             string          `json:"id"`
	Name           string          `json:"name"`
	Tags           []string        `json:"tags"`
	Note           string          `json:"note,omitempty"`
	Facts          []replyFactView `json:"facts"`
	NextSteps      []replyFactView `json:"next_steps"`
	Resolved       []replyFactView `json:"resolved"`
	LastIntent     string          `json:"last_intent,omitempty"`
	FactsTruncated bool            `json:"facts_truncated,omitempty"`
}

type replyMessageView struct {
	ID         string `json:"id"`
	SenderID   string `json:"sender_id,omitempty"`
	SenderName string `json:"sender_name,omitempty"`
	FromMe     bool   `json:"from_me"`
	Time       string `json:"time,omitempty"`
	TS         int64  `json:"ts_ms"`
	Text       string `json:"text"`
	Intent     string `json:"intent,omitempty"`
	Truncated  bool   `json:"truncated,omitempty"`
	FullLength int    `json:"full_length,omitempty"`
}

// replyContextView is the brief. The reply hook receives this object and nothing else.
type replyContextView struct {
	ChatID         string             `json:"chat_id"`
	Name           string             `json:"name"`
	Kind           string             `json:"kind"`
	Intent         string             `json:"intent,omitempty"`
	ContactID      string             `json:"contact_id,omitempty"`
	ContactMissing bool               `json:"contact_missing,omitempty"`
	Truncated      bool               `json:"truncated,omitempty"`
	NewerCount     int                `json:"newer_count,omitempty"`
	TargetID       string             `json:"target_message_id,omitempty"`
	Contact        *replyContactView  `json:"contact,omitempty"`
	Messages       []replyMessageView `json:"messages"`
	Rules          string             `json:"rules"`
}

type replyDraftView struct {
	Text       string   `json:"text"`
	Source     string   `json:"source"`
	NeedsInput bool     `json:"needs_input"`
	Missing    []string `json:"missing,omitempty"`
	Ungrounded bool     `json:"ungrounded,omitempty"`
	Rejected   string   `json:"rejected,omitempty"`
}

type suggestReplyOutput struct {
	Mode       string           `json:"mode"`
	Sent       bool             `json:"sent"`
	Context    replyContextView `json:"context"`
	Drafts     []replyDraftView `json:"drafts"`
	DraftError string           `json:"draft_error,omitempty"`
}

func (s *server) suggestReply(ctx context.Context, _ *mcp.CallToolRequest, in suggestReplyInput) (*mcp.CallToolResult, suggestReplyOutput, error) {
	chatID := strings.TrimSpace(in.ChatID)
	if chatID == "" {
		return nil, suggestReplyOutput{}, errors.New("chat_id is required; get one from catch_up, list_chats or find_contacts")
	}
	limit := clampInt(in.Limit, replyDefaultLimit, replyMaxLimit)
	brief, err := s.store.ReplyBrief(ctx, store.ReplyQuery{
		ChatID:    chatID,
		MessageID: in.MessageID,
		Limit:     limit,
	})
	var missing *store.MissingMessageError
	if errors.As(err, &missing) {
		return nil, suggestReplyOutput{}, fmt.Errorf("message_id %q not found in chat %q; use read_messages to get one", missing.MessageID, missing.ChatID)
	}
	if errors.Is(err, store.ErrNotFound) {
		return nil, suggestReplyOutput{}, fmt.Errorf("chat_id %q not found; use find_contacts or list_chats to get a valid one", chatID)
	}
	if err != nil {
		return nil, suggestReplyOutput{}, fmt.Errorf("suggest reply: %w", err)
	}
	view, err := s.replyView(ctx, brief)
	if err != nil {
		return nil, suggestReplyOutput{}, err
	}
	out := suggestReplyOutput{
		Mode:    replyModeNoModel,
		Sent:    false,
		Context: view,
		Drafts:  groundDrafts([]replyDraftView{templateDraft(view)}, groundingCorpus(view)),
	}
	if s.opts.ReplyGenerator == nil {
		return textResult(renderSuggestReply(out)), out, nil
	}
	payload, err := json.Marshal(view)
	if err != nil {
		return nil, suggestReplyOutput{}, fmt.Errorf("encode reply brief: %w", err)
	}
	raw, err := s.opts.ReplyGenerator.Draft(ctx, payload)
	if err != nil {
		out.Mode = replyModeError
		out.DraftError = err.Error()
		return textResult(renderSuggestReply(out)), out, nil
	}
	drafts, err := parseReplyDrafts(raw)
	if err != nil {
		out.Mode = replyModeError
		out.DraftError = err.Error()
		return textResult(renderSuggestReply(out)), out, nil
	}
	out.Mode = replyModeDraft
	out.Drafts = groundDrafts(drafts, groundingCorpus(view))
	return textResult(renderSuggestReply(out)), out, nil
}

func (s *server) replyView(ctx context.Context, brief store.ReplyBrief) (replyContextView, error) {
	names, err := s.senderNames(ctx, brief.Messages)
	if err != nil {
		return replyContextView{}, fmt.Errorf("read sender names: %w", err)
	}
	view := replyContextView{
		ChatID:         brief.ChatID,
		Name:           brief.Name,
		Kind:           brief.Kind,
		Intent:         brief.Intent,
		ContactMissing: brief.ContactMissing,
		Truncated:      brief.Truncated,
		NewerCount:     brief.NewerCount,
		Messages:       make([]replyMessageView, 0, len(brief.Messages)),
		Rules:          replyRules,
	}
	if brief.ContactMissing {
		view.ContactID = brief.ContactID
	}
	if brief.Target != nil {
		view.TargetID = brief.Target.ID
	}
	if brief.Person != nil {
		view.Contact = contactView(*brief.Person)
	}
	for _, msg := range brief.Messages {
		view.Messages = append(view.Messages, replyMessage(s, msg, names))
	}
	return view, nil
}

func contactView(person store.ReplyPerson) *replyContactView {
	return &replyContactView{
		ID:             person.ID,
		Name:           person.Name,
		Tags:           person.Tags,
		Note:           person.Note,
		Facts:          factViews(person.Facts),
		NextSteps:      factViews(person.NextSteps),
		Resolved:       factViews(person.Resolved),
		LastIntent:     person.LastIntent,
		FactsTruncated: person.FactsTruncated,
	}
}

func factViews(facts []store.ReplyFact) []replyFactView {
	out := make([]replyFactView, 0, len(facts))
	for _, fact := range facts {
		out = append(out, replyFactView{ID: fact.ID, Kind: fact.Kind, Text: fact.Text, Status: fact.Status})
	}
	return out
}

func replyMessage(s *server, msg store.Message, names map[string]string) replyMessageView {
	text := msg.Text
	view := replyMessageView{
		ID:       msg.ID,
		SenderID: msg.SenderID,
		FromMe:   msg.FromMe,
		Time:     s.when(msg.TS),
		TS:       msg.TS,
		Text:     text,
		Intent:   msg.Intent,
	}
	if !msg.FromMe {
		view.SenderName = names[msg.SenderID]
	}
	if clipped, ok := clip(text, messageRunes); ok {
		view.Text = clipped
		view.Truncated = true
		view.FullLength = utf8.RuneCountInString(text)
	}
	return view
}

type replyTemplate struct {
	missing string
	ask     string // English
	askRO   string // used when the conversation is in Romanian
	known   func(replyContextView) bool
}

// replyTemplates is the offline voice. A known fact is not copied into the
// sentence: the template cannot tell an internal note from words worth sending.
// It leaves the sentence blank and sets needs_input. A missing fact becomes
// the ask, which states the gap and does not fill it.
var replyTemplates = map[string]replyTemplate{
	intent.Price:      {missing: "price", ask: "I don't have the price noted.", askRO: "Nu am prețul notat.", known: priceKnown},
	intent.Scheduling: {missing: "time", ask: "I don't have the time noted.", askRO: "Nu am ora notată.", known: timeKnown},
	intent.Transport:  {missing: "time", ask: "I don't have the transport date noted.", askRO: "Nu am data transportului notată.", known: timeKnown},
	intent.Adoption:   {missing: "detail", ask: "What are you looking for?", askRO: "Spune-mi ce cauți.", known: detailKnown},
	intent.Other:      {ask: "I've seen your message.", askRO: "Am văzut."},
	intent.Spam:       {missing: "reply"},
}

func templateDraft(view replyContextView) replyDraftView {
	draft := replyDraftView{Source: replySourceTemplate, NeedsInput: true}
	label, inbound := focusIntent(view)
	if !inbound {
		draft.Missing = []string{"conversation"}
		if len(view.Messages) > 0 {
			draft.Missing = []string{"inbound"}
		}
		return draft
	}
	rule, ok := replyTemplates[label]
	if !ok {
		rule = replyTemplates[intent.Other]
	}
	if label == intent.Spam {
		draft.NeedsInput = false
		draft.Missing = []string{"reply"}
		return draft
	}
	if rule.known != nil && rule.known(view) {
		return draft
	}
	draft.Text = rule.ask
	if inRomanian(view.Messages) {
		draft.Text = rule.askRO
	}
	if rule.missing != "" {
		draft.Missing = []string{rule.missing}
	}
	return draft
}

// romanianWords are common words, without diacritics, that English, French,
// Spanish and Italian messages do not use.
var romanianWords = map[string]bool{
	"acum": true, "buna": true, "cand": true, "daca": true, "foarte": true,
	"multumesc": true, "pentru": true, "poti": true, "puteti": true,
	"sunt": true, "trimit": true, "unde": true, "vreau": true,
}

// inRomanian reports whether any message shown reads as Romanian, by its
// letters or by a common word. Templates are English otherwise.
func inRomanian(msgs []replyMessageView) bool {
	for _, msg := range msgs {
		if strings.ContainsAny(msg.Text, "ăĂșȘțȚşŞţŢ") {
			return true
		}
		for _, word := range strings.FieldsFunc(store.Fold(msg.Text), func(r rune) bool { return !unicode.IsLetter(r) }) {
			if romanianWords[word] {
				return true
			}
		}
	}
	return false
}

// focusIntent is the inbound message the draft answers.
// A selected inbound message wins. Otherwise the latest inbound intent is used.
func focusIntent(view replyContextView) (string, bool) {
	if msg := messageByID(view.Messages, view.TargetID); msg != nil && !msg.FromMe {
		return inboundLabel(msg.Intent, view.Intent), true
	}
	for i := len(view.Messages) - 1; i >= 0; i-- {
		if !view.Messages[i].FromMe {
			return inboundLabel(view.Messages[i].Intent, view.Intent), true
		}
	}
	if view.Intent != "" {
		return view.Intent, true
	}
	return "", false
}

func inboundLabel(messageIntent, latest string) string {
	if messageIntent != "" {
		return messageIntent
	}
	if latest != "" {
		return latest
	}
	return intent.Other
}

func messageByID(msgs []replyMessageView, id string) *replyMessageView {
	if id == "" {
		return nil
	}
	for i := range msgs {
		if msgs[i].ID == id {
			return &msgs[i]
		}
	}
	return nil
}

func priceKnown(view replyContextView) bool {
	if view.Contact == nil {
		return false
	}
	if len(digitRuns(view.Contact.Note)) > 0 {
		return true
	}
	for _, fact := range openMemory(view) {
		if len(digitRuns(fact.Text)) > 0 {
			return true
		}
	}
	return false
}

func timeKnown(view replyContextView) bool {
	if view.Contact == nil {
		return false
	}
	if hasTimeToken(view.Contact.Note) {
		return true
	}
	for _, fact := range openMemory(view) {
		if hasTimeToken(fact.Text) {
			return true
		}
	}
	return false
}

func detailKnown(view replyContextView) bool {
	return len(openMemory(view)) > 0
}

// openMemory is the detail and promised rows. Next steps are tasks, not answers.
func openMemory(view replyContextView) []replyFactView {
	if view.Contact == nil {
		return nil
	}
	var out []replyFactView
	for _, fact := range view.Contact.Facts {
		if fact.Status != "" && fact.Status != string(store.FactOpen) {
			continue
		}
		if fact.Kind == string(store.FactDetail) || fact.Kind == string(store.FactPromised) {
			out = append(out, fact)
		}
	}
	return out
}

func hasTimeToken(text string) bool {
	if len(digitRuns(text)) > 0 {
		return true
	}
	words := foldedWords(text)
	for _, word := range replyTimeWords {
		if words[word] {
			return true
		}
	}
	return false
}

func parseReplyDrafts(raw string) ([]replyDraftView, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("reply hook returned nothing")
	}
	var wrapped struct {
		Drafts []replyDraftView `json:"drafts"`
	}
	if json.Unmarshal([]byte(raw), &wrapped) == nil && wrapped.Drafts != nil {
		if len(wrapped.Drafts) == 0 {
			return nil, errors.New("reply hook returned no drafts")
		}
		return markModelDrafts(wrapped.Drafts), nil
	}
	var list []replyDraftView
	if json.Unmarshal([]byte(raw), &list) == nil && list != nil {
		if len(list) == 0 {
			return nil, errors.New("reply hook returned no drafts")
		}
		return markModelDrafts(list), nil
	}
	if strings.HasPrefix(raw, "{") || strings.HasPrefix(raw, "[") {
		return nil, errors.New("reply hook JSON has no drafts")
	}
	return markModelDrafts([]replyDraftView{{Text: raw}}), nil
}

func markModelDrafts(in []replyDraftView) []replyDraftView {
	out := make([]replyDraftView, 0, len(in))
	for _, draft := range in {
		draft.Text = strings.TrimSpace(draft.Text)
		draft.Source = replySourceModel
		draft.Ungrounded = false
		draft.Rejected = ""
		if draft.Text == "" {
			draft.NeedsInput = true
		}
		out = append(out, draft)
	}
	return out
}

func groundDrafts(drafts []replyDraftView, corpus string) []replyDraftView {
	out := make([]replyDraftView, len(drafts))
	for i, draft := range drafts {
		out[i] = holdUngrounded(draft, corpus)
	}
	return out
}

// holdUngrounded clears a draft that adds a number or a day the brief does not
// contain. The original text stays on Rejected so it can be seen and not sent.
// A digit run matches only the same run bounded by non-digits, so 15 does not
// count as grounded by 150.
func holdUngrounded(draft replyDraftView, corpus string) replyDraftView {
	if draft.Text == "" || !ungroundedText(draft.Text, corpus) {
		return draft
	}
	draft.Rejected = draft.Text
	draft.Text = ""
	draft.Ungrounded = true
	draft.NeedsInput = true
	draft.Missing = appendMissing(draft.Missing, "grounding")
	return draft
}

func ungroundedText(text, corpus string) bool {
	for _, run := range digitRuns(text) {
		if !corpusHasRun(corpus, run) {
			return true
		}
	}
	said := foldedWords(text)
	known := foldedWords(corpus)
	for _, word := range replyTimeWords {
		if said[word] && !known[word] {
			return true
		}
	}
	return false
}

func digitRuns(text string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) == 0 {
			return
		}
		out = append(out, string(cur))
		cur = cur[:0]
	}
	for _, r := range text {
		if r >= '0' && r <= '9' {
			cur = append(cur, r)
			continue
		}
		flush()
	}
	flush()
	return out
}

func corpusHasRun(corpus, run string) bool {
	rest := corpus
	for {
		i := strings.Index(rest, run)
		if i < 0 {
			return false
		}
		before := i == 0 || !isASCIIDigit(rest[i-1])
		end := i + len(run)
		after := end >= len(rest) || !isASCIIDigit(rest[end])
		if before && after {
			return true
		}
		rest = rest[i+1:]
	}
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

var replyTimeWords = []string{
	"maine", "tomorrow",
	"luni", "monday",
	"marti", "tuesday",
	"miercuri", "wednesday",
	"joi", "thursday",
	"vineri", "friday",
	"sambata", "saturday",
	"duminica", "sunday",
}

func foldedWords(text string) map[string]bool {
	out := map[string]bool{}
	for _, word := range strings.FieldsFunc(store.Fold(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		out[word] = true
	}
	return out
}

func groundingCorpus(view replyContextView) string {
	var b strings.Builder
	if view.Contact != nil {
		writeLine(&b, view.Contact.Name)
		writeLine(&b, view.Contact.Note)
		for _, tag := range view.Contact.Tags {
			writeLine(&b, tag)
		}
		for _, fact := range view.Contact.Facts {
			writeLine(&b, fact.Text)
		}
		for _, fact := range view.Contact.Resolved {
			writeLine(&b, fact.Text)
		}
	}
	for _, msg := range view.Messages {
		writeLine(&b, msg.Text)
		writeLine(&b, msg.SenderName)
	}
	return b.String()
}

func writeLine(b *strings.Builder, text string) {
	if text == "" {
		return
	}
	b.WriteString(text)
	b.WriteByte('\n')
}

func appendMissing(have []string, item string) []string {
	for _, got := range have {
		if got == item {
			return have
		}
	}
	return append(have, item)
}

func renderSuggestReply(out suggestReplyOutput) string {
	var b strings.Builder
	switch out.Mode {
	case replyModeDraft:
		b.WriteString("Draft from the reply hook. Nothing was sent.")
	case replyModeError:
		fmt.Fprintf(&b, "Reply hook failed (%s). Nothing was sent. The draft below is the template.", out.DraftError)
	case replyModeNoModel:
		b.WriteString("No reply hook is configured. This draft is a template, not a model reply. Nothing was sent.")
	default:
		b.WriteString("Nothing was sent.")
	}
	ctx := out.Context
	fmt.Fprintf(&b, "\n\nChat %s  %s  %s", ctx.ChatID, displayName(ctx.Name), ctx.Kind)
	fmt.Fprintf(&b, "\nintent: %s", orNone(ctx.Intent))
	if ctx.TargetID != "" {
		fmt.Fprintf(&b, "\ntarget: %s", ctx.TargetID)
	}
	writeReplyContact(&b, ctx)
	if ctx.Truncated {
		b.WriteString("\nmessages truncated")
	}
	if ctx.NewerCount > 0 {
		fmt.Fprintf(&b, "\n%d newer messages are outside this window", ctx.NewerCount)
	}
	b.WriteString("\n\nrecent:")
	if len(ctx.Messages) == 0 {
		b.WriteString(" none")
	}
	for _, msg := range ctx.Messages {
		name := msg.SenderName
		if msg.FromMe {
			name = "You"
		} else if name == "" {
			name = msg.SenderID
		}
		fmt.Fprintf(&b, "\n%s  %s: %s%s", msg.Time, name, msg.Text, intentNote(msg.Intent))
	}
	b.WriteString("\n\ndrafts:")
	for _, draft := range out.Drafts {
		b.WriteString("\n- ")
		b.WriteString(draft.Source)
		if draft.NeedsInput {
			b.WriteString(", needs input")
		}
		if len(draft.Missing) > 0 {
			fmt.Fprintf(&b, " (%s)", strings.Join(draft.Missing, ", "))
		}
		if draft.Ungrounded {
			b.WriteString(", rejected")
		}
		switch {
		case draft.Text != "":
			fmt.Fprintf(&b, ": %s", draft.Text)
		case draft.Rejected != "":
			fmt.Fprintf(&b, ": do not send %q", draft.Rejected)
		default:
			b.WriteString(": (blank)")
		}
	}
	return b.String()
}

func writeReplyContact(b *strings.Builder, ctx replyContextView) {
	if ctx.ContactMissing {
		fmt.Fprintf(b, "\ncontact: missing (%s)", orNone(ctx.ContactID))
		return
	}
	if ctx.Contact == nil {
		b.WriteString("\ncontact: (none)")
		return
	}
	fmt.Fprintf(b, "\ncontact: %s  %s", ctx.Contact.ID, displayName(ctx.Contact.Name))
	b.WriteString("\ntags: ")
	if len(ctx.Contact.Tags) == 0 {
		b.WriteString("(none)")
	} else {
		b.WriteString(strings.Join(ctx.Contact.Tags, ", "))
	}
	fmt.Fprintf(b, "\nnote: %s", orNone(ctx.Contact.Note))
	fmt.Fprintf(b, "\nlast_intent: %s", orNone(ctx.Contact.LastIntent))
	b.WriteString("\nnext steps:")
	writeReplyFacts(b, ctx.Contact.NextSteps)
	b.WriteString("\nfacts:")
	writeReplyFacts(b, ctx.Contact.Facts)
}

func writeReplyFacts(b *strings.Builder, facts []replyFactView) {
	if len(facts) == 0 {
		b.WriteString(" (none)")
		return
	}
	for _, fact := range facts {
		fmt.Fprintf(b, "\n- id=%d  %s  %s", fact.ID, fact.Kind, fact.Text)
	}
}

// ReplyGeneratorFromEnv returns the hook named by MEZZENGER_REPLY_CMD.
// An empty variable means no hook, and suggest_reply stays on the template.
func ReplyGeneratorFromEnv() ReplyGenerator {
	command := strings.TrimSpace(os.Getenv("MEZZENGER_REPLY_CMD"))
	if command == "" {
		return nil
	}
	return commandReplyGenerator{command: command}
}

type commandReplyGenerator struct {
	command string
}

func (c commandReplyGenerator) Draft(ctx context.Context, brief []byte) (string, error) {
	fields := strings.Fields(c.command)
	if len(fields) == 0 {
		return "", errors.New("reply hook: empty command")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, fields[0], fields[1:]...)
	cmd.Stdin = bytes.NewReader(brief)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return "", fmt.Errorf("reply hook: %s", msg)
	}
	return strings.TrimSpace(stdout.String()), nil
}
