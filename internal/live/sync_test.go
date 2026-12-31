package live

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	waStore "go.mau.fi/whatsmeow/store"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func testStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func textEvent(chatUser, senderUser string, fromMe bool, pushName, text, id string) *events.FBMessage {
	app := &waConsumerApplication.ConsumerApplication{
		Payload: &waConsumerApplication.ConsumerApplication_Payload{
			Payload: &waConsumerApplication.ConsumerApplication_Payload_Content{
				Content: &waConsumerApplication.ConsumerApplication_Content{
					Content: &waConsumerApplication.ConsumerApplication_Content_MessageText{
						MessageText: &waCommon.MessageText{Text: proto.String(text)},
					},
				},
			},
		},
	}
	return &events.FBMessage{
		Info: waTypes.MessageInfo{
			MessageSource: waTypes.MessageSource{
				Chat:     waTypes.JID{User: chatUser, Server: waTypes.MessengerServer},
				Sender:   waTypes.JID{User: senderUser, Server: waTypes.MessengerServer},
				IsFromMe: fromMe,
			},
			ID:        waTypes.MessageID(id),
			Timestamp: time.UnixMilli(1690000000000),
			PushName:  pushName,
		},
		Message: app,
	}
}

func TestExtractMessage(t *testing.T) {
	evt := textEvent("222", "222", false, "Ana", "salut", "m1")
	if text, kind := extractMessage(evt); text != "salut" || kind != "text" {
		t.Fatalf("extract: %q %q", text, kind)
	}
}

func TestSyncerStoresIncoming(t *testing.T) {
	st := testStore(t)
	syncer := NewSyncer(context.Background(), st, 111, "Me", nil, nil, zerolog.Nop())
	syncer.HandleEvent(textEvent("222", "222", false, "Ana Pop", "salut", "m1"))

	chat, err := st.ChatByThreadKey(context.Background(), 222)
	if err != nil {
		t.Fatal(err)
	}
	if chat.ID != "fb:live:222" || chat.Name != "Ana Pop" || chat.UnreadMessages != 1 {
		t.Fatalf("chat: %+v", chat)
	}
	msgs, err := st.Messages(context.Background(), store.MessageRange{ChatID: chat.ID, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].Text != "salut" || msgs[0].FromMe || msgs[0].ID != "m1" {
		t.Fatalf("messages: %+v", msgs)
	}
}

func TestSyncerDoesNotLinkArchiveByDisplayName(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:archive:1", Kind: "individual", Name: "Ana Pop", LastActivity: 100, LastRead: 100}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertParticipants(ctx, "fb:archive:1", []store.Contact{{ID: "p:ana-pop", Name: "Ana Pop"}, {ID: "p:me", Name: "Me"}}); err != nil {
		t.Fatal(err)
	}
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	syncer.HandleEvent(textEvent("222", "222", false, "Ana Pop", "salut", "m1"))

	archive, err := st.Chat(ctx, "fb:archive:1")
	if err != nil {
		t.Fatal(err)
	}
	if archive.FBThreadKey != 0 || archive.LinkConfirmed {
		t.Fatalf("archive chat was linked by display name: %+v", archive)
	}
	created, err := st.ChatByThreadKey(ctx, 222)
	if err != nil {
		t.Fatal(err)
	}
	if created.ID != "fb:live:222" {
		t.Fatalf("new sender did not get a separate chat: %+v", created)
	}
	msgs, err := st.Messages(ctx, store.MessageRange{ChatID: created.ID, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].Text != "salut" {
		t.Fatalf("live messages: %+v", msgs)
	}
	archiveMsgs, err := st.Messages(ctx, store.MessageRange{ChatID: archive.ID, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(archiveMsgs) != 0 {
		t.Fatalf("message landed in the archive chat: %+v", archiveMsgs)
	}
	links, err := st.LinkIdentities(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(links) != 0 || st.CanonicalContactID("p:ana-pop") != "p:ana-pop" {
		t.Fatalf("display-name match merged an identity: links=%+v canonical=%q", links, st.CanonicalContactID("p:ana-pop"))
	}
}

func TestSyncerDoesNotStealALinkedChat(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{
		ID: "fb:archive:ana", Kind: "individual", Name: "Ana Pop", FBThreadKey: 111, LastActivity: 100, LastRead: 100,
	}); err != nil {
		t.Fatal(err)
	}
	syncer := NewSyncer(ctx, st, 1, "Me", nil, nil, zerolog.Nop())
	syncer.HandleEvent(textEvent("222", "222", false, "Ana Pop", "salut", "m1"))

	kept, err := st.Chat(ctx, "fb:archive:ana")
	if err != nil {
		t.Fatal(err)
	}
	if kept.FBThreadKey != 111 {
		t.Fatalf("archive chat was relinked: %+v", kept)
	}
	created, err := st.ChatByThreadKey(ctx, 222)
	if err != nil {
		t.Fatal(err)
	}
	if created.ID != "fb:live:222" {
		t.Fatalf("new sender did not get a separate chat: %+v", created)
	}
	msgs, err := st.Messages(ctx, store.MessageRange{ChatID: "fb:archive:ana", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 0 {
		t.Fatalf("message landed in the other person's chat: %+v", msgs)
	}
}

func TestSyncerDoesNotStealALinkedGroup(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{
		ID: "fb:archive:family", Kind: "group", Name: "Family", LiveJID: "111@g.us", LastActivity: 100,
	}); err != nil {
		t.Fatal(err)
	}
	syncer := NewSyncer(ctx, st, 1, "Me", nil, nil, zerolog.Nop())
	syncer.rememberGroup(LiveGroup{JID: "999@g.us", Name: "Family"})
	syncer.HandleEvent(groupEvent("999", "222", false, "Ana", "salut", "g1"))

	kept, err := st.Chat(ctx, "fb:archive:family")
	if err != nil {
		t.Fatal(err)
	}
	if kept.LiveJID != "111@g.us" {
		t.Fatalf("archive group was relinked: %+v", kept)
	}
	created, err := st.ChatByLiveJID(ctx, "999@g.us")
	if err != nil {
		t.Fatal(err)
	}
	if created.ID == "fb:archive:family" {
		t.Fatalf("new group reused the archive chat: %+v", created)
	}
	msgs, err := st.Messages(ctx, store.MessageRange{ChatID: "fb:archive:family", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 0 {
		t.Fatalf("group message landed in the other group: %+v", msgs)
	}
}

func TestInboxThreadUsesTheChatThatAlreadyHasTheKey(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{
		ID: "fb:archive:g", Kind: "group", Name: "Family", LastActivity: 10,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:live:thread:77", Kind: "group", Name: "Family", FBThreadKey: 77}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.LinkChat(ctx, "fb:archive:g", "fb:live:thread:77"); err != nil {
		t.Fatal(err)
	}
	syncer := NewSyncer(ctx, st, 1, "Me", nil, nil, zerolog.Nop())
	id, err := syncer.ensureInboxThread(ctx, 77, "Family", 20)
	if err != nil {
		t.Fatal(err)
	}
	if id != "fb:archive:g" {
		t.Fatalf("inbox thread: %s", id)
	}
	if _, err = st.Chat(ctx, "fb:live:thread:77"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("duplicate thread chat: %v", err)
	}
}

func TestSyncerSendsToLinkedChat(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:live:222", Kind: "individual", Name: "Ana", FBThreadKey: 222, LastActivity: 100, LastRead: 100}); err != nil {
		t.Fatal(err)
	}
	sender := &fakeSender{ready: true, id: "out-1"}
	syncer := NewSyncer(ctx, st, 111, "Me", sender, nil, zerolog.Nop())
	id, err := syncer.Send(ctx, "fb:live:222", " raspuns ")
	if err != nil {
		t.Fatal(err)
	}
	if id != "out-1" || sender.jid != "222@msgr" || sender.text != "raspuns" {
		t.Fatalf("send: %s %+v", id, sender)
	}
	msgs, err := st.Messages(ctx, store.MessageRange{ChatID: "fb:live:222", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || !msgs[0].FromMe || msgs[0].Text != "raspuns" {
		t.Fatalf("stored sent message: %+v", msgs)
	}
}

func TestSyncerRejectsUnlinkedChat(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:archive:1", Kind: "individual", Name: "Ana"}); err != nil {
		t.Fatal(err)
	}
	syncer := NewSyncer(ctx, st, 111, "Me", &fakeSender{ready: true}, nil, zerolog.Nop())
	if _, err := syncer.Send(ctx, "fb:archive:1", "salut"); err == nil {
		t.Fatal("sent to an unlinked chat")
	}
}

func TestSyncerRefusesUnconfirmedArchiveLink(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:archive:1", Kind: "individual", Name: "Ana", FBThreadKey: 222}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertMessages(ctx, []store.Message{{ChatID: "fb:archive:1", ID: "m1", SenderID: "fbp:222", TS: 100, Text: "salut", Kind: "text"}}); err != nil {
		t.Fatal(err)
	}
	sender := &fakeSender{ready: true}
	syncer := NewSyncer(ctx, st, 111, "Me", sender, nil, zerolog.Nop())
	if _, err := syncer.Send(ctx, "fb:archive:1", "raspuns"); err == nil || !strings.Contains(err.Error(), "unconfirmed live association") {
		t.Fatalf("unconfirmed archive send: %v", err)
	}
	if sender.jid != "" {
		t.Fatalf("unconfirmed archive link was sent to %q", sender.jid)
	}
	if _, err := syncer.MarkRead(ctx, "fb:archive:1", 100); err == nil || !strings.Contains(err.Error(), "unconfirmed live association") {
		t.Fatalf("unconfirmed archive read receipt: %v", err)
	}
	if sender.readChat != "" {
		t.Fatalf("unconfirmed archive link receipt went to %q", sender.readChat)
	}
}

func TestSyncerSendsToConfirmedArchiveLink(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:archive:1", Kind: "individual", Name: "Ana"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:live:222", Kind: "individual", Name: "Ana", FBThreadKey: 222}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.LinkChat(ctx, "fb:archive:1", "fb:live:222"); err != nil {
		t.Fatal(err)
	}
	sender := &fakeSender{ready: true, id: "out-1"}
	syncer := NewSyncer(ctx, st, 111, "Me", sender, nil, zerolog.Nop())
	if _, err := syncer.Send(ctx, "fb:archive:1", "raspuns"); err != nil {
		t.Fatal(err)
	}
	if sender.jid != "222@msgr" {
		t.Fatalf("confirmed archive link sent to %q", sender.jid)
	}
}

func TestSyncerSendsToConfirmedArchiveGroupLink(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:archive:family", Kind: "group", Name: "Family"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:live:group:999@g.us", Kind: "group", Name: "Family", LiveJID: "999@g.us"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.LinkChat(ctx, "fb:archive:family", "fb:live:group:999@g.us"); err != nil {
		t.Fatal(err)
	}
	sender := &fakeSender{ready: true, id: "out-1"}
	syncer := NewSyncer(ctx, st, 111, "Me", sender, nil, zerolog.Nop())
	if _, err := syncer.Send(ctx, "fb:archive:family", "raspuns"); err != nil {
		t.Fatal(err)
	}
	if sender.jid != "999@g.us" {
		t.Fatalf("confirmed archive group sent to %q", sender.jid)
	}
}

func TestApprovedSendChecksAddressAndGroupType(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	for _, chat := range []store.Chat{
		{ID: "direct", Kind: "individual", Name: "Ana", FBThreadKey: 42},
		{ID: "group", Kind: "group", Name: "Transport", FBThreadKey: 99},
	} {
		if err := st.UpsertChat(ctx, chat); err != nil {
			t.Fatal(err)
		}
	}
	sender := &fakeSender{ready: true}
	syncer := NewSyncer(ctx, st, 111, "Me", sender, nil, zerolog.Nop())
	direct, err := st.Chat(ctx, "direct")
	if err != nil {
		t.Fatal(err)
	}
	approved := direct.ReplyRecipient()
	if err := st.SetThreadKey(ctx, "direct", 43); err != nil {
		t.Fatal(err)
	}
	if _, err := syncer.SendApproved(ctx, approved, "salut"); !errors.Is(err, store.ErrReplyNotSent) {
		t.Fatalf("changed destination: %v", err)
	}
	group, err := st.Chat(ctx, "group")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := syncer.SendApproved(ctx, group.ReplyRecipient(), "salut"); !errors.Is(err, store.ErrReplyNotSent) {
		t.Fatalf("group thread key must not be used as a direct destination: %v", err)
	}
	if sender.jid != "" {
		t.Fatalf("unexpected delivery to %q", sender.jid)
	}
}

func TestSyncerRequiresConnectedSender(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:live:222", Kind: "individual", Name: "Ana", FBThreadKey: 222}); err != nil {
		t.Fatal(err)
	}
	syncer := NewSyncer(ctx, st, 111, "Me", &fakeSender{ready: false}, nil, zerolog.Nop())
	if _, err := syncer.Send(ctx, "fb:live:222", "salut"); err == nil {
		t.Fatal("sent while disconnected")
	}
	readySyncer := NewSyncer(ctx, st, 111, "Me", &fakeSender{ready: true}, nil, zerolog.Nop())
	if _, err := readySyncer.Send(ctx, "missing", "salut"); err == nil || !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing chat: %v", err)
	}
}

type fakeSender struct {
	ready      bool
	id         string
	jid        string
	text       string
	readIDs    []string
	readTS     int64
	readChat   string
	readSender string
	readErr    error
}

func (f *fakeSender) Ready() bool { return f.ready }

func (f *fakeSender) SendText(ctx context.Context, to, text string) (string, error) {
	f.jid = to
	f.text = text
	return f.id, nil
}

func (f *fakeSender) MarkRead(ctx context.Context, ids []string, ts int64, chatJID, senderJID string) error {
	f.readIDs = ids
	f.readTS = ts
	f.readChat = chatJID
	f.readSender = senderJID
	return f.readErr
}

func groupEvent(groupUser, senderUser string, fromMe bool, pushName, text, id string) *events.FBMessage {
	evt := textEvent(senderUser, senderUser, fromMe, pushName, text, id)
	evt.Info.Chat = waTypes.JID{User: groupUser, Server: waTypes.GroupServer}
	evt.Info.IsGroup = true
	return evt
}

func TestSyncerStoresGroupMessage(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	syncer.HandleEvent(groupEvent("999", "222", false, "Ana", "salut", "g1"))

	chat, err := st.ChatByLiveJID(ctx, "999@g.us")
	if err != nil {
		t.Fatal(err)
	}
	if chat.ID != "fb:live:group:999@g.us" || chat.Kind != "group" || chat.Name != "Group: Ana" {
		t.Fatalf("group chat: %+v", chat)
	}
	if chat.UnreadMessages != 1 {
		t.Fatalf("group unread: %+v", chat)
	}
	msgs, err := st.Messages(ctx, store.MessageRange{ChatID: chat.ID, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].Text != "salut" || msgs[0].SenderID != "fbp:222" || msgs[0].FromMe {
		t.Fatalf("group messages: %+v", msgs)
	}

	syncer.rememberGroup(LiveGroup{
		JID: "999@g.us", Name: "Family",
		Participants: []store.Contact{{ID: "fbp:222", Name: "Ana"}, {ID: "fbp:333", Name: "Ion"}},
	})
	syncer.HandleEvent(groupEvent("999", "333", false, "Ion", "buna", "g2"))
	chat, err = st.ChatByLiveJID(ctx, "999@g.us")
	if err != nil {
		t.Fatal(err)
	}
	if chat.Name != "Family" || chat.UnreadMessages != 2 {
		t.Fatalf("named group chat: %+v", chat)
	}
	msgs, err = st.Messages(ctx, store.MessageRange{ChatID: chat.ID, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[1].SenderID != "fbp:333" {
		t.Fatalf("second group message: %+v", msgs)
	}
}

type fakeGroups struct {
	groups []LiveGroup
	err    error
}

func (f *fakeGroups) ListGroups(ctx context.Context) ([]LiveGroup, error) {
	return f.groups, f.err
}

func (f *fakeGroups) GroupInfo(ctx context.Context, jid string) (LiveGroup, error) {
	for _, group := range f.groups {
		if group.JID == jid {
			return group, nil
		}
	}
	return LiveGroup{JID: jid}, nil
}

func TestSyncerSyncsAndSendsGroups(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{
		ID: "fb:archive:family", Kind: "group", Name: "Family", LastActivity: 100, LastRead: 100,
	}); err != nil {
		t.Fatal(err)
	}
	groups := &fakeGroups{groups: []LiveGroup{
		{JID: "999@g.us", Name: "Family", Participants: []store.Contact{
			{ID: "fbp:222", Name: "Ana", Kind: "contact"},
			{ID: "fbp:333", Name: "Ion", Kind: "contact"},
		}},
		{JID: "888@g.us", Name: "Work", Participants: []store.Contact{
			{ID: "fbp:444", Name: "Elena", Kind: "contact"},
		}},
		{JID: "777@g.us", Participants: []store.Contact{
			{ID: "fbp:222", Name: "Ana", Kind: "contact"},
			{ID: "fbp:333", Name: "Ion", Kind: "contact"},
		}},
	}}
	sender := &fakeSender{ready: true, id: "out-group"}
	syncer := NewSyncer(ctx, st, 111, "Me", sender, groups, zerolog.Nop())
	if err := syncer.SyncGroups(ctx); err != nil {
		t.Fatal(err)
	}

	family, err := st.ChatByLiveJID(ctx, "999@g.us")
	if err != nil {
		t.Fatal(err)
	}
	if family.ID != "fb:live:group:999@g.us" {
		t.Fatalf("live group did not stay separate: %+v", family)
	}
	archive, err := st.Chat(ctx, "fb:archive:family")
	if err != nil {
		t.Fatal(err)
	}
	if archive.LiveJID != "" {
		t.Fatalf("archive group was linked by display name: %+v", archive)
	}
	work, err := st.ChatByLiveJID(ctx, "888@g.us")
	if err != nil {
		t.Fatal(err)
	}
	if work.ID != "fb:live:group:888@g.us" || work.Kind != "group" || work.Name != "Work" {
		t.Fatalf("live group: %+v", work)
	}
	unnamed, err := st.ChatByLiveJID(ctx, "777@g.us")
	if err != nil {
		t.Fatal(err)
	}
	if unnamed.Name != "Group: Ana, Ion" {
		t.Fatalf("unnamed group: %+v", unnamed)
	}
	participants, err := st.ChatParticipants(ctx, family.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(participants) != 3 {
		t.Fatalf("family participants: %+v", participants)
	}
	participants, err = st.ChatParticipants(ctx, work.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(participants) != 2 {
		t.Fatalf("work participants: %+v", participants)
	}

	if _, err = syncer.Send(ctx, family.ID, "salut grup"); err != nil {
		t.Fatal(err)
	}
	if sender.jid != "999@g.us" || sender.text != "salut grup" {
		t.Fatalf("group send destination: %+v", sender)
	}
	msgs, err := st.Messages(ctx, store.MessageRange{ChatID: family.ID, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || !msgs[0].FromMe || msgs[0].Text != "salut grup" {
		t.Fatalf("sent group message: %+v", msgs)
	}

	sender.id = "out-work"
	if _, err = syncer.Send(ctx, work.ID, "buna"); err != nil {
		t.Fatal(err)
	}
	if sender.jid != "888@g.us" {
		t.Fatalf("live group send destination: %+v", sender)
	}
}

func TestSyncerGroupMessageUsesGroupInfo(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{
		ID: "fb:archive:family", Kind: "group", Name: "Family", LastActivity: 100, LastRead: 100,
	}); err != nil {
		t.Fatal(err)
	}
	groups := &fakeGroups{groups: []LiveGroup{{
		JID: "999@g.us", Name: "Family", Participants: []store.Contact{
			{ID: "fbp:222", Name: "Ana", Kind: "contact"},
		},
	}}}
	syncer := NewSyncer(ctx, st, 111, "Me", nil, groups, zerolog.Nop())
	syncer.HandleEvent(groupEvent("999", "222", false, "Ana", "salut", "g1"))

	chat, err := st.ChatByLiveJID(ctx, "999@g.us")
	if err != nil {
		t.Fatal(err)
	}
	if chat.ID != "fb:live:group:999@g.us" {
		t.Fatalf("group info did not create a separate live chat: %+v", chat)
	}
	archive, err := st.Chat(ctx, "fb:archive:family")
	if err != nil {
		t.Fatal(err)
	}
	if archive.LiveJID != "" {
		t.Fatalf("group info linked the archive chat by name: %+v", archive)
	}
	msgs, err := st.Messages(ctx, store.MessageRange{ChatID: chat.ID, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || msgs[0].Text != "salut" {
		t.Fatalf("group info messages: %+v", msgs)
	}
}

func TestSyncerGroupPlaceholderLearnsSenderName(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{
		ID: "fb:live:group:999@g.us", Kind: "group", Name: "Group 999",
		LiveJID: "999@g.us", LastActivity: 100, LastRead: 100,
	}); err != nil {
		t.Fatal(err)
	}
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	syncer.HandleEvent(groupEvent("999", "222", false, "Ana", "salut", "g1"))
	chat, err := st.ChatByLiveJID(ctx, "999@g.us")
	if err != nil {
		t.Fatal(err)
	}
	if chat.Name != "Group: Ana" {
		t.Fatalf("placeholder group name: %+v", chat)
	}
}

func appEvent(chatUser, senderUser string, fromMe bool, pushName string, app *waConsumerApplication.ConsumerApplication, id string, ts int64) *events.FBMessage {
	return &events.FBMessage{
		Info: waTypes.MessageInfo{
			MessageSource: waTypes.MessageSource{
				Chat:     waTypes.JID{User: chatUser, Server: waTypes.MessengerServer},
				Sender:   waTypes.JID{User: senderUser, Server: waTypes.MessengerServer},
				IsFromMe: fromMe,
			},
			ID:        waTypes.MessageID(id),
			Timestamp: time.UnixMilli(ts),
			PushName:  pushName,
		},
		Message: app,
	}
}

func contentApp(content *waConsumerApplication.ConsumerApplication_Content) *waConsumerApplication.ConsumerApplication {
	return &waConsumerApplication.ConsumerApplication{
		Payload: &waConsumerApplication.ConsumerApplication_Payload{
			Payload: &waConsumerApplication.ConsumerApplication_Payload_Content{Content: content},
		},
	}
}

func reactionApp(target, emoji string) *waConsumerApplication.ConsumerApplication {
	return contentApp(&waConsumerApplication.ConsumerApplication_Content{
		Content: &waConsumerApplication.ConsumerApplication_Content_ReactionMessage{
			ReactionMessage: &waConsumerApplication.ConsumerApplication_ReactionMessage{
				Key:  &waCommon.MessageKey{ID: proto.String(target)},
				Text: proto.String(emoji),
			},
		},
	})
}

func editApp(target, text string, ts int64) *waConsumerApplication.ConsumerApplication {
	return contentApp(&waConsumerApplication.ConsumerApplication_Content{
		Content: &waConsumerApplication.ConsumerApplication_Content_EditMessage{
			EditMessage: &waConsumerApplication.ConsumerApplication_EditMessage{
				Key:         &waCommon.MessageKey{ID: proto.String(target)},
				Message:     &waCommon.MessageText{Text: proto.String(text)},
				TimestampMS: proto.Int64(ts),
			},
		},
	})
}

func revokeApp(target string) *waConsumerApplication.ConsumerApplication {
	return &waConsumerApplication.ConsumerApplication{
		Payload: &waConsumerApplication.ConsumerApplication_Payload{
			Payload: &waConsumerApplication.ConsumerApplication_Payload_ApplicationData{
				ApplicationData: &waConsumerApplication.ConsumerApplication_ApplicationData{
					ApplicationContent: &waConsumerApplication.ConsumerApplication_ApplicationData_Revoke{
						Revoke: &waConsumerApplication.ConsumerApplication_RevokeMessage{
							Key: &waCommon.MessageKey{ID: proto.String(target)},
						},
					},
				},
			},
		},
	}
}

func TestSyncerHandlesReactionEditAndRevoke(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:live:222", Kind: "individual", Name: "Ana", FBThreadKey: 222}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertMessages(ctx, []store.Message{{ChatID: "fb:live:222", ID: "m1", SenderID: "fbp:222", TS: 1000, Text: "original", Kind: "text"}}); err != nil {
		t.Fatal(err)
	}
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())

	syncer.HandleEvent(appEvent("222", "222", false, "Ana", reactionApp("m1", "😍"), "r1", 2000))
	reactions, err := st.ReactionsForMessages(ctx, "fb:live:222", []string{"m1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(reactions["m1"]) != 1 || reactions["m1"][0].Emoji != "😍" || reactions["m1"][0].SenderID != "fbp:222" {
		t.Fatalf("stored reaction: %+v", reactions)
	}
	syncer.HandleEvent(appEvent("222", "222", false, "Ana", reactionApp("m1", ""), "r2", 2100))
	reactions, err = st.ReactionsForMessages(ctx, "fb:live:222", []string{"m1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(reactions["m1"]) != 0 {
		t.Fatalf("reaction removal: %+v", reactions)
	}

	syncer.HandleEvent(appEvent("222", "222", false, "Ana", editApp("m1", "editat", 2200), "e1", 2200))
	msg, err := st.Message(ctx, "fb:live:222", "m1")
	if err != nil {
		t.Fatal(err)
	}
	if msg.Text != "editat" || msg.EditedTS != 2200 {
		t.Fatalf("edited: %+v", msg)
	}

	syncer.HandleEvent(appEvent("222", "222", false, "Ana", revokeApp("m1"), "x1", 2300))
	msg, err = st.Message(ctx, "fb:live:222", "m1")
	if err != nil {
		t.Fatal(err)
	}
	if msg.Kind != "unsent" || msg.Text != "" || msg.EditedTS != 2300 {
		t.Fatalf("revoked: %+v", msg)
	}
}

func TestSyncerRevisesArchiveMessageAfterLiveSplit(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:archive:ana", Kind: "individual", Name: "Ana"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertMessages(ctx, []store.Message{
		{ChatID: "fb:archive:ana", ID: "m1", SenderID: "fbp:222", TS: 1000, Text: "original", Kind: "text"},
		{ChatID: "fb:archive:ana", ID: "foreign", SenderID: "p:ana", TS: 1001, Text: "not live", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:live:222", Kind: "individual", Name: "Ana", FBThreadKey: 222}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:archive:other", Kind: "individual", Name: "Other"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertMessages(ctx, []store.Message{{ChatID: "fb:archive:other", ID: "other-target", SenderID: "p:other", TS: 900, Text: "other", Kind: "text"}}); err != nil {
		t.Fatal(err)
	}
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())

	syncer.HandleEvent(appEvent("222", "222", false, "Ana", reactionApp("m1", "😍"), "r1", 2000))
	reactions, err := st.ReactionsForMessages(ctx, "fb:archive:ana", []string{"m1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(reactions["m1"]) != 1 || reactions["m1"][0].Emoji != "😍" {
		t.Fatalf("reaction did not follow the archive message: %+v", reactions)
	}

	syncer.HandleEvent(appEvent("222", "222", false, "Ana", editApp("m1", "editat", 2200), "e1", 2200))
	msg, err := st.Message(ctx, "fb:archive:ana", "m1")
	if err != nil {
		t.Fatal(err)
	}
	if msg.Text != "editat" || msg.EditedTS != 2200 {
		t.Fatalf("edit did not follow the archive message: %+v", msg)
	}

	syncer.HandleEvent(appEvent("222", "222", false, "Ana", revokeApp("m1"), "x1", 2300))
	msg, err = st.Message(ctx, "fb:archive:ana", "m1")
	if err != nil {
		t.Fatal(err)
	}
	if msg.Kind != "unsent" || msg.Text != "" || msg.EditedTS != 2300 {
		t.Fatalf("revoke did not follow the archive message: %+v", msg)
	}

	syncer.HandleEvent(appEvent("222", "222", false, "Ana", reactionApp("other-target", "😍"), "r2", 2350))
	otherReactions, err := st.ReactionsForMessages(ctx, "fb:archive:other", []string{"other-target"})
	if err != nil {
		t.Fatal(err)
	}
	if len(otherReactions["other-target"]) != 0 {
		t.Fatalf("reaction crossed into a conversation without the sender: %+v", otherReactions)
	}

	syncer.HandleEvent(appEvent("222", "222", false, "Ana", editApp("foreign", "changed", 2400), "e2", 2400))
	foreign, err := st.Message(ctx, "fb:archive:ana", "foreign")
	if err != nil {
		t.Fatal(err)
	}
	if foreign.Text != "not live" || foreign.EditedTS != 0 {
		t.Fatalf("edit crossed to a message by another identity: %+v", foreign)
	}
}

func TestSyncerRemovesArchivedReactionWhenItIsTheOnlyPresence(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:archive:ana", Kind: "individual", Name: "Ana"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertMessages(ctx, []store.Message{{ChatID: "fb:archive:ana", ID: "m1", SenderID: "p:ana", TS: 1000, Text: "original", Kind: "text"}}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertReaction(ctx, store.Reaction{ChatID: "fb:archive:ana", MessageID: "m1", SenderID: "fbp:222", Emoji: "😍", TS: 1500}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:live:222", Kind: "individual", Name: "Ana", FBThreadKey: 222}); err != nil {
		t.Fatal(err)
	}
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())

	syncer.HandleEvent(appEvent("222", "222", false, "Ana", reactionApp("m1", ""), "r1", 2000))
	reactions, err := st.ReactionsForMessages(ctx, "fb:archive:ana", []string{"m1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(reactions["m1"]) != 0 {
		t.Fatalf("archived reaction survived its removal: %+v", reactions)
	}
}

func TestSyncerAppliesOwnReadReceipt(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:live:222", Kind: "individual", Name: "Ana", FBThreadKey: 222}); err != nil {
		t.Fatal(err)
	}
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	ts := time.UnixMilli(3000)
	syncer.HandleEvent(&events.Receipt{
		MessageSource: waTypes.MessageSource{
			Chat:     waTypes.JID{User: "222", Server: waTypes.MessengerServer},
			Sender:   waTypes.JID{User: "111", Server: waTypes.MessengerServer},
			IsFromMe: true,
		},
		Timestamp: ts,
		Type:      waTypes.ReceiptTypeReadSelf,
	})
	chat, err := st.Chat(ctx, "fb:live:222")
	if err != nil {
		t.Fatal(err)
	}
	if chat.LastRead != 3000 {
		t.Fatalf("last read: %+v", chat)
	}
	// A receipt from the other person says they read us, not that we read them.
	syncer.HandleEvent(&events.Receipt{
		MessageSource: waTypes.MessageSource{
			Chat:   waTypes.JID{User: "222", Server: waTypes.MessengerServer},
			Sender: waTypes.JID{User: "222", Server: waTypes.MessengerServer},
		},
		Timestamp: time.UnixMilli(4000),
		Type:      waTypes.ReceiptTypeRead,
	})
	chat, err = st.Chat(ctx, "fb:live:222")
	if err != nil {
		t.Fatal(err)
	}
	if chat.LastRead != 3000 {
		t.Fatalf("foreign receipt changed the read state: %+v", chat)
	}
}

func TestSyncerDoesNotLinkGroupByParticipantNames(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:archive:family", Kind: "group", Name: "Family", LastActivity: 100, LastRead: 100}); err != nil {
		t.Fatal(err)
	}
	for _, contact := range []store.Contact{{ID: "p:ana", Name: "Ana"}, {ID: "p:ion", Name: "Ion"}, {ID: "p:me", Name: "Me"}} {
		if err := st.UpsertContact(ctx, contact.ID, contact.Name); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.UpsertParticipants(ctx, "fb:archive:family", []store.Contact{
		{ID: "p:ana", Name: "Ana", Kind: "contact"},
		{ID: "p:ion", Name: "Ion", Kind: "contact"},
		{ID: "p:me", Name: "Me", Kind: "contact"},
	}); err != nil {
		t.Fatal(err)
	}
	groups := &fakeGroups{groups: []LiveGroup{{
		JID: "999@g.us", Name: "Family Chat",
		Participants: []store.Contact{
			{ID: "fbp:222", Name: "Ana", Kind: "contact"},
			{ID: "fbp:333", Name: "Ion", Kind: "contact"},
		},
	}}}
	syncer := NewSyncer(ctx, st, 111, "Me", nil, groups, zerolog.Nop())
	if err := syncer.SyncGroups(ctx); err != nil {
		t.Fatal(err)
	}
	chat, err := st.ChatByLiveJID(ctx, "999@g.us")
	if err != nil {
		t.Fatal(err)
	}
	if chat.ID != "fb:live:group:999@g.us" {
		t.Fatalf("participant names did not create a separate live group: %+v", chat)
	}
	archive, err := st.Chat(ctx, "fb:archive:family")
	if err != nil {
		t.Fatal(err)
	}
	if archive.LiveJID != "" {
		t.Fatalf("participant names linked the archive group: %+v", archive)
	}
}

func TestSyncerGroupNameFromContacts(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertContact(ctx, "fbp:222", "Ana"); err != nil {
		t.Fatal(err)
	}
	groups := &fakeGroups{groups: []LiveGroup{{
		JID: "777@g.us",
		Participants: []store.Contact{
			{ID: "fbp:222", Name: "222", Kind: "contact"},
			{ID: "fbp:333", Name: "Ion", Kind: "contact"},
		},
	}}}
	syncer := NewSyncer(ctx, st, 111, "Me", nil, groups, zerolog.Nop())
	if err := syncer.SyncGroups(ctx); err != nil {
		t.Fatal(err)
	}
	chat, err := st.ChatByLiveJID(ctx, "777@g.us")
	if err != nil {
		t.Fatal(err)
	}
	if chat.Name != "Group: Ana, Ion" {
		t.Fatalf("derived group name: %+v", chat)
	}
}

type fakeMedia struct {
	data []byte
	mime string
	kind string
	err  error
}

func (f *fakeMedia) DownloadMedia(ctx context.Context, evt *events.FBMessage) ([]*Media, error) {
	if f.err != nil {
		return nil, f.err
	}
	return []*Media{{Data: f.data, Mime: f.mime, Kind: f.kind}}, nil
}

func TestSyncerDownloadsMedia(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:live:222", Kind: "individual", Name: "Ana", FBThreadKey: 222}); err != nil {
		t.Fatal(err)
	}
	data := []byte("not-a-real-jpeg")
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	syncer.SetMedia(&fakeMedia{data: data, mime: "image/jpeg", kind: "image"}, t.TempDir())
	app := contentApp(&waConsumerApplication.ConsumerApplication_Content{
		Content: &waConsumerApplication.ConsumerApplication_Content_ImageMessage{
			ImageMessage: &waConsumerApplication.ConsumerApplication_ImageMessage{},
		},
	})
	syncer.HandleEvent(appEvent("222", "222", false, "Ana", app, "m1", 1000))

	var attachment *store.Attachment
	for i := 0; i < 40; i++ {
		attachment, _ = st.Attachment(ctx, "fb:live:222", "m1")
		if attachment != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if attachment == nil {
		t.Fatal("attachment was not stored")
	}
	if attachment.Mime != "image/jpeg" || attachment.Kind != "image" || attachment.Size != int64(len(data)) {
		t.Fatalf("attachment: %+v", attachment)
	}
	got, err := os.ReadFile(attachment.Path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(data) {
		t.Fatalf("media file contents: %q", got)
	}
	msg, err := st.Message(ctx, "fb:live:222", "m1")
	if err != nil {
		t.Fatal(err)
	}
	if msg.Kind != "media" {
		t.Fatalf("media message: %+v", msg)
	}
}

func TestSyncerMarksReadLive(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:live:222", Kind: "individual", Name: "Ana", FBThreadKey: 222}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertMessages(ctx, []store.Message{{ChatID: "fb:live:222", ID: "7600000000000000001", SenderID: "fbp:222", TS: 1000, Text: "salut", Kind: "text"}}); err != nil {
		t.Fatal(err)
	}
	sender := &fakeSender{ready: true}
	syncer := NewSyncer(ctx, st, 111, "Me", sender, nil, zerolog.Nop())
	if sent, err := syncer.MarkRead(ctx, "fb:live:222", 1000); err != nil || !sent {
		t.Fatalf("direct receipt: %v, %v", sent, err)
	}
	if len(sender.readIDs) != 1 || sender.readIDs[0] != "7600000000000000001" || sender.readTS != 1000 {
		t.Fatalf("direct receipt: %#v", sender)
	}
	if sender.readChat != "222@msgr" || sender.readSender != "222@msgr" {
		t.Fatalf("direct receipt jids: %#v", sender)
	}

	if err := st.UpsertChat(ctx, store.Chat{ID: "fb:live:group:999@g.us", Kind: "group", Name: "Family", LiveJID: "999@g.us"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertMessages(ctx, []store.Message{{ChatID: "fb:live:group:999@g.us", ID: "7600000000000000002", SenderID: "fbp:333", TS: 2000, Text: "grup", Kind: "text"}}); err != nil {
		t.Fatal(err)
	}
	if sent, err := syncer.MarkRead(ctx, "fb:live:group:999@g.us", 2000); err != nil || !sent {
		t.Fatalf("group receipt: %v, %v", sent, err)
	}
	if sender.readChat != "999@g.us" || sender.readSender != "333@msgr" || len(sender.readIDs) != 1 {
		t.Fatalf("group receipt: %#v", sender)
	}
	if sent, err := syncer.MarkRead(ctx, "fb:live:222", 1000); err != nil || !sent {
		t.Fatalf("repeated receipt: %v, %v", sent, err)
	}
}

func TestReconnectBackoffCaps(t *testing.T) {
	if got := nextDelay(time.Second, 30*time.Second); got != 2*time.Second {
		t.Fatalf("backoff: %s", got)
	}
	if got := nextDelay(20*time.Second, 30*time.Second); got != 30*time.Second {
		t.Fatalf("cap: %s", got)
	}
	if got := nextDelay(30*time.Second, 30*time.Second); got != 30*time.Second {
		t.Fatalf("stay capped: %s", got)
	}
}

func TestSyncerReconnectsAfterDrop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	st := testStore(t)
	sender := &fakeSender{}
	dialed := make(chan int, 8)
	dialer := &fakeDialer{sender: sender, failUntil: 2, dialed: dialed}
	syncer := NewSyncer(ctx, st, 111, "Me", sender, nil, zerolog.Nop())
	syncer.SetDialer(dialer)
	syncer.reconnectInitial = 5 * time.Millisecond
	syncer.reconnectMax = 15 * time.Millisecond

	before := time.Now().Add(-time.Millisecond)
	syncer.HandleEvent(&events.Disconnected{})
	connected, expired, since := syncer.LiveStatus()
	if connected || expired || since.Before(before) {
		t.Fatalf("after drop: connected=%v expired=%v since=%s", connected, expired, since)
	}

	deadline := time.After(2 * time.Second)
	var calls int
	for calls < 3 {
		select {
		case calls = <-dialed:
		case <-deadline:
			t.Fatalf("timed out after %d dials", calls)
		}
	}
	if !sender.Ready() {
		t.Fatal("sender not ready after a successful dial")
	}
	syncer.HandleEvent(&events.Connected{})
	connected, expired, since = syncer.LiveStatus()
	if !connected || expired || since.Before(before) {
		t.Fatalf("after connect: connected=%v expired=%v since=%s", connected, expired, since)
	}
	select {
	case n := <-dialed:
		t.Fatalf("dialed again after connect: %d", n)
	case <-time.After(40 * time.Millisecond):
	}
}

func TestSyncerConnectedCancelsReconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	st := testStore(t)
	dialer := &fakeDialer{}
	syncer := NewSyncer(ctx, st, 111, "Me", &fakeSender{}, nil, zerolog.Nop())
	syncer.SetDialer(dialer)
	syncer.reconnectInitial = 150 * time.Millisecond
	syncer.HandleEvent(&events.Disconnected{})
	syncer.HandleEvent(&events.Connected{})
	time.Sleep(200 * time.Millisecond)
	if dialer.Calls() != 0 {
		t.Fatalf("dialed after connect: %d", dialer.Calls())
	}
	connected, expired, since := syncer.LiveStatus()
	if !connected || expired || since.IsZero() {
		t.Fatalf("status: connected=%v expired=%v since=%s", connected, expired, since)
	}
}

func TestSyncerStopsReconnectWhenExpired(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	release := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		select {
		case <-release:
		default:
			close(release)
		}
	})
	st := testStore(t)
	entered := make(chan struct{})
	dialer := &blockingDialer{entered: entered, release: release}
	syncer := NewSyncer(ctx, st, 111, "Me", &fakeSender{}, nil, zerolog.Nop())
	syncer.SetDialer(dialer)
	syncer.reconnectInitial = time.Millisecond
	syncer.HandleEvent(&events.Disconnected{})
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("reconnect did not start")
	}
	syncer.HandleEvent(&events.LoggedOut{Reason: events.ConnectFailureLoggedOut})
	close(release)
	connected, expired, since := syncer.LiveStatus()
	if connected || !expired || since.IsZero() {
		t.Fatalf("status: connected=%v expired=%v since=%s", connected, expired, since)
	}
	time.Sleep(30 * time.Millisecond)
	if dialer.Calls() != 1 {
		t.Fatalf("dials after expiry: %d", dialer.Calls())
	}
	if _, err := syncer.Send(ctx, "missing", "salut"); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("send after expiry: %v", err)
	}
}

func TestSyncerExpiresWhenDeviceDeleted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	st := testStore(t)
	dialed := make(chan int, 4)
	dialer := &fakeDialer{err: waStore.ErrDeviceDeleted, dialed: dialed}
	syncer := NewSyncer(ctx, st, 111, "Me", &fakeSender{}, nil, zerolog.Nop())
	syncer.SetDialer(dialer)
	syncer.reconnectInitial = time.Millisecond
	syncer.HandleEvent(&events.Disconnected{})
	select {
	case <-dialed:
	case <-time.After(time.Second):
		t.Fatal("reconnect did not dial")
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		_, expired, _ := syncer.LiveStatus()
		if expired {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	connected, expired, since := syncer.LiveStatus()
	if connected || !expired || since.IsZero() {
		t.Fatalf("status: connected=%v expired=%v since=%s", connected, expired, since)
	}
	time.Sleep(30 * time.Millisecond)
	if dialer.Calls() != 1 {
		t.Fatalf("dials after the device was removed: %d", dialer.Calls())
	}
}

func TestSyncerMarksPermanentDisconnectExpired(t *testing.T) {
	cases := []any{
		&events.LoggedOut{Reason: events.ConnectFailureLoggedOut},
		&events.ClientOutdated{},
		&events.TemporaryBan{Code: events.TempBanSentTooManySameMessage},
		&events.CATRefreshError{Error: errors.New("cat")},
		&events.ConnectFailure{Reason: events.ConnectFailureBadUserAgent},
	}
	for _, evt := range cases {
		ctx, cancel := context.WithCancel(context.Background())
		st := testStore(t)
		dialer := &fakeDialer{}
		syncer := NewSyncer(ctx, st, 111, "Me", &fakeSender{}, nil, zerolog.Nop())
		syncer.SetDialer(dialer)
		syncer.reconnectInitial = time.Millisecond
		syncer.HandleEvent(evt)
		connected, expired, since := syncer.LiveStatus()
		if connected || !expired || since.IsZero() {
			t.Errorf("%T: connected=%v expired=%v since=%s", evt, connected, expired, since)
		}
		time.Sleep(20 * time.Millisecond)
		if dialer.Calls() != 0 {
			t.Errorf("%T: dialed %d times", evt, dialer.Calls())
		}
		cancel()
	}
}

func TestSyncerReplacedStreamReconnectsBounded(t *testing.T) {
	t.Run("stream replaced", func(t *testing.T) {
		assertBoundedReplacement(t, false, &events.StreamReplaced{})
	})
	t.Run("logged out after connect", func(t *testing.T) {
		assertBoundedReplacement(t, true, &events.LoggedOut{Reason: events.ConnectFailureLoggedOut})
	})
}

func assertBoundedReplacement(t *testing.T, connectFirst bool, evt any) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	path := filepath.Join(t.TempDir(), statusFileName)
	dialer := &fakeDialer{err: errors.New("still replaced")}
	syncer := NewSyncer(ctx, nil, 111, "Me", &fakeSender{}, nil, zerolog.Nop())
	syncer.SetDialer(dialer)
	syncer.SetStatusTracker(NewStatusTracker(path))
	syncer.reconnectInitial = time.Millisecond
	syncer.reconnectMax = time.Millisecond
	if connectFirst {
		syncer.HandleEvent(&events.Connected{})
	}
	syncer.HandleEvent(evt)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && dialer.Calls() < replacedReconnectLimit {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(40 * time.Millisecond)
	if dialer.Calls() != replacedReconnectLimit {
		t.Fatalf("dials: %d", dialer.Calls())
	}
	connected, expired, since := syncer.LiveStatus()
	if connected || expired || since.IsZero() {
		t.Fatalf("status: connected=%v expired=%v since=%s", connected, expired, since)
	}
	snap, err := ReadStatus(path)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Expired || snap.State != StatusDisconnected || snap.Detail != replacedByAnother || snap.PID != os.Getpid() {
		t.Fatalf("file: %+v", snap)
	}
	syncer.HandleEvent(evt)
	time.Sleep(40 * time.Millisecond)
	if dialer.Calls() != replacedReconnectLimit {
		t.Fatalf("dials after giving up: %d", dialer.Calls())
	}
}

func TestE2EEReconnectRequiresClient(t *testing.T) {
	if err := (&E2EE{}).Reconnect(); err == nil {
		t.Fatal("nil client reconnected")
	}
	var client *E2EE
	if err := client.Reconnect(); err == nil {
		t.Fatal("nil receiver reconnected")
	}
}

type fakeDialer struct {
	mu        sync.Mutex
	calls     int
	failUntil int
	err       error
	sender    *fakeSender
	dialed    chan int
}

func (f *fakeDialer) Reconnect() error {
	f.mu.Lock()
	f.calls++
	n := f.calls
	failUntil := f.failUntil
	err := f.err
	sender := f.sender
	f.mu.Unlock()
	if err == nil && n > failUntil && sender != nil {
		sender.ready = true
	}
	if f.dialed != nil {
		f.dialed <- n
	}
	if err != nil {
		return err
	}
	if n <= failUntil {
		return errors.New("dial failed")
	}
	return nil
}

func (f *fakeDialer) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type blockingDialer struct {
	mu      sync.Mutex
	calls   int
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (d *blockingDialer) Reconnect() error {
	d.mu.Lock()
	d.calls++
	d.mu.Unlock()
	d.once.Do(func() { close(d.entered) })
	<-d.release
	return errors.New("dial failed")
}

func (d *blockingDialer) Calls() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

func TestHistoricalSaveAfterLinkRequiresExistingChat(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	st.EnableWebhook([]string{store.WebhookMessageReceived})
	s := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	s.AnnounceFrom(2000)
	saved := 0
	s.SetMessageSavedHook(func() { saved++ })
	for _, chat := range []store.Chat{
		{ID: "archive", Kind: "individual"},
		{ID: "fb:live:222", Kind: "individual", FBThreadKey: 222},
	} {
		if err := st.UpsertChat(ctx, chat); err != nil {
			t.Fatal(err)
		}
	}
	msgs := []store.Message{{ChatID: "fb:live:222", ID: "first", SenderID: "fbp:222", TS: 1000, Kind: "text", Text: "history"}}
	if err := s.saveReceived(ctx, msgs); err != nil {
		t.Fatal(err)
	}
	if _, pending, err := st.WebhookNextDue(ctx); err != nil || pending || saved != 1 {
		t.Fatalf("historical save: webhook pending=%v, notifications=%d, err=%v", pending, saved, err)
	}
	if _, err := st.LinkChat(ctx, "archive", "fb:live:222"); err != nil {
		t.Fatal(err)
	}
	msgs[0].ID = "late"
	if err := s.saveReceived(ctx, msgs); !errors.Is(err, store.ErrNotFound) || saved != 1 {
		t.Fatalf("stale live id: notifications=%d, err=%v", saved, err)
	}
}

func TestSyncerRefusesAmbiguousGroupReceipts(t *testing.T) {
	for _, tc := range []struct {
		name, destination, author string
	}{
		{"thread key alone", "", "fbp:222"},
		{"direct address", "999@msgr", "fbp:222"},
		{"unidentified author", "999@g.us", "p:ana"},
		{"invalid author", "999@g.us", "fbp:unknown"},
		{"missing author mapped to self", "999@g.us", "fbp:111"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, st := context.Background(), testStore(t)
			const id = "fb:live:thread:999"
			if err := st.UpsertChat(ctx, store.Chat{ID: id, Kind: "group", FBThreadKey: 999, LiveJID: tc.destination}); err != nil {
				t.Fatal(err)
			}
			if err := st.UpsertMessages(ctx, []store.Message{
				{ChatID: id, ID: "7600000000000000001", SenderID: tc.author, TS: 900, Kind: "text"},
				{ChatID: id, ID: "7600000000000000002", SenderID: "fbp:444", TS: 1000, Kind: "text"},
			}); err != nil {
				t.Fatal(err)
			}
			sender := &fakeSender{ready: true}
			syncer := NewSyncer(ctx, st, 111, "Me", sender, nil, zerolog.Nop())
			sent, err := syncer.MarkRead(ctx, id, 1000)
			if sent || err == nil || sender.readChat != "" {
				t.Fatalf("ambiguous receipt: sent=%v err=%v destination=%q sender=%q", sent, err, sender.readChat, sender.readSender)
			}
		})
	}
}
