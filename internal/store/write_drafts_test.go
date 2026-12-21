package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func writeDraftStore(t *testing.T) *Store {
	t.Helper()
	st := openAt(t, t.TempDir()+"/w.db")
	ctx := context.Background()
	must(t, st.UpsertChat(ctx, Chat{ID: "x", Name: "Ana", Kind: "individual", FBThreadKey: 42}))
	must(t, st.UpsertMessages(ctx, []Message{
		{ChatID: "x", ID: "7523414462639260033", SenderID: "fbp:42", TS: 1, Text: "Bonnie:", Kind: "text"},
		{ChatID: "x", ID: "7523414462639260034", SenderID: "", TS: 2, Text: "Ana a adăugat-o pe Ion", Kind: "system"},
		{ChatID: "x", ID: "1761000000000-ana", SenderID: "ana", TS: 3, Text: "din export", Kind: "text"},
	}))
	return st
}

// An older mezzenger binary sends the legacy text column of any approved
// draft. Only plain text drafts may put their text there.
func TestNonPlainDraftsKeepTheLegacyTextColumnEmpty(t *testing.T) {
	st := writeDraftStore(t)
	ctx := context.Background()
	file := DraftFile{Path: "/tmp/a.png", Name: "a.png", Mime: "image/png", Kind: "image", Size: 10, SHA256: "ab"}
	cases := []DraftInput{
		{ChatID: "x", Text: "Da", ReplyTo: "7523414462639260033"},
		{ChatID: "x", Text: "Poze", Files: []DraftFile{file}},
		{ChatID: "x", Action: ActionReaction, Target: "7523414462639260033", Emoji: "👍"},
	}
	for _, in := range cases {
		d, err := st.SaveDraft(ctx, in)
		must(t, err)
		var legacy string
		must(t, st.db.QueryRow(`SELECT text FROM reply_drafts WHERE id = ?`, d.ID).Scan(&legacy))
		if legacy != "" || d.Text != in.Text {
			t.Fatalf("%+v: legacy text %q, draft text %q", in, legacy, d.Text)
		}
	}
	d, err := st.SaveReplyDraft(ctx, 0, 0, "x", "simplu")
	must(t, err)
	var legacy string
	must(t, st.db.QueryRow(`SELECT text FROM reply_drafts WHERE id = ?`, d.ID).Scan(&legacy))
	if legacy != "simplu" || !d.Plain() {
		t.Fatalf("plain draft: %q %+v", legacy, d)
	}
}

func TestDraftValidation(t *testing.T) {
	st := writeDraftStore(t)
	ctx := context.Background()
	bad := []DraftInput{
		{ChatID: "x", Action: ActionReaction, Target: "7523414462639260034", Emoji: "👍"},  // system event
		{ChatID: "x", Action: ActionReaction, Target: "1761000000000-ana", Emoji: "👍"},    // export id
		{ChatID: "x", Action: ActionReaction, Target: "7523414462639260033", Emoji: "da"}, // text as emoji
		{ChatID: "x", Action: ActionEdit, Target: "7523414462639260033", Text: "x"},       // not ours
		{ChatID: "x", Action: "delete_chat", Target: "7523414462639260033"},
		{ChatID: "x"}, // nothing to send
		{ChatID: "x", Text: "a", Files: make([]DraftFile, MaxDraftFiles+1)},
	}
	for _, in := range bad {
		if _, err := st.SaveDraft(ctx, in); err == nil {
			t.Fatalf("accepted %+v", in)
		}
	}
	// A reaction draft cannot be edited into a message.
	d, err := st.SaveDraft(ctx, DraftInput{ChatID: "x", Action: ActionReaction, Target: "7523414462639260033", Emoji: "👍"})
	must(t, err)
	if _, err := st.SaveReplyDraft(ctx, d.ID, d.Revision, "x", "text"); !errors.Is(err, ErrDraftChanged) {
		t.Fatalf("action change: %v", err)
	}
}

func TestDraftExpiresAndANewRevisionRenewsIt(t *testing.T) {
	st := writeDraftStore(t)
	ctx := context.Background()
	d, err := st.SaveReplyDraft(ctx, 0, 0, "x", "salut")
	must(t, err)
	if d.Expired(time.Now()) {
		t.Fatal("new draft expired")
	}
	old := time.Now().Add(-DraftTTL - time.Minute).UnixMilli()
	_, err = st.db.Exec(`UPDATE reply_drafts SET revised_ms = ? WHERE id = ?`, old, d.ID)
	must(t, err)
	d, err = st.ReplyDraft(ctx, d.ID)
	must(t, err)
	if !d.Expired(time.Now()) {
		t.Fatal("old draft did not expire")
	}
	d, err = st.SaveReplyDraft(ctx, d.ID, d.Revision, "x", "salut")
	must(t, err)
	if d.Expired(time.Now()) || d.Revision != 2 {
		t.Fatalf("renewed: %+v", d)
	}
}

func TestClaimStoresPartIDsAndFinishKeepsWhatWentOut(t *testing.T) {
	st := writeDraftStore(t)
	ctx := context.Background()
	chat, err := st.Chat(ctx, "x")
	must(t, err)
	r := chat.ReplyRecipient()
	d, err := st.SaveDraft(ctx, DraftInput{ChatID: "x", Text: "Da", ReplyTo: "7523414462639260033"})
	must(t, err)
	d, err = st.ApproveReplyDraft(ctx, d, r)
	must(t, err)
	d.PartIDs = []string{"7600000000000000001"}
	d, err = st.ClaimReplyDraftWithinLimit(ctx, d, r, 0, 10)
	must(t, err)
	if d.State != DraftSending || len(d.PartIDs) != 1 {
		t.Fatalf("claim: %+v", d)
	}
	d, err = st.FinishDraft(ctx, d, DraftSent, []string{"7600000000000000001"})
	must(t, err)
	if d.SentMessageID != "7600000000000000001" || d.State != DraftSent {
		t.Fatalf("finish: %+v", d)
	}
	if _, err := st.ClaimReplyDraft(ctx, d, r); !errors.Is(err, ErrDraftChanged) {
		t.Fatalf("a sent draft was claimed again: %v", err)
	}
}

// Read receipts and reply suggestions look at the latest message someone
// sent, not at "X added Y" events.
func TestInboundSkipsGroupEvents(t *testing.T) {
	st := writeDraftStore(t)
	refs, err := st.InboundMessages(context.Background(), "x", 10, 10)
	must(t, err)
	for _, r := range refs {
		if r.ID == "7523414462639260034" {
			t.Fatalf("system event in inbound refs: %+v", refs)
		}
	}
}

func TestMediaGapsListLiveMediaThatCannotBeFetched(t *testing.T) {
	st := writeDraftStore(t)
	ctx := context.Background()
	must(t, st.UpsertMessages(ctx, []Message{
		{ChatID: "x", ID: "7523414512125600843", SenderID: "fbp:42", TS: time.Date(2026, 11, 3, 18, 3, 18, 0, time.UTC).UnixMilli(), Kind: "media"},
		{ChatID: "x", ID: "7523414512133976033", SenderID: "fbp:42", TS: time.Date(2026, 11, 3, 18, 3, 19, 0, time.UTC).UnixMilli(), Kind: "media"},
		{ChatID: "x", ID: "7523414512033206459", SenderID: "fbp:42", TS: time.Date(2026, 11, 3, 18, 3, 18, 0, time.UTC).UnixMilli(), Kind: "media"},
		{ChatID: "x", ID: "7523414512041671178", SenderID: "fbp:42", TS: time.Date(2026, 11, 3, 18, 3, 18, 0, time.UTC).UnixMilli(), Kind: "media"},
		{ChatID: "x", ID: "1761000000000-ana-photo", SenderID: "ana", TS: 5, Kind: "media"},
	}))
	// One has its file, one is still queued: neither is a gap.
	must(t, st.UpsertAttachment(ctx, Attachment{ChatID: "x", MessageID: "7523414512033206459", Path: "/tmp/a.jpg", Mime: "image/jpeg"}))
	_, err := st.QueueDownload(ctx, "x", "7523414512041671178", "e2ee", []byte("{}"), 0)
	must(t, err)
	gaps, err := st.MediaGaps(ctx, time.UTC)
	must(t, err)
	if len(gaps) != 1 || gaps[0].Messages != 2 || gaps[0].Day != "2026-11-03" || gaps[0].ChatName != "Ana" {
		t.Fatalf("gaps: %+v", gaps)
	}
}

// An uncertain multi-part attempt keeps counting every claimed part: any of
// them may have reached Messenger.
func TestUncertainAttemptCountsAllClaimedParts(t *testing.T) {
	st := writeDraftStore(t)
	ctx := context.Background()
	chat, err := st.Chat(ctx, "x")
	must(t, err)
	r := chat.ReplyRecipient()
	file := DraftFile{Path: "/tmp/a.png", Name: "a.png", Mime: "image/png", Kind: "image", Size: 10, SHA256: "ab"}
	d, err := st.SaveDraft(ctx, DraftInput{ChatID: "x", Text: "Poze", Files: []DraftFile{file, file}})
	must(t, err)
	d, err = st.ApproveReplyDraft(ctx, d, r)
	must(t, err)
	d.PartIDs = []string{"7600000000000000001", "7600000000000000002", "7600000000000000003"}
	d, err = st.ClaimReplyDraftWithinLimit(ctx, d, r, 0, 10)
	must(t, err)
	_, err = st.FinishDraft(ctx, d, DraftUncertain, []string{"7600000000000000001"})
	must(t, err)
	n, err := st.CountSendAttemptsSince(ctx, 0)
	must(t, err)
	if n != 3 {
		t.Fatalf("counted %d, want 3", n)
	}
}
