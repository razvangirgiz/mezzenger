package store

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Audience says who will see a write in a chat.
type Audience struct {
	Group bool
	// People is how many others will see it: the stored roster without us,
	// or for a group without a roster the distinct senders seen (a lower
	// bound, see Exact). One for a one-to-one chat.
	People int
	Exact  bool
}

// ChatAudience counts who besides us is in the chat.
func (s *Store) ChatAudience(ctx context.Context, c Chat) (Audience, error) {
	if c.Kind != "group" {
		return Audience{People: 1, Exact: true}, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM group_members
		WHERE chat_id = ?1 AND contact_id NOT IN (
			SELECT DISTINCT sender_id FROM messages WHERE chat_id = ?1 AND from_me = 1)`, c.ID).Scan(&n)
	if err != nil {
		return Audience{}, err
	}
	if n > 0 {
		return Audience{Group: true, People: n, Exact: true}, nil
	}
	err = s.db.QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT sender_id) FROM messages
		WHERE chat_id = ? AND from_me = 0 AND sender_id != '' AND kind != 'system'`, c.ID).Scan(&n)
	return Audience{Group: true, People: n}, err
}

func (a Audience) String() string {
	if !a.Group {
		return "one-to-one chat: only this person will see it"
	}
	switch {
	case a.Exact && a.People == 1:
		return "GROUP chat: 1 other person will see it"
	case a.Exact:
		return fmt.Sprintf("GROUP chat: %d other people will see it", a.People)
	case a.People > 0:
		return fmt.Sprintf("GROUP chat: everyone in the group will see it (member list unknown; at least %d people have written there)", a.People)
	}
	return "GROUP chat: everyone in the group will see it (member list unknown)"
}

// DescribeDraft is the approval text for a draft: what it does, where, who
// will see it, the message it points at, the exact text and the files. Names
// and text are quoted so control characters cannot rewrite the screen.
func (s *Store) DescribeDraft(ctx context.Context, d ReplyDraft, c Chat, loc *time.Location) string {
	if loc == nil {
		loc = time.Local
	}
	r := c.ReplyRecipient()
	var b strings.Builder
	fmt.Fprintf(&b, "Draft %d, revision %d: %s\n", d.ID, d.Revision, draftSummary(d))
	fmt.Fprintf(&b, "Recipient: %q\nConversation: %q (%q)\n", r.Name, r.ChatID, r.Kind)
	if destination := r.LiveDestination(); destination != "" {
		fmt.Fprintf(&b, "Live destination: %s\n", destination)
	}
	if a, err := s.ChatAudience(ctx, c); err == nil {
		b.WriteString("Who sees it: " + a.String() + "\n")
	}
	describe := func(label, id string) {
		m, err := s.Message(ctx, d.ChatID, id)
		if err != nil {
			fmt.Fprintf(&b, "%s: message %q (not in the archive)\n", label, id)
			return
		}
		who := "you"
		if !m.FromMe {
			who = s.contactName(ctx, m.SenderID)
		}
		text := m.Text
		if text == "" {
			text = "[" + m.Kind + "]"
		}
		if utf8.RuneCountInString(text) > 200 {
			text = string([]rune(text)[:200]) + "…"
		}
		fmt.Fprintf(&b, "%s: %q from %q at %s (message %s)\n", label, text, who,
			time.UnixMilli(m.TS).In(loc).Format("2006-01-02 15:04"), m.ID)
	}
	switch d.Action {
	case ActionReaction:
		describe("Reacting to", d.Target)
		if d.Emoji == "" {
			b.WriteString("Reaction: remove your reaction\n")
		} else {
			fmt.Fprintf(&b, "Reaction: %q\n", d.Emoji)
		}
	case ActionEdit:
		describe("Editing your message", d.Target)
		fmt.Fprintf(&b, "New text:\n%q\n", d.Text)
		b.WriteString("Note: Messenger only accepts edits for a short time after sending (about 15 minutes).\n")
	case ActionUnsend:
		describe("Unsending for everyone", d.Target)
	default:
		if d.ReplyTo != "" {
			describe("Quoting (reply to)", d.ReplyTo)
		}
		if d.Text != "" {
			fmt.Fprintf(&b, "Text to send:\n%q\n", d.Text)
		}
		if len(d.Files) > 0 {
			fmt.Fprintf(&b, "Files (%d, each sent as its own message):\n", len(d.Files))
			for i, f := range d.Files {
				dims := ""
				if f.Width > 0 && f.Height > 0 {
					dims = fmt.Sprintf(" %dx%d", f.Width, f.Height)
				}
				fmt.Fprintf(&b, " %d. %q %s %s%s sha256:%s\n", i+1, f.Name, f.Mime, humanBytes(f.Size), dims, shortHash(f.SHA256))
				if f.Path != "" {
					fmt.Fprintf(&b, "    from %q\n", f.Path)
				}
			}
		}
	}
	fmt.Fprintf(&b, "Expires: %s", time.UnixMilli(d.RevisedMS).Add(DraftTTL).In(loc).Format("2006-01-02 15:04"))
	return b.String()
}

func draftSummary(d ReplyDraft) string {
	switch d.Action {
	case ActionReaction:
		if d.Emoji == "" {
			return "remove a reaction"
		}
		return "react " + d.Emoji
	case ActionEdit:
		return "edit one of your messages"
	case ActionUnsend:
		return "unsend one of your messages for everyone"
	}
	parts := []string{}
	if d.ReplyTo != "" {
		parts = append(parts, "quoted reply")
	} else {
		parts = append(parts, "message")
	}
	if n := len(d.Files); n > 0 {
		noun := "files"
		if n == 1 {
			noun = "file"
		}
		parts = append(parts, fmt.Sprintf("with %d %s", n, noun))
	}
	return strings.Join(parts, " ")
}

func (s *Store) contactName(ctx context.Context, id string) string {
	var name string
	if err := s.db.QueryRowContext(ctx, `SELECT name FROM contacts WHERE id = ?`, s.CanonicalContactID(id)).Scan(&name); err != nil || name == "" {
		return id
	}
	return name
}

func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
