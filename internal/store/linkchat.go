package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// ChatLinkPreview is the exact pair of conversations an owner is asked to
// confirm as the same Messenger thread. Names are shown only as context; the
// numeric thread key or live JID is the destination that matters.
type ChatLinkPreview struct {
	Archive         Chat
	Live            Chat
	ArchiveMessages int
	LiveMessages    int
}

// Describe renders the confirmation text without control-character markup.
func (p ChatLinkPreview) Describe() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Archive conversation: %q (%q, %q), %d messages\n", p.Archive.Name, p.Archive.ID, p.Archive.Kind, p.ArchiveMessages)
	fmt.Fprintf(&b, "Live conversation: %q (%q, %q), %d messages\n", p.Live.Name, p.Live.ID, p.Live.Kind, p.LiveMessages)
	if destination := p.Live.LiveDestination(); destination != "" {
		fmt.Fprintf(&b, "Live destination: %s\n", destination)
	}
	if p.Archive.Kind == "individual" && p.Live.FBThreadKey > 0 {
		b.WriteString("The archive participant identity is merged into the live Facebook id.\n")
	}
	b.WriteString("The archive conversation is kept. The live conversation is merged into it and its separate id is removed.")
	return b.String()
}

// ChatLinkResult describes one confirmed merge.
type ChatLinkResult struct {
	ChatID        string
	MergedChatID  string
	Kind          string
	Name          string
	MovedMessages int
	IdentityLinks []IdentityLink
}

// ChatLinkPreview returns the pair after validating that the archive side is
// unlinked, the live side is linked, and both have the same kind.
func (s *Store) ChatLinkPreview(ctx context.Context, archiveID, liveID string) (ChatLinkPreview, error) {
	return chatLinkPreview(ctx, s.db, archiveID, liveID)
}

func chatLinkPreview(ctx context.Context, q execQuerier, archiveID, liveID string) (ChatLinkPreview, error) {
	archiveID = strings.TrimSpace(archiveID)
	liveID = strings.TrimSpace(liveID)
	if archiveID == "" || liveID == "" {
		return ChatLinkPreview{}, errors.New("both archive_chat_id and live_chat_id are required")
	}
	archive, err := chatLinkRow(ctx, q, archiveID)
	if err != nil {
		return ChatLinkPreview{}, err
	}
	live, err := chatLinkRow(ctx, q, liveID)
	if err != nil {
		return ChatLinkPreview{}, err
	}
	preview := ChatLinkPreview{Archive: archive, Live: live}
	if err = validateChatLink(preview); err != nil {
		return ChatLinkPreview{}, err
	}
	if preview.ArchiveMessages, err = chatMessageCount(ctx, q, archiveID); err != nil {
		return ChatLinkPreview{}, err
	}
	if preview.LiveMessages, err = chatMessageCount(ctx, q, liveID); err != nil {
		return ChatLinkPreview{}, err
	}
	return preview, nil
}

func chatLinkRow(ctx context.Context, q execQuerier, id string) (Chat, error) {
	var c Chat
	err := q.QueryRowContext(ctx, `
		SELECT id, fb_thread_key, live_jid, link_confirmed, kind, encrypted, name, last_activity, last_read, snippet
		FROM chats WHERE id = ?`, id).Scan(
		&c.ID, &c.FBThreadKey, &c.LiveJID, &c.LinkConfirmed, &c.Kind, &c.Encrypted,
		&c.Name, &c.LastActivity, &c.LastRead, &c.Snippet)
	if errors.Is(err, sql.ErrNoRows) {
		return c, fmt.Errorf("chat %q: %w", id, ErrNotFound)
	}
	return c, err
}

func sameLinkChatShape(a, b Chat) bool {
	return a.ID == b.ID && a.Name == b.Name && a.Kind == b.Kind &&
		a.FBThreadKey == b.FBThreadKey && a.LiveJID == b.LiveJID
}

func validateChatLink(p ChatLinkPreview) error {
	archive, live := p.Archive, p.Live
	if archive.ID == live.ID {
		return fmt.Errorf("chat %q is already one conversation", archive.ID)
	}
	if archive.Kind != live.Kind {
		return fmt.Errorf("cannot link %q (%s) to %q (%s): the conversation kinds differ", archive.ID, archive.Kind, live.ID, live.Kind)
	}
	if archive.Kind != "individual" && archive.Kind != "group" {
		return fmt.Errorf("cannot link chat kind %q", archive.Kind)
	}
	if HasLiveChatID(archive.ID) {
		return fmt.Errorf("%q is a live conversation; choose the imported/archive conversation first", archive.ID)
	}
	if archive.FBThreadKey != 0 || archive.LiveJID != "" {
		return fmt.Errorf("%q is already linked to live; refusing to replace that link", archive.ID)
	}
	if !HasLiveChatID(live.ID) {
		return fmt.Errorf("%q is not a separate live conversation; choose the fb:live chat second", live.ID)
	}
	if live.FBThreadKey == 0 && live.LiveJID == "" {
		return fmt.Errorf("%q has no live Messenger thread key or address", live.ID)
	}
	return nil
}

// LinkChat merges a separate live conversation into its owner-confirmed
// archive conversation. The archive id is kept, the live id is removed, the
// live thread key/JID moves onto the archive, and the association is marked
// confirmed. For a one-to-one chat the archive person's identity is then
// merged into the confirmed Facebook id. Approval flows should call
// LinkChatConfirmed with the exact preview they showed the owner.
func (s *Store) LinkChat(ctx context.Context, archiveID, liveID string) (ChatLinkResult, error) {
	return s.linkChat(ctx, archiveID, liveID, nil)
}

// LinkChatConfirmed is LinkChat with a race check: the pair and live
// destination in the database must still be exactly what the owner approved.
func (s *Store) LinkChatConfirmed(ctx context.Context, confirmed ChatLinkPreview) (ChatLinkResult, error) {
	return s.linkChat(ctx, confirmed.Archive.ID, confirmed.Live.ID, &confirmed)
}

func (s *Store) linkChat(ctx context.Context, archiveID, liveID string, confirmed *ChatLinkPreview) (ChatLinkResult, error) {
	defer s.dropVectorCache()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ChatLinkResult{}, err
	}
	defer tx.Rollback()
	preview, err := chatLinkPreview(ctx, tx, archiveID, liveID)
	if err != nil {
		return ChatLinkResult{}, err
	}
	if confirmed != nil && (!sameLinkChatShape(confirmed.Archive, preview.Archive) || !sameLinkChatShape(confirmed.Live, preview.Live)) {
		return ChatLinkResult{}, errors.New("the conversations changed after confirmation; call link_chat again")
	}
	if err = mergeChat(ctx, tx, preview.Live.ID, preview.Archive.ID, false); err != nil {
		return ChatLinkResult{}, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE chats SET link_confirmed = 1 WHERE id = ?`, preview.Archive.ID); err != nil {
		return ChatLinkResult{}, err
	}
	var links []IdentityLink
	if preview.Archive.Kind == "individual" {
		links, err = linkIdentities(ctx, tx)
		if err != nil {
			return ChatLinkResult{}, err
		}
	}
	linked, err := chatLinkRow(ctx, tx, preview.Archive.ID)
	if err != nil {
		return ChatLinkResult{}, err
	}
	if err = tx.Commit(); err != nil {
		return ChatLinkResult{}, err
	}
	if len(links) > 0 {
		if err = s.loadAliases(ctx); err != nil {
			return ChatLinkResult{}, err
		}
	}
	return ChatLinkResult{
		ChatID:        linked.ID,
		MergedChatID:  preview.Live.ID,
		Kind:          linked.Kind,
		Name:          linked.Name,
		MovedMessages: preview.LiveMessages,
		IdentityLinks: links,
	}, nil
}
