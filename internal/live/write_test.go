package live

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	"go.mau.fi/whatsmeow/proto/waMsgApplication"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

// recordingWriter is a recorded transport: it keeps every payload instead of
// sending it. No test talks to Messenger.
type recordingWriter struct {
	fakeSender
	sends     []recordedSend
	uploads   []whatsmeow.MediaType
	failAt    int // 1-based send that fails; 0 never
	uploadErr error
}

type recordedSend struct {
	to   string
	msg  *waConsumerApplication.ConsumerApplication
	meta *waMsgApplication.MessageApplication_Metadata
	id   string
}

func (w *recordingWriter) SendConsumer(ctx context.Context, to string, msg *waConsumerApplication.ConsumerApplication, meta *waMsgApplication.MessageApplication_Metadata, id string) (string, error) {
	if w.failAt > 0 && len(w.sends)+1 == w.failAt {
		return "", errors.New("socket closed mid-send")
	}
	w.sends = append(w.sends, recordedSend{to: to, msg: msg, meta: meta, id: id})
	return id, nil
}

func (w *recordingWriter) UploadFile(ctx context.Context, data []byte, mediaType whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	if w.uploadErr != nil {
		return whatsmeow.UploadResponse{}, w.uploadErr
	}
	w.uploads = append(w.uploads, mediaType)
	sum := sha256.Sum256(data)
	return whatsmeow.UploadResponse{DirectPath: "/v/t62/x", ObjectID: "obj", MediaKey: []byte("k"), FileSHA256: sum[:], FileEncSHA256: sum[:], FileLength: uint64(len(data))}, nil
}

func writeFixture(t *testing.T) (*Syncer, *store.Store, *recordingWriter) {
	t.Helper()
	st := testStore(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(st.UpsertChat(ctx, store.Chat{ID: "fb:live:222", Kind: "individual", Name: "Ana", FBThreadKey: 222}))
	must(st.UpsertChat(ctx, store.Chat{ID: "fb:live:group:999@g.us", Kind: "group", Name: "Transport", LiveJID: "999@g.us"}))
	must(st.UpsertMessages(ctx, []store.Message{
		{ChatID: "fb:live:222", ID: "7523414462639260033", SenderID: "fbp:222", TS: 1000, Text: "Bonnie:", Kind: "text"},
		{ChatID: "fb:live:222", ID: "7523414462639260099", SenderID: "fbp:111", FromMe: true, TS: 2000, Text: "Mulțumesc", Kind: "text"},
		{ChatID: "fb:live:group:999@g.us", ID: "7523414462639261111", SenderID: "fbp:333", TS: 3000, Text: "Plecăm?", Kind: "text"},
	}))
	w := &recordingWriter{fakeSender: fakeSender{ready: true}}
	s := NewSyncer(ctx, st, 111, "Me", w, nil, zerolog.Nop())
	return s, st, w
}

func recipientOf(t *testing.T, st *store.Store, chatID string) store.ReplyRecipient {
	t.Helper()
	chat, err := st.Chat(context.Background(), chatID)
	if err != nil {
		t.Fatal(err)
	}
	return chat.ReplyRecipient()
}

func saveDraft(t *testing.T, st *store.Store, in store.DraftInput) store.ReplyDraft {
	t.Helper()
	d, err := st.SaveDraft(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func ids(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = NewMessageID()
	}
	return out
}

func TestExecuteQuotedReplyCarriesTheQuoteAndTheChosenID(t *testing.T) {
	s, st, w := writeFixture(t)
	d := saveDraft(t, st, store.DraftInput{ChatID: "fb:live:222", Text: "Da, o luăm", ReplyTo: "7523414462639260033"})
	want := ids(PartCount(d))
	sent, err := s.ExecuteDraft(context.Background(), recipientOf(t, st, "fb:live:222"), d, want)
	if err != nil || len(sent) != 1 || sent[0] != want[0] {
		t.Fatalf("sent %v, %v", sent, err)
	}
	got := w.sends[0]
	if got.to != "222@msgr" || got.id != want[0] {
		t.Fatalf("address or id: %+v", got)
	}
	q := got.meta.GetQuotedMessage()
	if q.GetStanzaID() != "7523414462639260033" || q.GetParticipant() != "222@msgr" {
		t.Fatalf("quote: %+v", q)
	}
	if text := got.msg.GetPayload().GetContent().GetMessageText().GetText(); text != "Da, o luăm" {
		t.Fatalf("text %q", text)
	}
	// The sent message is in the archive under the id Messenger accepted.
	if m, err := st.Message(context.Background(), "fb:live:222", want[0]); err != nil || !m.FromMe || m.Text != "Da, o luăm" {
		t.Fatalf("archived: %+v %v", m, err)
	}
}

func TestExecuteReactionInAGroupNamesTheAuthor(t *testing.T) {
	s, st, w := writeFixture(t)
	d := saveDraft(t, st, store.DraftInput{ChatID: "fb:live:group:999@g.us", Action: store.ActionReaction, Target: "7523414462639261111", Emoji: "👍"})
	if _, err := s.ExecuteDraft(context.Background(), recipientOf(t, st, "fb:live:group:999@g.us"), d, ids(1)); err != nil {
		t.Fatal(err)
	}
	r := w.sends[0].msg.GetPayload().GetContent().GetReactionMessage()
	key := r.GetKey()
	if w.sends[0].to != "999@g.us" || r.GetText() != "👍" || key.GetID() != "7523414462639261111" ||
		key.GetRemoteJID() != "999@g.us" || key.GetParticipant() != "333@msgr" || key.GetFromMe() {
		t.Fatalf("reaction: to=%s %+v", w.sends[0].to, r)
	}
	reactions, err := st.ReactionsForMessages(context.Background(), "fb:live:group:999@g.us", []string{"7523414462639261111"})
	if err != nil || len(reactions["7523414462639261111"]) != 1 {
		t.Fatalf("archived reaction: %+v %v", reactions, err)
	}
	// An empty emoji removes ours.
	d = saveDraft(t, st, store.DraftInput{ChatID: "fb:live:group:999@g.us", Action: store.ActionReaction, Target: "7523414462639261111"})
	if _, err := s.ExecuteDraft(context.Background(), recipientOf(t, st, "fb:live:group:999@g.us"), d, ids(1)); err != nil {
		t.Fatal(err)
	}
	if got := w.sends[1].msg.GetPayload().GetContent().GetReactionMessage(); got.GetText() != "" || got.Text == nil {
		t.Fatalf("removal must send an empty reaction: %+v", got)
	}
}

func TestExecuteEditAndUnsendOwnMessage(t *testing.T) {
	s, st, w := writeFixture(t)
	r := recipientOf(t, st, "fb:live:222")
	edit := saveDraft(t, st, store.DraftInput{ChatID: "fb:live:222", Action: store.ActionEdit, Target: "7523414462639260099", Text: "Mulțumesc mult"})
	if _, err := s.ExecuteDraft(context.Background(), r, edit, ids(1)); err != nil {
		t.Fatal(err)
	}
	e := w.sends[0].msg.GetPayload().GetContent().GetEditMessage()
	if e.GetKey().GetID() != "7523414462639260099" || !e.GetKey().GetFromMe() || e.GetMessage().GetText() != "Mulțumesc mult" {
		t.Fatalf("edit: %+v", e)
	}
	unsend := saveDraft(t, st, store.DraftInput{ChatID: "fb:live:222", Action: store.ActionUnsend, Target: "7523414462639260099"})
	if _, err := s.ExecuteDraft(context.Background(), r, unsend, ids(1)); err != nil {
		t.Fatal(err)
	}
	rv := w.sends[1].msg.GetPayload().GetApplicationData().GetRevoke()
	if rv.GetKey().GetID() != "7523414462639260099" || !rv.GetKey().GetFromMe() {
		t.Fatalf("revoke: %+v", rv)
	}
	m, err := st.Message(context.Background(), "fb:live:222", "7523414462639260099")
	if err != nil || m.Kind != "unsent" {
		t.Fatalf("archive after unsend: %+v %v", m, err)
	}
	// Someone else's message cannot be edited or unsent.
	if _, err := st.SaveDraft(context.Background(), store.DraftInput{ChatID: "fb:live:222", Action: store.ActionUnsend, Target: "7523414462639260033"}); err == nil {
		t.Fatal("drafted an unsend of someone else's message")
	}
}

func pngFile(t *testing.T) (string, store.DraftFile) {
	t.Helper()
	img := image.NewPaletted(image.Rect(0, 0, 8, 6), color.Palette{color.Black, color.White})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "bonnie.png")
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return path, store.DraftFile{Path: path, Name: "bonnie.png", Mime: "image/png", Kind: "image", Size: int64(buf.Len()), SHA256: hex.EncodeToString(sum[:]), Width: 8, Height: 6}
}

func TestExecuteTextAndPhotoUploadsFirstThenSendsInOrder(t *testing.T) {
	s, st, w := writeFixture(t)
	s.SetMedia(nil, t.TempDir())
	_, f := pngFile(t)
	d := saveDraft(t, st, store.DraftInput{ChatID: "fb:live:group:999@g.us", Text: "Bonnie:", ReplyTo: "7523414462639261111", Files: []store.DraftFile{f}})
	want := ids(PartCount(d))
	if len(want) != 2 {
		t.Fatalf("parts = %d", len(want))
	}
	sent, err := s.ExecuteDraft(context.Background(), recipientOf(t, st, "fb:live:group:999@g.us"), d, want)
	if err != nil || len(sent) != 2 {
		t.Fatalf("sent %v %v", sent, err)
	}
	if len(w.uploads) != 1 || w.uploads[0] != whatsmeow.MediaImage {
		t.Fatalf("uploads: %v", w.uploads)
	}
	if w.sends[0].meta.GetQuotedMessage().GetStanzaID() != "7523414462639261111" || w.sends[1].meta != nil {
		t.Fatal("the quote belongs on the first message only")
	}
	img := w.sends[1].msg.GetPayload().GetContent().GetImageMessage()
	if img == nil {
		t.Fatalf("second part is not an image: %+v", w.sends[1].msg)
	}
	files, err := st.Attachments(context.Background(), "fb:live:group:999@g.us", want[1])
	if err != nil || len(files) != 1 {
		t.Fatalf("sent photo not archived: %+v %v", files, err)
	}
}

func TestExecuteRefusesAChangedFileBeforeSendingAnything(t *testing.T) {
	s, st, w := writeFixture(t)
	path, f := pngFile(t)
	d := saveDraft(t, st, store.DraftInput{ChatID: "fb:live:222", Text: "Poze", Files: []store.DraftFile{f}})
	if err := os.WriteFile(path, []byte("something else entirely"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := s.ExecuteDraft(context.Background(), recipientOf(t, st, "fb:live:222"), d, ids(2))
	if !errors.Is(err, store.ErrReplyNotSent) || len(w.sends) != 0 || len(w.uploads) != 0 {
		t.Fatalf("err=%v sends=%d uploads=%d", err, len(w.sends), len(w.uploads))
	}
}

func TestExecuteUploadFailureSendsNothing(t *testing.T) {
	s, st, w := writeFixture(t)
	w.uploadErr = errors.New("upload refused")
	_, f := pngFile(t)
	d := saveDraft(t, st, store.DraftInput{ChatID: "fb:live:222", Text: "Poze", Files: []store.DraftFile{f}})
	_, err := s.ExecuteDraft(context.Background(), recipientOf(t, st, "fb:live:222"), d, ids(2))
	if !errors.Is(err, store.ErrReplyNotSent) || len(w.sends) != 0 {
		t.Fatalf("err=%v sends=%d", err, len(w.sends))
	}
}

func TestExecutePartialFailureReportsWhatWentOut(t *testing.T) {
	s, st, w := writeFixture(t)
	w.failAt = 2
	_, f := pngFile(t)
	d := saveDraft(t, st, store.DraftInput{ChatID: "fb:live:222", Text: "Poze", Files: []store.DraftFile{f}})
	sent, err := s.ExecuteDraft(context.Background(), recipientOf(t, st, "fb:live:222"), d, ids(2))
	if err == nil || errors.Is(err, store.ErrReplyNotSent) || len(sent) != 1 {
		t.Fatalf("partial: sent=%v err=%v", sent, err)
	}
}

func TestExecuteRefusesARecipientThatChanged(t *testing.T) {
	s, st, w := writeFixture(t)
	d := saveDraft(t, st, store.DraftInput{ChatID: "fb:live:222", Action: store.ActionReaction, Target: "7523414462639260033", Emoji: "❤️"})
	r := recipientOf(t, st, "fb:live:222")
	r.ThreadKey = 999 // approved for another address
	if _, err := s.ExecuteDraft(context.Background(), r, d, ids(1)); !errors.Is(err, store.ErrReplyNotSent) || len(w.sends) != 0 {
		t.Fatalf("err=%v sends=%d", err, len(w.sends))
	}
}

func TestNewMessageIDLooksLikeAMessengerID(t *testing.T) {
	a, b := NewMessageID(), NewMessageID()
	if a == b || !store.LiveMessageID(a) {
		t.Fatalf("ids %q %q", a, b)
	}
}

type notSentWriter struct{ recordingWriter }

func (w *notSentWriter) SendConsumer(ctx context.Context, to string, msg *waConsumerApplication.ConsumerApplication, meta *waMsgApplication.MessageApplication_Metadata, id string) (string, error) {
	if len(w.sends) == 1 {
		return "", store.ErrReplyNotSent
	}
	return w.recordingWriter.SendConsumer(ctx, to, msg, meta, id)
}

func TestExecuteLaterNotSentDoesNotClaimNothingWasSent(t *testing.T) {
	_, st, _ := writeFixture(t)
	w := &notSentWriter{recordingWriter{fakeSender: fakeSender{ready: true}}}
	s := NewSyncer(context.Background(), st, 111, "Me", w, nil, zerolog.Nop())
	_, f := pngFile(t)
	d := saveDraft(t, st, store.DraftInput{ChatID: "fb:live:222", Text: "Poze", Files: []store.DraftFile{f}})
	sent, err := s.ExecuteDraft(context.Background(), recipientOf(t, st, "fb:live:222"), d, ids(2))
	if len(sent) != 1 || err == nil || errors.Is(err, store.ErrReplyNotSent) {
		t.Fatalf("sent=%v err=%v", sent, err)
	}
}
