package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	DraftPending   = "draft"
	DraftApproved  = "approved"
	DraftSending   = "sending"
	DraftSent      = "sent"
	DraftUncertain = "uncertain"
)

var (
	ErrDraftChanged = errors.New("draft changed or its current state does not allow this action; reopen it")
	// ErrReplyNotSent means that delivery was never attempted. Other send
	// failures may occur after Messenger accepted the text.
	ErrReplyNotSent = errors.New("delivery was not attempted")
)

type ReplyRecipient struct {
	ChatID, Name, Kind, LiveJID string
	ThreadKey                   int64
	LinkConfirmed               bool
}

func (c Chat) ReplyRecipient() ReplyRecipient {
	return ReplyRecipient{ChatID: c.ID, Name: c.Name, Kind: c.Kind, LiveJID: c.LiveJID, ThreadKey: c.FBThreadKey, LinkConfirmed: c.LinkConfirmed}
}

func (r ReplyRecipient) Linked() bool {
	if r.Kind == "group" {
		return r.LiveJID != ""
	}
	return r.Kind == "individual" && (r.LiveJID != "" || r.ThreadKey > 0)
}

func (r ReplyRecipient) key() string {
	return fmt.Sprintf("%q:%q:%q:%q:%d:%t", r.ChatID, r.Name, r.Kind, r.LiveJID, r.ThreadKey, r.LinkConfirmed)
}

// LiveDestination is the exact live address a send or confirmed link uses.
// The display name alone is not proof of identity, so approval screens also
// show this value.
func (r ReplyRecipient) LiveDestination() string {
	return liveDestination(r.LiveJID, r.ThreadKey)
}

// LiveDestination is the exact live address stored on this chat.
func (c Chat) LiveDestination() string {
	return liveDestination(c.LiveJID, c.FBThreadKey)
}

func liveDestination(jid string, key int64) string {
	var parts []string
	if key > 0 {
		parts = append(parts, fmt.Sprintf("Facebook id %d", key))
	}
	if jid != "" {
		parts = append(parts, fmt.Sprintf("live address %q", jid))
	}
	return strings.Join(parts, ", ")
}

// Preview quotes the conversation and message so that control characters in
// archived names or drafted text cannot rewrite the confirmation screen.
func (r ReplyRecipient) Preview(d ReplyDraft) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Draft %d, revision %d\nRecipient: %q\nConversation: %q (%q)\n", d.ID, d.Revision, r.Name, r.ChatID, r.Kind)
	if destination := r.LiveDestination(); destination != "" {
		fmt.Fprintf(&b, "Live destination: %s\n", destination)
	}
	fmt.Fprintf(&b, "Text to send:\n%q", d.Text)
	return b.String()
}

type ReplyDraft struct {
	ID, Revision, UpdatedMS int64
	ChatID, Text, State     string
	SentMessageID           string
	approvedFor             string

	// Action is what the draft does once approved: a message (text, a
	// quoted reply and/or files), a reaction, an edit or an unsend of one of
	// our own messages. See write_drafts.go.
	Action string
	// ReplyTo is the message a new message quotes.
	ReplyTo string
	// Target is the message a reaction, edit or unsend applies to.
	Target string
	// Emoji is the reaction. Empty removes our reaction.
	Emoji string
	// Files are local files sent with a message, checked when saved and
	// again before sending.
	Files []DraftFile
	// RevisedMS is when this revision was saved. A draft expires DraftTTL
	// after it.
	RevisedMS int64
	// PartIDs are the Messenger message ids chosen for this attempt when it
	// was claimed, one per message sent (text first, then each file).
	PartIDs []string
}

func (d ReplyDraft) ApprovedFor(r ReplyRecipient) bool {
	return d.State == DraftApproved && d.approvedFor == r.key()
}

const replyDraftColumns = "id, revision, chat_id, text, state, approved_for, updated_ms, sent_message_id, action, body, reply_to, target_id, emoji, files, revised_ms, part_ids"

func scanReplyDraft(row scanner) (ReplyDraft, error) {
	var d ReplyDraft
	var body, files, parts string
	err := row.Scan(&d.ID, &d.Revision, &d.ChatID, &d.Text, &d.State, &d.approvedFor, &d.UpdatedMS, &d.SentMessageID,
		&d.Action, &body, &d.ReplyTo, &d.Target, &d.Emoji, &files, &d.RevisedMS, &parts)
	if err != nil {
		return d, err
	}
	if d.Text == "" {
		d.Text = body
	}
	if d.Action == "" {
		d.Action = ActionMessage
	}
	if d.RevisedMS == 0 {
		d.RevisedMS = d.UpdatedMS
	}
	if files != "" {
		if err := json.Unmarshal([]byte(files), &d.Files); err != nil {
			return d, fmt.Errorf("draft %d: stored files are unreadable: %w", d.ID, err)
		}
	}
	if parts != "" {
		d.PartIDs = strings.Split(parts, ",")
	}
	return d, nil
}

// SaveReplyDraft saves a plain text message draft. See SaveDraft for replies,
// files, reactions, edits and unsends.
func (s *Store) SaveReplyDraft(ctx context.Context, id, revision int64, chatID, text string) (ReplyDraft, error) {
	return s.SaveDraft(ctx, DraftInput{ID: id, Revision: revision, ChatID: chatID, Action: ActionMessage, Text: text})
}

func (s *Store) ReplyDraft(ctx context.Context, id int64) (ReplyDraft, error) {
	d, err := scanReplyDraft(s.db.QueryRowContext(ctx, `SELECT `+replyDraftColumns+` FROM reply_drafts WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return ReplyDraft{}, fmt.Errorf("draft %d: %w", id, ErrNotFound)
	}
	return d, err
}

func (s *Store) ListReplyDrafts(ctx context.Context, limit int) ([]ReplyDraft, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+replyDraftColumns+` FROM reply_drafts
		WHERE state != 'sent' ORDER BY updated_ms DESC, id DESC LIMIT ?`, clampLimit(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var drafts []ReplyDraft
	for rows.Next() {
		draft, err := scanReplyDraft(rows)
		if err != nil {
			return nil, err
		}
		drafts = append(drafts, draft)
	}
	return drafts, rows.Err()
}

// ApproveReplyDraft is called by the terminal or by the client elicitation
// handler after showing the human the exact revision and recipient.
func (s *Store) ApproveReplyDraft(ctx context.Context, d ReplyDraft, recipient ReplyRecipient) (ReplyDraft, error) {
	return s.changeReplyDraft(ctx, `
		UPDATE reply_drafts SET state = 'approved', approved_for = ?, updated_ms = ?
		WHERE id = ? AND revision = ? AND chat_id = ? AND state IN ('draft', 'approved')`,
		recipient.key(), time.Now().UnixMilli(), d.ID, d.Revision, recipient.ChatID)
}

// ClaimReplyDraft consumes approval before network I/O. A crash can leave a
// claim in sending, which is deliberately not eligible for automatic retry.
func (s *Store) ClaimReplyDraft(ctx context.Context, d ReplyDraft, recipient ReplyRecipient) (ReplyDraft, error) {
	return s.changeReplyDraft(ctx, `
		UPDATE reply_drafts SET state = 'sending', updated_ms = ?, part_ids = ?
		WHERE id = ? AND revision = ? AND state = 'approved' AND approved_for = ?`,
		time.Now().UnixMilli(), strings.Join(d.PartIDs, ","), d.ID, d.Revision, recipient.key())
}

func (s *Store) FinishReplyDraft(ctx context.Context, d ReplyDraft, state, messageID string) (ReplyDraft, error) {
	if state != DraftSent && state != DraftUncertain && state != DraftApproved {
		return ReplyDraft{}, fmt.Errorf("invalid delivery state %q", state)
	}
	return s.changeReplyDraft(ctx, `
		UPDATE reply_drafts SET state = ?, sent_message_id = ?, updated_ms = ?
		WHERE id = ? AND revision = ? AND state = 'sending'`,
		state, messageID, time.Now().UnixMilli(), d.ID, d.Revision)
}

// ErrSendLimit means the hourly send budget is used up. The draft keeps its
// approval and can be sent later.
var ErrSendLimit = errors.New("send limit reached")

// ClaimReplyDraftWithinLimit claims the draft like ClaimReplyDraft, but only
// while fewer than limit drafts were claimed or sent since sinceMS. Count and
// claim are one statement, so concurrent sends, from this process or another
// one on the same archive, cannot overshoot the budget.
func (s *Store) ClaimReplyDraftWithinLimit(ctx context.Context, d ReplyDraft, recipient ReplyRecipient, sinceMS int64, limit int) (ReplyDraft, error) {
	return s.claimWithinLimit(ctx, d, recipient, sinceMS, limit, false)
}

// ClaimReplyDraftByPolicy allows one attempt without persisting user consent.
// The same compare-and-set and budget check apply across server processes.
func (s *Store) ClaimReplyDraftByPolicy(ctx context.Context, d ReplyDraft, recipient ReplyRecipient, sinceMS int64, limit int) (ReplyDraft, error) {
	return s.claimWithinLimit(ctx, d, recipient, sinceMS, limit, true)
}

func (s *Store) claimWithinLimit(ctx context.Context, d ReplyDraft, recipient ReplyRecipient, sinceMS int64, limit int, byPolicy bool) (ReplyDraft, error) {
	parts := max(1, len(d.PartIDs))
	claimed, err := s.changeReplyDraft(ctx, `
		UPDATE reply_drafts SET state = 'sending', updated_ms = ?, part_ids = ?,
			approved_for = CASE WHEN approved_for = ? THEN approved_for ELSE '' END
		WHERE id = ? AND revision = ? AND chat_id = ?
			AND ((state = 'approved' AND approved_for = ?) OR (? AND state IN ('draft', 'approved')))
			AND (SELECT COALESCE(SUM(`+partsSQL+`), 0) FROM reply_drafts
				WHERE state IN ('sending', 'sent', 'uncertain') AND updated_ms >= ?) + ? <= ?`,
		time.Now().UnixMilli(), strings.Join(d.PartIDs, ","), recipient.key(), d.ID, d.Revision, recipient.ChatID, recipient.key(), byPolicy, sinceMS, parts, limit)
	if !errors.Is(err, ErrDraftChanged) {
		return claimed, err
	}
	if n, cerr := s.CountSendAttemptsSince(ctx, sinceMS); cerr == nil && n+parts > limit {
		return ReplyDraft{}, fmt.Errorf("%w: %d Messenger messages in the last hour, this draft is %d more (limit %d)", ErrSendLimit, n, parts, limit)
	}
	return ReplyDraft{}, err
}

// CountSendAttemptsSince counts the Messenger messages of drafts that reached
// Messenger, or may have, since sinceMS: sent, uncertain and in-flight claims. The send rate limit
// reads it, so the count survives a server restart.
func (s *Store) CountSendAttemptsSince(ctx context.Context, sinceMS int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(`+partsSQL+`), 0) FROM reply_drafts
		WHERE state IN ('sending', 'sent', 'uncertain') AND updated_ms >= ?`, sinceMS).Scan(&n)
	return n, err
}

// partsSQL is how many Messenger messages a draft attempt sent or may have
// sent: one per stored part id, at least one. The hourly limit counts these,
// so a message with ten photos uses eleven.
const partsSQL = `CASE WHEN part_ids = '' THEN 1 ELSE length(part_ids) - length(replace(part_ids, ',', '')) + 1 END`

func (s *Store) changeReplyDraft(ctx context.Context, query string, args ...any) (ReplyDraft, error) {
	d, err := scanReplyDraft(s.db.QueryRowContext(ctx, query+" RETURNING "+replyDraftColumns, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return ReplyDraft{}, ErrDraftChanged
	}
	return d, err
}
