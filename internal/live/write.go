package live

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	"go.mau.fi/whatsmeow/proto/waMediaTransport"
	"go.mau.fi/whatsmeow/proto/waMsgApplication"
	waTypes "go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

// Writer is the part of the encrypted client that sends prepared Messenger
// payloads and uploads files. *E2EE implements it; tests record the calls.
// id is the Messenger message id to use; a retry with the same id is the
// same message to the server.
type Writer interface {
	SendConsumer(ctx context.Context, to string, msg *waConsumerApplication.ConsumerApplication, meta *waMsgApplication.MessageApplication_Metadata, id string) (string, error)
	UploadFile(ctx context.Context, data []byte, mediaType whatsmeow.MediaType) (whatsmeow.UploadResponse, error)
}

// SendConsumer sends one consumer application payload over the encrypted
// socket. A nil meta sends no quote.
func (e *E2EE) SendConsumer(ctx context.Context, to string, msg *waConsumerApplication.ConsumerApplication, meta *waMsgApplication.MessageApplication_Metadata, id string) (string, error) {
	if e == nil || e.Client == nil {
		return "", fmt.Errorf("%w: live e2ee client is nil", store.ErrReplyNotSent)
	}
	if !e.Ready() {
		return "", fmt.Errorf("%w: live e2ee socket is not connected", store.ErrReplyNotSent)
	}
	jid, err := waTypes.ParseJID(to)
	if err != nil {
		return "", fmt.Errorf("%w: invalid live recipient: %v", store.ErrReplyNotSent, err)
	}
	if jid.Server != waTypes.MessengerServer && jid.Server != waTypes.GroupServer {
		return "", fmt.Errorf("%w: unsupported live recipient server %q", store.ErrReplyNotSent, jid.Server)
	}
	resp, err := e.Client.SendFBMessage(ctx, jid, msg, meta, whatsmeow.SendRequestExtra{ID: waTypes.MessageID(id)})
	if err != nil {
		return "", err
	}
	return string(resp.ID), nil
}

// UploadFile encrypts and uploads one file for a later message.
func (e *E2EE) UploadFile(ctx context.Context, data []byte, mediaType whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	if e == nil || e.Client == nil {
		return whatsmeow.UploadResponse{}, errors.New("live e2ee client is nil")
	}
	if !e.Ready() {
		return whatsmeow.UploadResponse{}, errors.New("live e2ee socket is not connected")
	}
	return e.Client.Upload(ctx, data, mediaType)
}

// NewMessageID returns a Messenger offline threading id: the time in
// milliseconds shifted left 22 bits, with random low bits. It is what the
// Messenger clients use as the id of an outgoing message.
func NewMessageID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	low := int64(binary.BigEndian.Uint32(b[:]) & (1<<22 - 1))
	return strconv.FormatInt(time.Now().UnixMilli()<<22|low, 10)
}

// PartCount is how many Messenger messages a draft sends: one for the text
// of a message (if any) plus one per file, or one for a reaction, edit or
// unsend.
func PartCount(d store.ReplyDraft) int {
	if d.Action != store.ActionMessage && d.Action != "" {
		return 1
	}
	n := len(d.Files)
	if strings.TrimSpace(d.Text) != "" {
		n++
	}
	return max(n, 1)
}

// ExecuteDraft performs an approved, claimed draft: a message with an
// optional quote and files, a reaction, an edit or an unsend. ids are the
// message ids chosen when the draft was claimed (see PartCount). It returns
// the ids that Messenger accepted. An error wrapping store.ErrReplyNotSent
// means nothing reached Messenger; any other error after the first part may
// have delivered some parts, and sent says which.
func (s *Syncer) ExecuteDraft(ctx context.Context, approved store.ReplyRecipient, d store.ReplyDraft, ids []string) (sent []string, err error) {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	notSent := func(err error) ([]string, error) {
		return nil, fmt.Errorf("%w: %w", store.ErrReplyNotSent, err)
	}
	w, ok := s.sender.(Writer)
	if !ok {
		return notSent(errors.New("this live client cannot send replies, files, reactions, edits or unsends"))
	}
	to, err := s.liveAddress(ctx, approved.ChatID, &approved)
	if err != nil {
		return notSent(err)
	}
	if len(ids) != PartCount(d) {
		return notSent(fmt.Errorf("draft %d needs %d message ids, got %d", d.ID, PartCount(d), len(ids)))
	}
	isGroup := approved.Kind == "group"
	switch d.Action {
	case store.ActionReaction, store.ActionEdit, store.ActionUnsend:
		target, err := s.store.Message(ctx, d.ChatID, d.Target)
		if err != nil {
			return notSent(err)
		}
		key, err := s.messageKey(to, isGroup, target)
		if err != nil {
			return notSent(err)
		}
		now := time.Now()
		msg := actionPayload(d, key, now)
		id, err := w.SendConsumer(ctx, to, msg, nil, ids[0])
		if err != nil {
			return nil, err
		}
		if id == "" {
			id = ids[0]
		}
		s.recordAction(ctx, d, now.UnixMilli())
		return []string{id}, nil
	case store.ActionMessage, "":
	default:
		return notSent(fmt.Errorf("unknown draft action %q", d.Action))
	}

	var meta *waMsgApplication.MessageApplication_Metadata
	if d.ReplyTo != "" {
		target, err := s.store.Message(ctx, d.ChatID, d.ReplyTo)
		if err != nil {
			return notSent(fmt.Errorf("quoted message: %w", err))
		}
		participant, err := s.senderJID(target)
		if err != nil {
			return notSent(err)
		}
		meta = &waMsgApplication.MessageApplication_Metadata{
			QuotedMessage: &waMsgApplication.MessageApplication_Metadata_QuotedMessage{
				StanzaID:    proto.String(target.ID),
				Participant: proto.String(participant),
			},
		}
	}
	// Every file is read, checked against what the user approved and
	// uploaded before the first message goes out, so a file problem sends
	// nothing.
	payloads := make([]*waConsumerApplication.ConsumerApplication, 0, len(d.Files))
	datas := make([][]byte, 0, len(d.Files))
	for _, f := range d.Files {
		data, err := readApprovedFile(f)
		if err != nil {
			return notSent(err)
		}
		msg, err := s.uploadPayload(ctx, w, f, data)
		if err != nil {
			return notSent(fmt.Errorf("upload %s: %w", f.Name, err))
		}
		payloads = append(payloads, msg)
		datas = append(datas, data)
	}
	next := 0
	nowMS := time.Now().UnixMilli()
	// After the first part went out, no error may claim that nothing was
	// sent: the caller would then allow a retry that repeats the text.
	defer func() {
		if err != nil && len(sent) > 0 {
			err = fmt.Errorf("%d of %d parts were sent, then: %v", len(sent), len(ids), err)
		}
	}()
	if text := strings.TrimSpace(d.Text); text != "" {
		id, err := w.SendConsumer(ctx, to, textPayload(text), meta, ids[next])
		if err != nil {
			return sent, err
		}
		if id == "" {
			id = ids[next]
		}
		sent = append(sent, id)
		s.recordSent(ctx, d.ChatID, id, text, "text", nowMS, nil, nil)
		meta = nil // The quote goes on the first message only.
		next++
	}
	for i, msg := range payloads {
		id, err := w.SendConsumer(ctx, to, msg, meta, ids[next])
		if err != nil {
			return sent, err
		}
		if id == "" {
			id = ids[next]
		}
		sent = append(sent, id)
		f := d.Files[i]
		s.recordSent(ctx, d.ChatID, id, "", "media", nowMS, &f, datas[i])
		meta = nil
		next++
	}
	return sent, nil
}

// liveAddress is sendAddress without the text check.
func (s *Syncer) liveAddress(ctx context.Context, chatID string, approved *store.ReplyRecipient) (string, error) {
	return s.sendAddress(ctx, chatID, "-", approved)
}

func (s *Syncer) meJID() string {
	return waTypes.NewJID(strconv.FormatInt(s.meID, 10), waTypes.MessengerServer).String()
}

// senderJID is the Messenger address of a message's author.
func (s *Syncer) senderJID(m *store.Message) (string, error) {
	if m.FromMe {
		if s.meID == 0 {
			return "", errors.New("our own Facebook id is unknown")
		}
		return s.meJID(), nil
	}
	jid := jidFromContact(m.SenderID)
	if jid == "" {
		jid = jidFromContact(s.store.CanonicalContactID(m.SenderID))
	}
	if jid == "" {
		return "", fmt.Errorf("the author of message %q has no Messenger id", m.ID)
	}
	return jid, nil
}

// messageKey addresses a message for a reaction, edit or unsend: the chat,
// the id, whether we sent it and, in a group, who did.
func (s *Syncer) messageKey(chatJID string, group bool, m *store.Message) (*waCommon.MessageKey, error) {
	if !store.LiveMessageID(m.ID) {
		return nil, fmt.Errorf("message %q did not come over encrypted Messenger", m.ID)
	}
	key := &waCommon.MessageKey{RemoteJID: proto.String(chatJID), ID: proto.String(m.ID)}
	if m.FromMe {
		key.FromMe = proto.Bool(true)
	}
	if group {
		participant, err := s.senderJID(m)
		if err != nil {
			return nil, err
		}
		key.Participant = proto.String(participant)
	}
	return key, nil
}

func textPayload(text string) *waConsumerApplication.ConsumerApplication {
	return contentPayload(&waConsumerApplication.ConsumerApplication_Content{
		Content: &waConsumerApplication.ConsumerApplication_Content_MessageText{
			MessageText: &waCommon.MessageText{Text: proto.String(text)},
		},
	})
}

func contentPayload(c *waConsumerApplication.ConsumerApplication_Content) *waConsumerApplication.ConsumerApplication {
	return &waConsumerApplication.ConsumerApplication{
		Payload: &waConsumerApplication.ConsumerApplication_Payload{
			Payload: &waConsumerApplication.ConsumerApplication_Payload_Content{Content: c},
		},
	}
}

// actionPayload builds a reaction (empty emoji removes ours), an edit or an
// unsend (revoke) for key.
func actionPayload(d store.ReplyDraft, key *waCommon.MessageKey, now time.Time) *waConsumerApplication.ConsumerApplication {
	switch d.Action {
	case store.ActionReaction:
		return contentPayload(&waConsumerApplication.ConsumerApplication_Content{
			Content: &waConsumerApplication.ConsumerApplication_Content_ReactionMessage{
				ReactionMessage: &waConsumerApplication.ConsumerApplication_ReactionMessage{
					Key: key, Text: proto.String(d.Emoji), SenderTimestampMS: proto.Int64(now.UnixMilli()),
				},
			},
		})
	case store.ActionEdit:
		return contentPayload(&waConsumerApplication.ConsumerApplication_Content{
			Content: &waConsumerApplication.ConsumerApplication_Content_EditMessage{
				EditMessage: &waConsumerApplication.ConsumerApplication_EditMessage{
					Key: key, Message: &waCommon.MessageText{Text: proto.String(strings.TrimSpace(d.Text))},
					TimestampMS: proto.Int64(now.UnixMilli()),
				},
			},
		})
	default: // unsend
		return &waConsumerApplication.ConsumerApplication{
			Payload: &waConsumerApplication.ConsumerApplication_Payload{
				Payload: &waConsumerApplication.ConsumerApplication_Payload_ApplicationData{
					ApplicationData: &waConsumerApplication.ConsumerApplication_ApplicationData{
						ApplicationContent: &waConsumerApplication.ConsumerApplication_ApplicationData_Revoke{
							Revoke: &waConsumerApplication.ConsumerApplication_RevokeMessage{Key: key},
						},
					},
				},
			},
		}
	}
}

// readApprovedFile reads a draft file and refuses it when it is no longer
// the file the user approved.
func readApprovedFile(f store.DraftFile) ([]byte, error) {
	info, err := os.Lstat(f.Path)
	if err != nil {
		return nil, fmt.Errorf("file %s: %w", f.Name, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("file %s is no longer a regular file", f.Name)
	}
	if info.Size() != f.Size || info.Size() > store.MaxDraftFileBytes {
		return nil, fmt.Errorf("file %s changed since it was approved; save the draft again", f.Name)
	}
	file, err := os.Open(f.Path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, store.MaxDraftFileBytes+1))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if int64(len(data)) != f.Size || hex.EncodeToString(sum[:]) != f.SHA256 {
		return nil, fmt.Errorf("file %s changed since it was approved; save the draft again", f.Name)
	}
	return data, nil
}

// uploadPayload uploads one file and wraps it the way the Messenger apps
// expect: images with dimensions, GIFs as looping video, audio, video, or a
// document with its file name.
func (s *Syncer) uploadPayload(ctx context.Context, w Writer, f store.DraftFile, data []byte) (*waConsumerApplication.ConsumerApplication, error) {
	mime := f.Mime
	kind := f.Kind
	width, height := f.Width, f.Height
	gif := false
	mediaType := whatsmeow.MediaDocument
	switch kind {
	case "image":
		if mime == "image/png" {
			data = pngToNRGBA(data)
		}
		if width == 0 || height == 0 {
			if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
				width, height = cfg.Width, cfg.Height
			}
		}
		mediaType = whatsmeow.MediaImage
		if mime == "image/gif" {
			// Messenger wants GIFs as a looping video message.
			gif = true
			mediaType = whatsmeow.MediaVideo
		}
	case "video":
		mediaType = whatsmeow.MediaVideo
	case "audio":
		mediaType = whatsmeow.MediaAudio
	}
	up, err := w.UploadFile(ctx, data, mediaType)
	if err != nil {
		return nil, err
	}
	tw, th := clampTo400(width, height)
	if tw == 0 && kind == "image" {
		tw, th = 400, 400
	}
	transport := &waMediaTransport.WAMediaTransport{
		Integral: &waMediaTransport.WAMediaTransport_Integral{
			FileSHA256:        up.FileSHA256,
			MediaKey:          up.MediaKey,
			FileEncSHA256:     up.FileEncSHA256,
			DirectPath:        proto.String(up.DirectPath),
			MediaKeyTimestamp: proto.Int64(time.Now().Unix()),
		},
		Ancillary: &waMediaTransport.WAMediaTransport_Ancillary{
			FileLength: proto.Uint64(uint64(len(data))),
			Mimetype:   proto.String(mime),
			// The Messenger apps do not show media without a thumbnail size.
			Thumbnail: &waMediaTransport.WAMediaTransport_Ancillary_Thumbnail{
				ThumbnailWidth:  proto.Uint32(uint32(tw)),
				ThumbnailHeight: proto.Uint32(uint32(th)),
			},
			ObjectID: proto.String(up.ObjectID),
		},
	}
	content := &waConsumerApplication.ConsumerApplication_Content{}
	switch {
	case kind == "image" && !gif:
		m := &waConsumerApplication.ConsumerApplication_ImageMessage{Caption: &waCommon.MessageText{}}
		err = m.Set(&waMediaTransport.ImageTransport{
			Integral:  &waMediaTransport.ImageTransport_Integral{Transport: transport},
			Ancillary: &waMediaTransport.ImageTransport_Ancillary{Width: proto.Uint32(uint32(width)), Height: proto.Uint32(uint32(height))},
		})
		content.Content = &waConsumerApplication.ConsumerApplication_Content_ImageMessage{ImageMessage: m}
	case kind == "video" || gif:
		m := &waConsumerApplication.ConsumerApplication_VideoMessage{Caption: &waCommon.MessageText{}}
		anc := &waMediaTransport.VideoTransport_Ancillary{Width: proto.Uint32(uint32(width)), Height: proto.Uint32(uint32(height))}
		if gif {
			anc.GifPlayback = proto.Bool(true)
		}
		err = m.Set(&waMediaTransport.VideoTransport{
			Integral:  &waMediaTransport.VideoTransport_Integral{Transport: transport},
			Ancillary: anc,
		})
		content.Content = &waConsumerApplication.ConsumerApplication_Content_VideoMessage{VideoMessage: m}
	case kind == "audio":
		m := &waConsumerApplication.ConsumerApplication_AudioMessage{PTT: proto.Bool(false)}
		err = m.Set(&waMediaTransport.AudioTransport{
			Integral:  &waMediaTransport.AudioTransport_Integral{Transport: transport},
			Ancillary: &waMediaTransport.AudioTransport_Ancillary{},
		})
		content.Content = &waConsumerApplication.ConsumerApplication_Content_AudioMessage{AudioMessage: m}
	default:
		m := &waConsumerApplication.ConsumerApplication_DocumentMessage{FileName: proto.String(f.Name)}
		err = m.Set(&waMediaTransport.DocumentTransport{
			Integral:  &waMediaTransport.DocumentTransport_Integral{Transport: transport},
			Ancillary: &waMediaTransport.DocumentTransport_Ancillary{},
		})
		content.Content = &waConsumerApplication.ConsumerApplication_Content_DocumentMessage{DocumentMessage: m}
	}
	if err != nil {
		return nil, err
	}
	return contentPayload(content), nil
}

func clampTo400(w, h int) (int, int) {
	if w > 400 {
		h = h * 400 / w
		w = 400
	}
	if h > 400 {
		w = w * 400 / h
		h = 400
	}
	return w, h
}

// pngToNRGBA re-encodes a PNG whose color model Messenger refuses.
func pngToNRGBA(data []byte) []byte {
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.ColorModel == color.NRGBAModel {
		return data
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return data
	}
	b := img.Bounds()
	out := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(out, out.Bounds(), img, b.Min, draw.Src)
	var buf bytes.Buffer
	if err = png.Encode(&buf, out); err != nil {
		return data
	}
	return buf.Bytes()
}

// recordSent stores an outgoing message in the archive, with a copy of its
// file when the media directory is configured. A failure is logged: the
// message already went out.
func (s *Syncer) recordSent(ctx context.Context, chatID, id, text, kind string, ts int64, f *store.DraftFile, data []byte) {
	if s.store == nil {
		return
	}
	if s.meName != "" {
		_ = s.store.UpsertContact(ctx, contactID(s.meID), s.meName)
	}
	if err := s.store.UpsertSentByTool(ctx, []store.Message{{
		ChatID: chatID, ID: id, SenderID: contactID(s.meID), FromMe: true, TS: ts, Text: text, Kind: kind,
	}}); err != nil {
		s.logger.Warn().Err(err).Msg("live: message was sent but not stored")
		return
	}
	_ = s.store.TouchChat(ctx, chatID, ts)
	if f != nil && s.mediaDir != "" && len(data) > 0 {
		if _, err := s.storeMedia(chatID, id, []*Media{{
			Data: data, Mime: f.Mime, Kind: f.Kind, Name: f.Name, Width: f.Width, Height: f.Height,
		}}); err != nil {
			s.logger.Warn().Err(err).Msg("live: sent file was not copied to the archive")
		}
	}
}

// recordAction applies a sent reaction, edit or unsend to the archive.
func (s *Syncer) recordAction(ctx context.Context, d store.ReplyDraft, ts int64) {
	if s.store == nil {
		return
	}
	var err error
	switch d.Action {
	case store.ActionReaction:
		if d.Emoji == "" {
			err = s.store.DeleteReaction(ctx, d.ChatID, d.Target, contactID(s.meID), ts)
		} else {
			err = s.store.UpsertReaction(ctx, store.Reaction{ChatID: d.ChatID, MessageID: d.Target, SenderID: contactID(s.meID), Emoji: d.Emoji, TS: ts})
		}
	case store.ActionEdit:
		err = s.store.EditMessage(ctx, d.ChatID, d.Target, strings.TrimSpace(d.Text), ts)
	case store.ActionUnsend:
		err = s.store.UnsendMessage(ctx, d.ChatID, d.Target, ts)
	}
	if err != nil {
		s.logger.Warn().Err(err).Str("action", d.Action).Msg("live: change was sent but not stored")
	}
}
