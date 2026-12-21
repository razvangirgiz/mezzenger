package live

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix/table"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

// Messenger groups that are not end-to-end encrypted (thread type
// GROUP_THREAD) never reach the encrypted socket. Their messages and thread
// state only arrive in Lightspeed tables, on the inbox page and the inbox
// socket. The group's thread key is the user part of its "<key>@g.us" JID,
// so the rows land in the same chat the group sync created.

// applyLightspeedThreads records the last activity, snippet and read
// watermark of plain group threads, creating the chat for a group that is not
// stored yet. Encrypted threads and one-to-one threads are left alone: the
// encrypted socket has their messages.
func (s *Syncer) applyLightspeedThreads(ctx context.Context, tbl *table.LSTable) {
	if s == nil || tbl == nil || s.store == nil {
		return
	}
	s.rememberThreads(tbl)
	type row struct {
		key, ts, read int64
		kind          table.ThreadType
		name, snippet string
	}
	var rows []row
	for _, th := range tbl.LSDeleteThenInsertThread {
		if th != nil {
			rows = append(rows, row{th.ThreadKey, th.LastActivityTimestampMs, th.LastReadWatermarkTimestampMs, th.ThreadType, th.ThreadName, th.Snippet})
		}
	}
	for _, th := range tbl.LSUpdateOrInsertThread {
		if th != nil {
			rows = append(rows, row{th.ThreadKey, th.LastActivityTimestampMs, th.LastReadWatermarkTimestampMs, th.ThreadType, th.ThreadName, th.Snippet})
		}
	}
	for _, r := range rows {
		if r.key == 0 || !plainGroupThread(r.kind) {
			continue
		}
		chatID, err := s.ensureInboxThread(ctx, r.key, realDisplayName(0, r.name), r.ts)
		if err == nil {
			err = s.store.NoteThreadActivity(ctx, chatID, r.ts, r.snippet, r.read)
		}
		if err != nil {
			s.logger.Warn().Err(err).Int64("thread_key", r.key).Msg("live: inbox thread activity was not stored")
		} else {
			s.status.RecordSync()
		}
	}
	// A group read on another device: its read watermark moves forward.
	marks := map[int64]int64{}
	for _, m := range tbl.LSMarkThreadRead {
		if m != nil {
			marks[m.ThreadKey] = max(marks[m.ThreadKey], m.LastReadWatermarkTimestampMs)
		}
	}
	for _, m := range tbl.LSMarkThreadReadV2 {
		if m != nil {
			marks[m.ThreadKey] = max(marks[m.ThreadKey], m.LastReadWatermarkTimestampMs)
		}
	}
	for key, readTS := range marks {
		if readTS <= 0 {
			continue
		}
		chatID, err := s.inboxGroupChat(ctx, key)
		if err == nil && chatID != "" {
			err = s.store.MarkRead(ctx, chatID, readTS)
		}
		if err != nil {
			s.logger.Warn().Err(err).Int64("thread_key", key).Msg("live: inbox read mark was not stored")
		}
	}
}

// plainGroupThread is a group whose messages come over Lightspeed, not over
// the encrypted socket.
func plainGroupThread(kind table.ThreadType) bool {
	return isGroupThread(kind) && !kind.IsWhatsApp()
}

// inboxGroupChat returns the chat of a plain group thread, or "" when the
// thread is not one: a one-to-one or encrypted thread, or an unknown key that
// no stored group uses.
func (s *Syncer) inboxGroupChat(ctx context.Context, key int64) (string, error) {
	if key == 0 {
		return "", nil
	}
	if info, known := s.lookupThread(key); known {
		if !plainGroupThread(info.kind) {
			return "", nil
		}
		return s.ensureInboxThread(ctx, key, info.name, 0)
	}
	chat, err := s.store.ChatByThreadKey(ctx, key)
	if err == nil {
		if chat.Kind != "group" || chat.Encrypted {
			return "", nil
		}
		// The media path can link the key to an encrypted group before its
		// thread row is seen. Its messages come from the encrypted socket
		// under other ids, so Lightspeed copies would be duplicates.
		encrypted, err := s.store.HasEncryptedMessages(ctx, chat.ID)
		if err != nil || encrypted {
			return "", err
		}
		return chat.ID, nil
	}
	if !isNotFound(err) {
		return "", err
	}
	byJID, err := s.store.ChatByLiveJID(ctx, fmt.Sprintf("%d@g.us", key))
	if isNotFound(err) || (err == nil && byJID.Kind != "group") {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	// The thread type is unknown in this process. A group that already holds
	// messages from the encrypted socket is encrypted: leave it alone.
	encrypted, err := s.store.HasEncryptedMessages(ctx, byJID.ID)
	if err != nil || encrypted {
		return "", err
	}
	return s.ensureInboxThread(ctx, key, "", 0)
}

// storeInboxGroupMessage stores a message of a plain group thread that has no
// file to download (or arrived while inbox downloads are off). The message id
// is the Messenger "mid.$..." id the media path uses, so the same message is
// never stored twice. It reports whether the message belonged to a group.
func (s *Syncer) storeInboxGroupMessage(ctx context.Context, msg *table.WrappedMessage, hasFiles bool) (bool, error) {
	if msg == nil || msg.LSInsertMessage == nil || msg.MessageId == "" || msg.IsUnsent {
		return false, nil
	}
	chatID, err := s.inboxGroupChat(ctx, msg.ThreadKey)
	if err != nil || chatID == "" {
		return false, err
	}
	if _, err = s.store.Message(ctx, chatID, msg.MessageId); err == nil {
		return true, nil
	} else if !isNotFound(err) {
		return true, err
	}
	ts := msg.TimestampMs
	if ts <= 0 {
		ts = time.Now().UnixMilli()
	}
	if err = s.store.TouchChat(ctx, chatID, ts); err != nil {
		return true, err
	}
	// An admin line ("Ana added Ion", a renamed group) has no author: it is
	// stored without a sender, does not count as unread and is not mined for
	// proposals.
	admin := msg.IsAdminMessage
	sender := msg.SenderId
	fromMe := !admin && s.meID != 0 && sender == s.meID
	if sender == 0 {
		sender = msg.ThreadKey
	}
	senderID := ""
	if !admin {
		senderID = contactID(sender)
	}
	if !admin && !fromMe && sender != msg.ThreadKey && s.store.ContactName(ctx, contactID(sender)) == "" {
		// A placeholder until the name sync or a roster row names them.
		if err = s.store.UpsertContact(ctx, contactID(sender), strconv.FormatInt(sender, 10)); err != nil {
			return true, err
		}
		s.StartContactSync()
	}
	// An admin line is not news for the webhook.
	save := s.saveReceived
	if admin {
		save = s.store.UpsertMessages
	}
	if err = save(ctx, []store.Message{{
		ChatID: chatID, ID: msg.MessageId, SenderID: senderID, FromMe: fromMe,
		TS: ts, Text: msg.Text, Kind: inboxMessageKind(msg, hasFiles),
	}}); err != nil {
		return true, err
	}
	s.status.RecordSync()
	if !admin {
		s.autoExtract(ctx, chatID, msg.MessageId)
	}
	return true, nil
}

func inboxMessageKind(msg *table.WrappedMessage, hasFiles bool) string {
	switch {
	case msg.IsAdminMessage:
		return "system"
	case hasFiles || len(msg.BlobAttachments) > 0 || len(msg.Attachments) > 0 || len(msg.Stickers) > 0 || msg.StickerId != 0:
		return "media"
	case len(msg.XMAAttachments) > 0:
		return "link"
	case msg.Text != "":
		return "text"
	default:
		return "other"
	}
}
