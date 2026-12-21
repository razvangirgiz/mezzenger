package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Draft actions. Every write to Messenger starts as a draft of one of these
// and is sent only after the user approves that exact revision.
const (
	ActionMessage  = "message"
	ActionReaction = "reaction"
	ActionEdit     = "edit"
	ActionUnsend   = "unsend"
)

// DraftTTL is how long a saved revision can be approved and sent. An older
// draft must be saved again, which makes a new revision and asks again.
const DraftTTL = 24 * time.Hour

// Limits for files attached to one message draft.
const (
	MaxDraftFiles     = 10
	MaxDraftFileBytes = 25 << 20
	maxDraftText      = 4000
	maxEmojiRunes     = 16
)

var (
	// ErrDraftExpired means the revision is older than DraftTTL.
	ErrDraftExpired = errors.New("draft expired: it was saved more than 24 hours ago; save it again to get a fresh revision, then approve that")
	// liveMessageID matches the ids of messages that came over the encrypted
	// Messenger socket. Only those can be quoted, reacted to, edited or
	// unsent: export ids are derived locally and inbox ids belong to chats
	// that are not end-to-end encrypted.
	liveMessageID = regexp.MustCompile(`^[0-9]{10,25}$`)
)

// LiveMessageID reports whether id is an encrypted Messenger message id.
func LiveMessageID(id string) bool { return liveMessageID.MatchString(id) }

// DraftFile is one local file attached to a message draft. SHA256 and Size
// are taken when the draft is saved; the sender reads the file again and
// refuses to send it if either changed.
type DraftFile struct {
	Path   string `json:"path"`
	Name   string `json:"name"`
	Mime   string `json:"mime"`
	Kind   string `json:"kind"` // image | video | audio | file
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
}

// DraftInput is a new draft (ID and Revision zero) or a new revision of one.
type DraftInput struct {
	ID, Revision int64
	ChatID       string
	Action       string
	Text         string
	ReplyTo      string
	Target       string
	Emoji        string
	Files        []DraftFile
}

// Expired reports whether the revision is older than DraftTTL at now.
func (d ReplyDraft) Expired(now time.Time) bool {
	return d.RevisedMS > 0 && now.Sub(time.UnixMilli(d.RevisedMS)) > DraftTTL
}

// Plain is a text-only message with no quote and no files: the only kind an
// older mezzenger binary can send. Every other draft keeps its text out of
// the legacy text column, so an older binary that shares the archive refuses
// to send it (it sends nothing for empty text) instead of sending part of it.
func (d ReplyDraft) Plain() bool {
	return (d.Action == "" || d.Action == ActionMessage) && d.ReplyTo == "" && len(d.Files) == 0
}

// initWriteSchema adds the draft columns used by replies, files, reactions,
// edits and unsends. It is additive, like the workflow tables: older
// binaries keep working on the same archive.
func initWriteSchema(db *sql.DB) error {
	columns := []struct{ name, decl string }{
		{"action", `TEXT NOT NULL DEFAULT 'message'`},
		{"body", `TEXT NOT NULL DEFAULT ''`},
		{"reply_to", `TEXT NOT NULL DEFAULT ''`},
		{"target_id", `TEXT NOT NULL DEFAULT ''`},
		{"emoji", `TEXT NOT NULL DEFAULT ''`},
		{"files", `TEXT NOT NULL DEFAULT ''`},
		{"revised_ms", `INTEGER NOT NULL DEFAULT 0`},
		{"part_ids", `TEXT NOT NULL DEFAULT ''`},
	}
	for _, c := range columns {
		has, err := hasColumn(db, "reply_drafts", c.name)
		if err != nil {
			return fmt.Errorf("write drafts: %w", err)
		}
		if has {
			continue
		}
		// Another process may add it between the check and the ALTER.
		if _, err = db.Exec(`ALTER TABLE reply_drafts ADD COLUMN ` + c.name + ` ` + c.decl); err != nil &&
			!strings.Contains(err.Error(), "duplicate column") {
			return fmt.Errorf("write drafts: add reply_drafts.%s: %w", c.name, err)
		}
	}
	_, err := db.Exec(`CREATE INDEX IF NOT EXISTS reply_drafts_attempts ON reply_drafts(state, updated_ms)`)
	return err
}

// SaveDraft validates and stores a draft. Editing needs the current revision,
// keeps the chat and the action, and clears any approval.
func (s *Store) SaveDraft(ctx context.Context, in DraftInput) (ReplyDraft, error) {
	in.ChatID = strings.TrimSpace(in.ChatID)
	in.Text = strings.TrimSpace(in.Text)
	in.ReplyTo = strings.TrimSpace(in.ReplyTo)
	in.Target = strings.TrimSpace(in.Target)
	in.Emoji = strings.TrimSpace(in.Emoji)
	if in.Action == "" {
		in.Action = ActionMessage
	}
	if in.ChatID == "" {
		return ReplyDraft{}, errors.New("a chat_id is required")
	}
	if err := s.validateDraft(ctx, &in); err != nil {
		return ReplyDraft{}, err
	}
	files := ""
	if len(in.Files) > 0 {
		raw, err := json.Marshal(in.Files)
		if err != nil {
			return ReplyDraft{}, err
		}
		files = string(raw)
	}
	probe := ReplyDraft{Action: in.Action, ReplyTo: in.ReplyTo, Files: in.Files}
	legacyText, body := in.Text, ""
	if !probe.Plain() {
		legacyText, body = "", in.Text
	}
	now := time.Now().UnixMilli()
	if in.ID == 0 && in.Revision == 0 {
		d, err := scanReplyDraft(s.db.QueryRowContext(ctx, `
			INSERT INTO reply_drafts (chat_id, text, updated_ms, action, body, reply_to, target_id, emoji, files, revised_ms)
			SELECT id, ?, ?, ?, ?, ?, ?, ?, ?, ? FROM chats WHERE id = ?
			RETURNING `+replyDraftColumns,
			legacyText, now, in.Action, body, in.ReplyTo, in.Target, in.Emoji, files, now, in.ChatID))
		if errors.Is(err, sql.ErrNoRows) {
			return ReplyDraft{}, fmt.Errorf("chat %q: %w", in.ChatID, ErrNotFound)
		}
		return d, err
	}
	if in.ID <= 0 || in.Revision <= 0 {
		return ReplyDraft{}, errors.New("provide both draft_id and revision to edit a draft")
	}
	return s.changeReplyDraft(ctx, `
		UPDATE reply_drafts SET text = ?, body = ?, reply_to = ?, target_id = ?, emoji = ?, files = ?,
			updated_ms = ?, revised_ms = ?, revision = revision + 1, state = 'draft', approved_for = '', part_ids = ''
		WHERE id = ? AND revision = ? AND chat_id = ? AND action = ?
			AND state IN ('draft', 'approved')
			AND EXISTS (SELECT 1 FROM chats WHERE id = reply_drafts.chat_id)`,
		legacyText, body, in.ReplyTo, in.Target, in.Emoji, files, now, now, in.ID, in.Revision, in.ChatID, in.Action)
}

func (s *Store) validateDraft(ctx context.Context, in *DraftInput) error {
	if !utf8.ValidString(in.Text) || utf8.RuneCountInString(in.Text) > maxDraftText {
		return fmt.Errorf("text must be valid and at most %d characters", maxDraftText)
	}
	switch in.Action {
	case ActionMessage:
		if in.Target != "" || in.Emoji != "" {
			return errors.New("a message draft takes text, reply_to_message_id and files only")
		}
		if in.Text == "" && len(in.Files) == 0 {
			return errors.New("a chat_id and 1–4000 characters of valid text, or at least one file, are required")
		}
		if len(in.Files) > MaxDraftFiles {
			return fmt.Errorf("at most %d files per message", MaxDraftFiles)
		}
		for _, f := range in.Files {
			if f.Path == "" || f.SHA256 == "" || f.Size <= 0 || f.Size > MaxDraftFileBytes {
				return fmt.Errorf("file %q was not checked; attach it again", f.Name)
			}
		}
		if in.ReplyTo != "" {
			if _, err := s.targetMessage(ctx, in.ChatID, in.ReplyTo, false); err != nil {
				return fmt.Errorf("reply_to_message_id: %w", err)
			}
		}
	case ActionReaction:
		if in.Text != "" || in.ReplyTo != "" || len(in.Files) > 0 {
			return errors.New("a reaction takes an emoji only")
		}
		if err := validEmoji(in.Emoji); err != nil {
			return err
		}
		if _, err := s.targetMessage(ctx, in.ChatID, in.Target, false); err != nil {
			return err
		}
	case ActionEdit:
		if in.Text == "" || in.ReplyTo != "" || len(in.Files) > 0 || in.Emoji != "" {
			return errors.New("an edit takes the new text only")
		}
		if _, err := s.targetMessage(ctx, in.ChatID, in.Target, true); err != nil {
			return err
		}
	case ActionUnsend:
		if in.Text != "" || in.ReplyTo != "" || len(in.Files) > 0 || in.Emoji != "" {
			return errors.New("an unsend takes the message id only")
		}
		if _, err := s.targetMessage(ctx, in.ChatID, in.Target, true); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown draft action %q", in.Action)
	}
	return nil
}

// targetMessage returns a message that a reply, reaction, edit or unsend can
// point at: it is in the chat, came over the encrypted socket, is not a
// system event or already unsent, and for own=true was sent by us.
func (s *Store) targetMessage(ctx context.Context, chatID, id string, own bool) (*Message, error) {
	if id == "" {
		return nil, errors.New("message_id is required")
	}
	m, err := s.Message(ctx, chatID, id)
	if err != nil {
		return nil, err
	}
	if !LiveMessageID(m.ID) {
		return nil, fmt.Errorf("message %q did not come over encrypted Messenger (it is from the export or a chat that is not end-to-end encrypted), so it cannot be quoted, reacted to, edited or unsent", id)
	}
	switch m.Kind {
	case "system":
		return nil, fmt.Errorf("message %q is a group event, not a message", id)
	case "unsent":
		return nil, fmt.Errorf("message %q was unsent", id)
	}
	if own && !m.FromMe {
		return nil, fmt.Errorf("message %q was not sent by you; only your own messages can be edited or unsent", id)
	}
	return m, nil
}

// TargetMessage is targetMessage for callers that build a preview.
func (s *Store) TargetMessage(ctx context.Context, chatID, id string) (*Message, error) {
	return s.targetMessage(ctx, chatID, id, false)
}

// validEmoji accepts an empty string (remove the reaction) or one short run
// of emoji. Letters and digits are refused so text cannot go out as a
// reaction.
func validEmoji(e string) error {
	if e == "" {
		return nil
	}
	if !utf8.ValidString(e) || utf8.RuneCountInString(e) > maxEmojiRunes {
		return errors.New("emoji must be one emoji, for example ❤️ or 👍")
	}
	for _, r := range e {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsSpace(r) || unicode.IsControl(r) {
			return errors.New("emoji must be one emoji, for example ❤️ or 👍; letters, digits and spaces are not allowed")
		}
	}
	return nil
}

// FinishDraft records the outcome of a claimed attempt and the Messenger ids
// of the messages that went out. sent_message_id keeps the first one.
func (s *Store) FinishDraft(ctx context.Context, d ReplyDraft, state string, ids []string) (ReplyDraft, error) {
	if state != DraftSent && state != DraftUncertain && state != DraftApproved {
		return ReplyDraft{}, fmt.Errorf("invalid delivery state %q", state)
	}
	first := ""
	if len(ids) > 0 {
		first = ids[0]
	}
	parts := strings.Join(ids, ",")
	switch {
	case state == DraftApproved:
		parts = "" // Nothing went out; the next attempt picks new ids.
		if d.approvedFor == "" {
			state = DraftPending // An unattended policy grant was only for this attempt.
		}
	case state == DraftUncertain && len(d.PartIDs) > len(ids):
		// Any claimed part may have gone out: keep counting all of them
		// against the hourly limit.
		parts = strings.Join(d.PartIDs, ",")
	}
	return s.changeReplyDraft(ctx, `
		UPDATE reply_drafts SET state = ?, sent_message_id = ?, part_ids = ?, updated_ms = ?
		WHERE id = ? AND revision = ? AND state = 'sending'`,
		state, first, parts, time.Now().UnixMilli(), d.ID, d.Revision)
}
