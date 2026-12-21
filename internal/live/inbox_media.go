package live

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix/table"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

// threadInfo is the Lightspeed thread type and title seen for a thread key.
type threadInfo struct {
	kind table.ThreadType
	name string
}

type remoteFile struct {
	ordinal int
	url     string
	mime    string
	name    string
	kind    string
	size    int64
}

// applyLightspeedMedia stores photos and files that arrived on the Messenger
// inbox socket, and every other message of a plain (not encrypted) group
// thread. Encrypted chats are left to the encrypted message path, which has
// the real file. A table with no messages does nothing.
func (s *Syncer) applyLightspeedMedia(ctx context.Context, tbl *table.LSTable) {
	if s == nil || tbl == nil || s.store == nil {
		return
	}
	s.rememberThreads(tbl)
	downloads := s.mediaDir != "" && s.fetcher != nil
	seen := map[string]bool{}
	upserts, inserts := tbl.WrapMessages()
	for _, batch := range upserts {
		if batch == nil {
			continue
		}
		for _, msg := range batch.Messages {
			s.storeWrappedMessage(ctx, msg, seen, downloads)
		}
	}
	for _, msg := range inserts {
		s.storeWrappedMessage(ctx, msg, seen, downloads)
	}
	if downloads {
		s.storeOrphanMedia(ctx, tbl, seen)
	}
}

func (s *Syncer) storeWrappedMessage(ctx context.Context, msg *table.WrappedMessage, seen map[string]bool, downloads bool) {
	if msg == nil || msg.LSInsertMessage == nil {
		return
	}
	// Mark the files seen before the unsent check so a retraction is not saved
	// again from the orphan pass.
	files := wrappedFiles(msg, seen)
	if downloads && len(files) > 0 && !msg.IsUnsent && !msg.IsAdminMessage {
		if err := s.storeLightspeedMessage(ctx, msg.ThreadKey, msg.MessageId, msg.SenderId, msg.TimestampMs, msg.Text, files); err != nil {
			s.logger.Warn().Err(err).Str("message_id", msg.MessageId).Msg("live: inbox media was not stored")
		}
		return
	}
	if _, err := s.storeInboxGroupMessage(ctx, msg, len(files) > 0); err != nil {
		s.logger.Warn().Err(err).Str("message_id", msg.MessageId).Int64("thread_key", msg.ThreadKey).Msg("live: inbox group message was not stored")
	}
}

func (s *Syncer) storeOrphanMedia(ctx context.Context, tbl *table.LSTable, seen map[string]bool) {
	filesByMessage := map[string][]remoteFile{}
	threadOf := map[string]int64{}
	tsOf := map[string]int64{}
	add := func(messageID string, threadKey, ts int64, file remoteFile, ok bool) {
		if messageID == "" || !ok {
			return
		}
		filesByMessage[messageID] = append(filesByMessage[messageID], file)
		if threadKey != 0 {
			threadOf[messageID] = threadKey
		}
		if ts > tsOf[messageID] {
			tsOf[messageID] = ts
		}
	}
	for _, blob := range tbl.LSInsertBlobAttachment {
		if blob == nil {
			continue
		}
		key := fileKey(blob.MessageId, blob.AttachmentFbid, blob.AttachmentIndex)
		if seen[key] {
			continue
		}
		seen[key] = true
		file, ok := blobFile(blob)
		add(blob.MessageId, blob.ThreadKey, blob.TimestampMs, file, ok)
	}
	for _, att := range tbl.LSInsertAttachment {
		if att == nil {
			continue
		}
		key := fileKey(att.MessageId, att.AttachmentFbid, att.AttachmentIndex)
		if seen[key] {
			continue
		}
		seen[key] = true
		file, ok := legacyFile(att)
		add(att.MessageId, att.ThreadKey, att.TimestampMs, file, ok)
	}
	for messageID, files := range filesByMessage {
		if err := s.storeLightspeedMessage(ctx, threadOf[messageID], messageID, 0, tsOf[messageID], "", files); err != nil {
			s.logger.Warn().Err(err).Str("message_id", messageID).Msg("live: inbox media was not stored")
		}
	}
}

func (s *Syncer) storeLightspeedMessage(ctx context.Context, threadKey int64, messageID string, senderID, ts int64, text string, files []remoteFile) error {
	if messageID == "" || threadKey == 0 || len(files) == 0 {
		return nil
	}
	if s.threadIsEncrypted(threadKey) {
		return nil
	}
	chatID, err := s.chatForThread(ctx, threadKey, senderID, ts)
	if err != nil {
		return err
	}
	if ts <= 0 {
		ts = time.Now().UnixMilli()
	}
	if _, err = s.store.Message(ctx, chatID, messageID); isNotFound(err) {
		sender := senderID
		if sender == 0 {
			sender = threadKey
		}
		// A file without its message row has no known sender: stored, but
		// not announced as if the other side had sent it.
		save := s.saveReceived
		if senderID == 0 {
			save = s.store.UpsertMessages
		}
		if err = save(ctx, []store.Message{{
			ChatID:   chatID,
			ID:       messageID,
			SenderID: contactID(sender),
			FromMe:   s.meID != 0 && senderID == s.meID,
			TS:       ts,
			Text:     text,
			Kind:     "media",
		}}); err != nil {
			return err
		}
		s.status.RecordSync()
		s.autoExtract(ctx, chatID, messageID)
	} else if err != nil {
		return err
	}
	return s.queueRemote(chatID, messageID, files)
}

func (s *Syncer) chatForThread(ctx context.Context, threadKey, senderID, ts int64) (string, error) {
	chat, err := s.store.ChatByThreadKey(ctx, threadKey)
	if err == nil {
		if ts > 0 {
			if err = s.store.TouchChat(ctx, chat.ID, ts); err != nil {
				return "", err
			}
		}
		return chat.ID, nil
	}
	if !isNotFound(err) {
		return "", err
	}
	info, known := s.lookupThread(threadKey)
	if known && !info.kind.IsOneToOne() {
		return s.ensureInboxThread(ctx, threadKey, info.name, ts)
	}
	name := ""
	if known {
		name = info.name
	}
	if senderID != 0 && senderID != s.meID && senderID != threadKey && !known {
		return s.ensureInboxThread(ctx, threadKey, "", ts)
	}
	if !known {
		// Our own photo in a plain group whose thread row has not been seen:
		// the group's "<key>@g.us" chat, not a one-to-one chat with the key.
		if chatID, err := s.inboxGroupChat(ctx, threadKey); err != nil || chatID != "" {
			if err == nil && ts > 0 {
				err = s.store.TouchChat(ctx, chatID, ts)
			}
			return chatID, err
		}
	}
	chatID, _, err := s.resolveChat(threadKey, name, ts)
	return chatID, err
}

func (s *Syncer) ensureInboxThread(ctx context.Context, threadKey int64, name string, ts int64) (string, error) {
	if name == "" {
		name = fmt.Sprintf("Group %d", threadKey)
	}
	// The roster may have arrived first and stored the group by its JID.
	if byJID, err := s.store.ChatByLiveJID(ctx, fmt.Sprintf("%d@g.us", threadKey)); err == nil && byJID.Kind == "group" {
		if byJID.FBThreadKey == 0 {
			if err = s.store.SetThreadKey(ctx, byJID.ID, threadKey); err != nil {
				if linked, lookupErr := s.store.ChatByThreadKey(ctx, threadKey); lookupErr == nil {
					return linked.ID, nil
				}
				return "", err
			}
		}
		if ts > 0 {
			if err = s.store.TouchChat(ctx, byJID.ID, ts); err != nil {
				return "", err
			}
		}
		return byJID.ID, nil
	} else if err != nil && !isNotFound(err) {
		return "", err
	}
	id := fmt.Sprintf("fb:live:thread:%d", threadKey)
	if err := s.store.UpsertChat(ctx, store.Chat{
		ID: id, FBThreadKey: threadKey, Kind: "group", Name: name, LastActivity: ts,
	}); err != nil {
		var conflict *store.LinkConflictError
		if errors.As(err, &conflict) && conflict.OwnerID != "" {
			return conflict.OwnerID, nil
		}
		return "", err
	}
	return id, nil
}

func (s *Syncer) fetchRemote(ctx context.Context, files []remoteFile) ([]*Media, error) {
	if s.fetcher == nil {
		return nil, fmt.Errorf("inbox media downloader is not configured")
	}
	var out []*Media
	var errs []error
	for _, file := range files {
		if file.size > maxMediaBytes {
			errs = append(errs, fmt.Errorf("part %d is larger than %d bytes", file.ordinal, maxMediaBytes))
			continue
		}
		if file.url == "" {
			errs = append(errs, fmt.Errorf("part %d has no url", file.ordinal))
			continue
		}
		data, err := s.fetcher.Fetch(ctx, file.url, maxMediaBytes)
		if err != nil {
			errs = append(errs, fmt.Errorf("part %d: %w", file.ordinal, err))
			continue
		}
		if len(data) == 0 {
			errs = append(errs, fmt.Errorf("part %d is empty", file.ordinal))
			continue
		}
		if int64(len(data)) > maxMediaBytes {
			errs = append(errs, fmt.Errorf("part %d is larger than %d bytes", file.ordinal, maxMediaBytes))
			continue
		}
		out = append(out, &Media{
			Data: data, Mime: file.mime, Kind: file.kind, Name: file.name, Ordinal: file.ordinal,
		})
	}
	if len(out) == 0 {
		if len(errs) == 0 {
			return nil, errors.New("message has no downloadable media")
		}
		return nil, joinParts(errs...)
	}
	if len(errs) > 0 {
		return out, joinParts(errs...)
	}
	return out, nil
}

func (s *Syncer) rememberThreads(tbl *table.LSTable) {
	s.threadMu.Lock()
	defer s.threadMu.Unlock()
	if s.threads == nil {
		s.threads = map[int64]threadInfo{}
	}
	put := func(key int64, kind table.ThreadType, name string) {
		if key == 0 {
			return
		}
		info := s.threads[key]
		if kind != 0 {
			info.kind = kind
		}
		if name != "" {
			info.name = name
		}
		if info.kind != 0 || info.name != "" {
			s.threads[key] = info
		}
	}
	for _, row := range tbl.LSVerifyThreadExists {
		if row != nil {
			put(row.ThreadKey, row.ThreadType, "")
		}
	}
	for _, row := range tbl.LSDeleteThenInsertThread {
		if row != nil {
			put(row.ThreadKey, row.ThreadType, row.ThreadName)
		}
	}
	for _, row := range tbl.LSUpdateOrInsertThread {
		if row != nil {
			put(row.ThreadKey, row.ThreadType, row.ThreadName)
		}
	}
}

func (s *Syncer) lookupThread(key int64) (threadInfo, bool) {
	s.threadMu.Lock()
	defer s.threadMu.Unlock()
	info, ok := s.threads[key]
	if !ok || info.kind == 0 {
		return threadInfo{}, false
	}
	return info, true
}

func (s *Syncer) threadIsEncrypted(key int64) bool {
	info, ok := s.lookupThread(key)
	return ok && info.kind.IsWhatsApp()
}

func wrappedFiles(msg *table.WrappedMessage, seen map[string]bool) []remoteFile {
	var files []remoteFile
	for _, blob := range msg.BlobAttachments {
		if blob == nil {
			continue
		}
		key := fileKey(blob.MessageId, blob.AttachmentFbid, blob.AttachmentIndex)
		if seen[key] {
			continue
		}
		seen[key] = true
		if file, ok := blobFile(blob); ok {
			files = append(files, file)
		}
	}
	for _, att := range msg.Attachments {
		if att == nil {
			continue
		}
		key := fileKey(att.MessageId, att.AttachmentFbid, att.AttachmentIndex)
		if seen[key] {
			continue
		}
		seen[key] = true
		if file, ok := legacyFile(att); ok {
			files = append(files, file)
		}
	}
	return files
}

func blobFile(blob *table.LSInsertBlobAttachment) (remoteFile, bool) {
	kind, ok := attachmentKind(blob.AttachmentType)
	if !ok || blob.HasXma {
		return remoteFile{}, false
	}
	rawURL, mime := mediaURL(blob.PlayableUrl, blob.PlayableUrlMimeType, blob.PreviewUrl, blob.PreviewUrlMimeType, blob.AttachmentMimeType)
	if rawURL == "" && blob.PreviewUrlLarge != "" {
		rawURL = blob.PreviewUrlLarge
		mime = blob.AttachmentMimeType
	}
	if rawURL == "" {
		return remoteFile{}, false
	}
	return remoteFile{
		ordinal: int(blob.AttachmentIndex), url: rawURL, mime: mime,
		name: blob.Filename, kind: kind, size: blob.Filesize,
	}, true
}

func legacyFile(att *table.LSInsertAttachment) (remoteFile, bool) {
	kind, ok := attachmentKind(att.AttachmentType)
	if !ok || att.HasXma {
		return remoteFile{}, false
	}
	rawURL, mime := mediaURL(att.PlayableUrl, att.PlayableUrlMimeType, att.PreviewUrl, att.PreviewUrlMimeType, att.AttachmentMimeType)
	if rawURL == "" {
		return remoteFile{}, false
	}
	return remoteFile{
		ordinal: int(att.AttachmentIndex), url: rawURL, mime: mime,
		name: att.Filename, kind: kind, size: att.Filesize,
	}, true
}

func mediaURL(playable, playableMime, preview, previewMime, fallbackMime string) (string, string) {
	if playable != "" {
		if playableMime == "" {
			playableMime = fallbackMime
		}
		return playable, playableMime
	}
	if preview != "" {
		if previewMime == "" {
			previewMime = fallbackMime
		}
		return preview, previewMime
	}
	return "", ""
}

func attachmentKind(kind table.AttachmentType) (string, bool) {
	switch kind {
	case table.AttachmentTypeImage, table.AttachmentTypeAnimatedImage, table.AttachmentTypeEphemeralImage:
		return "image", true
	case table.AttachmentTypeVideo, table.AttachmentTypeEphemeralVideo:
		return "video", true
	case table.AttachmentTypeAudio:
		return "audio", true
	case table.AttachmentTypeSoundBite:
		return "voice", true
	case table.AttachmentTypeFile:
		return "file", true
	case table.AttachmentTypeSticker, table.AttachmentTypeSelfieSticker, table.AttachmentTypeThirdPartySticker:
		return "sticker", true
	default:
		return "", false
	}
}

func fileKey(messageID, fbid string, index int64) string {
	if fbid != "" {
		return messageID + "\x00" + fbid
	}
	return fmt.Sprintf("%s\x00#%d", messageID, index)
}
