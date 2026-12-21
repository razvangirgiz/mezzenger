package live

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

const testGroupKey = 1000000000000001

func groupThread(key int64, kind table.ThreadType, name string, activity, read int64, snippet string) *table.LSDeleteThenInsertThread {
	return &table.LSDeleteThenInsertThread{
		ThreadKey: key, ThreadType: kind, ThreadName: name,
		LastActivityTimestampMs: activity, LastReadWatermarkTimestampMs: read, Snippet: snippet,
	}
}

func groupMessages(t *testing.T, st *store.Store, chatID string) []store.Message {
	t.Helper()
	msgs, err := st.Messages(context.Background(), store.MessageRange{ChatID: chatID, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	return msgs
}

// A plain Messenger group (thread type GROUP_THREAD) never reaches the
// encrypted socket. Its messages arrive in Lightspeed tables and must land in
// the chat the group sync created for "<key>@g.us".
func TestInboxGroupMessagesJoinTheSyncedGroup(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	jid := "1000000000000001@g.us"
	syncer := NewSyncer(ctx, st, 111, "Me", nil, &fakeGroups{groups: []LiveGroup{{
		JID: jid, Name: "Weekend Hikers 2026",
		Participants: []store.Contact{{ID: "fbp:222", Name: "Iris Vale"}, {ID: "fbp:333", Name: "Nora Field"}},
	}}}, zerolog.Nop())
	if err := syncer.SyncGroups(ctx); err != nil {
		t.Fatal(err)
	}
	chatID := groupChatID(jid)
	tbl := &table.LSTable{
		LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{
			groupThread(testGroupKey, table.GROUP_THREAD, "Weekend Hikers 2026", 5000, 3000, "Nora Field added Ivy"),
		},
		LSInsertMessage: []*table.LSInsertMessage{
			{ThreadKey: testGroupKey, MessageId: "mid.$admin", SenderId: 111, TimestampMs: 2000, Text: "You named the group", IsAdminMessage: true},
			{ThreadKey: testGroupKey, MessageId: "mid.$hello", SenderId: 111, TimestampMs: 2500, Text: "Hello everyone, you can start adding"},
			{ThreadKey: testGroupKey, MessageId: "mid.$old", SenderId: 222, TimestampMs: 2800, Text: "Thanks"},
			{ThreadKey: testGroupKey, MessageId: "mid.$unsent", SenderId: 222, TimestampMs: 3500, IsUnsent: true},
		},
		LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: testGroupKey, MinTimestampMs: 4000, MaxTimestampMs: 4000}},
		LSUpsertMessage: []*table.LSUpsertMessage{
			{ThreadKey: testGroupKey, MessageId: "mid.$pickup", SenderId: 333, TimestampMs: 4000, Text: "Can you pick up 2 cats from Leeds?"},
		},
	}
	for i := 0; i < 2; i++ { // the second pass must not store anything twice
		if err := syncer.ApplyTable(ctx, tbl); err != nil {
			t.Fatal(err)
		}
	}
	msgs := groupMessages(t, st, chatID)
	type want struct {
		id, sender, kind string
		fromMe           bool
	}
	wants := []want{
		{"mid.$admin", "", "system", false},
		{"mid.$hello", "fbp:111", "text", true},
		{"mid.$old", "fbp:222", "text", false},
		{"mid.$pickup", "fbp:333", "text", false},
	}
	if len(msgs) != len(wants) {
		t.Fatalf("messages: %+v", msgs)
	}
	for i, w := range wants {
		m := msgs[i]
		if m.ID != w.id || m.SenderID != w.sender || m.Kind != w.kind || m.FromMe != w.fromMe || m.Intent == "" {
			t.Errorf("message %d = %+v, want %+v", i, m, w)
		}
	}
	chat, err := st.Chat(ctx, chatID)
	if err != nil {
		t.Fatal(err)
	}
	// Read on another device up to 3000: only the 4000 message from someone
	// else is unread.
	if chat.FBThreadKey != testGroupKey || chat.LastActivity != 5000 || chat.LastRead != 3000 || chat.UnreadMessages != 1 {
		t.Fatalf("chat = %+v", chat)
	}
	if chat.Snippet != "Nora Field added Ivy" {
		t.Fatalf("snippet = %q", chat.Snippet)
	}
	unread, err := st.UnreadChats(ctx, 10)
	if err != nil || len(unread) != 1 || unread[0].ID != chatID {
		t.Fatalf("unread chats = %+v, %v", unread, err)
	}
	all, err := st.ListChats(ctx, "all", "", store.ChatCursor{}, 50)
	if err != nil || len(all) != 1 {
		t.Fatalf("expected one chat, no twin fb:live:thread chat: %+v, %v", all, err)
	}
}

// A group created minutes ago is in the inbox table before any message is
// stored. It must exist and sort by its real activity, not by 0.
func TestInboxThreadRowsSetGroupActivity(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name      string
		rows      []*table.LSDeleteThenInsertThread
		wantChat  string
		wantAct   int64
		wantSnip  string
		wantName  string
		wantGroup bool
	}{
		{
			name:     "new group is created",
			rows:     []*table.LSDeleteThenInsertThread{groupThread(42, table.GROUP_THREAD, "Weekend Hikers North", 9000, 0, "You added Theo")},
			wantChat: "fb:live:group:42@g.us", wantAct: 9000, wantSnip: "You added Theo", wantName: "Weekend Hikers North", wantGroup: true,
		},
		{
			name: "activity never moves back and an older snippet is ignored",
			rows: []*table.LSDeleteThenInsertThread{
				groupThread(42, table.GROUP_THREAD, "Trip", 9000, 0, "newest"),
				groupThread(42, table.GROUP_THREAD, "Trip", 4000, 0, "older"),
			},
			wantChat: "fb:live:group:42@g.us", wantAct: 9000, wantSnip: "newest", wantName: "Trip", wantGroup: true,
		},
		{
			name: "encrypted group is left to the encrypted socket",
			rows: []*table.LSDeleteThenInsertThread{groupThread(42, table.ENCRYPTED_OVER_WA_GROUP, "Secret", 9000, 0, "x")},
		},
		{
			name: "one-to-one thread creates nothing",
			rows: []*table.LSDeleteThenInsertThread{groupThread(555, table.ONE_TO_ONE, "Ana", 9000, 0, "hi")},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := testStore(t)
			syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
			for _, row := range tc.rows {
				if err := syncer.ApplyTable(ctx, &table.LSTable{LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{row}}); err != nil {
					t.Fatal(err)
				}
			}
			chats, err := st.ListChats(ctx, "groups", "", store.ChatCursor{}, 50)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.wantGroup {
				// The roster pass may store an encrypted group by name; its
				// activity is the encrypted socket's business.
				all, _ := st.ListChats(ctx, "all", "", store.ChatCursor{}, 50)
				for _, c := range all {
					if c.LastActivity != 0 || c.Snippet != "" || c.Kind != "group" {
						t.Fatalf("thread row was applied: %+v", c)
					}
				}
				return
			}
			if len(chats) != 1 {
				t.Fatalf("groups = %+v", chats)
			}
			c := chats[0]
			if c.ID != tc.wantChat || c.Kind != "group" || c.LastActivity != tc.wantAct || c.Snippet != tc.wantSnip || c.Name != tc.wantName || c.FBThreadKey != 42 {
				t.Fatalf("chat = %+v", c)
			}
		})
	}
}

// A realtime message often comes without a thread row. The group is then
// recognised by its stored "<key>@g.us" chat, which gets the thread key.
func TestInboxGroupMessageWithoutThreadRow(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	jid := "4242@g.us"
	if err := st.UpsertChat(ctx, store.Chat{ID: groupChatID(jid), Kind: "group", Name: "Run", LiveJID: jid}); err != nil {
		t.Fatal(err)
	}
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	tbl := &table.LSTable{LSInsertMessage: []*table.LSInsertMessage{
		{ThreadKey: 4242, MessageId: "mid.$a", SenderId: 777, TimestampMs: 6000, Text: "on my way"},
		// Not a group we know: a one-to-one text stays with the encrypted path.
		{ThreadKey: 555, MessageId: "mid.$b", SenderId: 555, TimestampMs: 6000, Text: "hi"},
	}}
	if err := syncer.ApplyTable(ctx, tbl); err != nil {
		t.Fatal(err)
	}
	chat, err := st.Chat(ctx, groupChatID(jid))
	if err != nil {
		t.Fatal(err)
	}
	msgs := groupMessages(t, st, chat.ID)
	if chat.FBThreadKey != 4242 || chat.LastActivity != 6000 || len(msgs) != 1 || msgs[0].SenderID != "fbp:777" || msgs[0].FromMe {
		t.Fatalf("chat = %+v msgs = %+v", chat, msgs)
	}
	if name := st.ContactName(ctx, "fbp:777"); name == "" {
		t.Fatalf("sender contact was not stored")
	}
	if all, _ := st.ListChats(ctx, "all", "", store.ChatCursor{}, 50); len(all) != 1 {
		t.Fatalf("one-to-one text created a chat: %+v", all)
	}
	if chat.UnreadMessages != 1 {
		t.Fatalf("unread = %d", chat.UnreadMessages)
	}
	// Read on the phone: the inbox socket sends the new watermark.
	if err = syncer.ApplyTable(ctx, &table.LSTable{LSMarkThreadReadV2: []*table.LSMarkThreadReadV2{{ThreadKey: 4242, LastReadWatermarkTimestampMs: 6000}}}); err != nil {
		t.Fatal(err)
	}
	if chat, err = st.Chat(ctx, chat.ID); err != nil || chat.UnreadMessages != 0 || chat.LastRead != 6000 {
		t.Fatalf("after read mark: %+v %v", chat, err)
	}
}

// Text on an encrypted group's thread is never taken from Lightspeed, and a
// message id that is already stored (by the media path) is not rewritten.
func TestInboxGroupMessageSkipsEncryptedAndKnownIDs(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	if err := syncer.ApplyTable(ctx, &table.LSTable{
		LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{
			groupThread(50, table.GROUP_THREAD, "Plain", 1000, 0, ""),
			groupThread(60, table.ENCRYPTED_OVER_WA_GROUP, "Secret", 1000, 0, ""),
		},
	}); err != nil {
		t.Fatal(err)
	}
	chatID := groupChatID("50@g.us")
	if err := st.UpsertMessages(ctx, []store.Message{{ChatID: chatID, ID: "mid.$photo", SenderID: "fbp:9", TS: 1500, Kind: "media"}}); err != nil {
		t.Fatal(err)
	}
	if err := syncer.ApplyTable(ctx, &table.LSTable{LSInsertMessage: []*table.LSInsertMessage{
		{ThreadKey: 50, MessageId: "mid.$photo", SenderId: 9, TimestampMs: 1500, Text: ""},
		{ThreadKey: 60, MessageId: "mid.$secret", SenderId: 9, TimestampMs: 1500, Text: "should not be here"},
	}}); err != nil {
		t.Fatal(err)
	}
	msgs := groupMessages(t, st, chatID)
	if len(msgs) != 1 || msgs[0].Kind != "media" {
		t.Fatalf("plain group messages = %+v", msgs)
	}
	if secret := groupMessages(t, st, groupChatID("60@g.us")); len(secret) != 0 {
		t.Fatalf("encrypted group text was stored from Lightspeed: %+v", secret)
	}
}

func TestInboxMessageKind(t *testing.T) {
	cases := []struct {
		msg      table.LSInsertMessage
		files    bool
		stickers int
		want     string
	}{
		{msg: table.LSInsertMessage{Text: "hi"}, want: "text"},
		{msg: table.LSInsertMessage{Text: "x added y", IsAdminMessage: true}, want: "system"},
		{msg: table.LSInsertMessage{}, files: true, want: "media"},
		{msg: table.LSInsertMessage{StickerId: 7}, want: "media"},
		{msg: table.LSInsertMessage{}, want: "other"},
	}
	for _, tc := range cases {
		msg := tc.msg
		if got := inboxMessageKind(&table.WrappedMessage{LSInsertMessage: &msg}, tc.files); got != tc.want {
			t.Errorf("%+v files=%v: got %q, want %q", tc.msg, tc.files, got, tc.want)
		}
	}
}

// A group nobody has written in yet sorts by its creation time, not by 0.
func TestSyncGroupsUsesCreationTime(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	old := "100@g.us"
	if err := st.UpsertChat(ctx, store.Chat{ID: groupChatID(old), Kind: "group", Name: "Old", LiveJID: old}); err != nil {
		t.Fatal(err)
	}
	created := time.Date(2026, 11, 3, 22, 27, 0, 0, time.UTC).UnixMilli()
	syncer := NewSyncer(ctx, st, 111, "Me", nil, &fakeGroups{groups: []LiveGroup{
		{JID: old, Name: "Old", Created: created - 1000},
		{JID: "200@g.us", Name: "New", Created: created},
		{JID: "300@g.us", Name: "Unknown age"},
	}}, zerolog.Nop())
	if err := syncer.SyncGroups(ctx); err != nil {
		t.Fatal(err)
	}
	chats, err := st.ListChats(ctx, "groups", "", store.ChatCursor{}, 50)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range chats {
		got = append(got, c.Name)
	}
	if strings.Join(got, ",") != "New,Old,Unknown age" || chats[0].LastActivity != created || chats[1].LastActivity != created-1000 {
		t.Fatalf("groups = %+v", chats)
	}
}

func TestLiveGroupFromInfoKeepsCreationTime(t *testing.T) {
	at := time.UnixMilli(1793745000000)
	info := &waTypes.GroupInfo{JID: waTypes.NewJID("200", waTypes.GroupServer)}
	info.GroupCreated = at
	if got := liveGroupFromInfo(info).Created; got != at.UnixMilli() {
		t.Fatalf("created = %d", got)
	}
	if got := liveGroupFromInfo(&waTypes.GroupInfo{JID: info.JID}).Created; got != 0 {
		t.Fatalf("zero creation time = %d", got)
	}
}

func TestUndecryptableMessageIsLogged(t *testing.T) {
	var buf bytes.Buffer
	syncer := NewSyncer(context.Background(), testStore(t), 111, "Me", nil, nil, zerolog.New(&buf).Level(zerolog.WarnLevel))
	evt := &events.UndecryptableMessage{Info: waTypes.MessageInfo{
		MessageSource: waTypes.MessageSource{Chat: waTypes.NewJID("200", waTypes.GroupServer), Sender: waTypes.NewJID("222", waTypes.MessengerServer), IsGroup: true},
		ID:            "3EB0ABC",
	}}
	if !syncer.HandleEvent(evt) || !syncer.HandleEvent(evt) {
		t.Fatal("event was not acknowledged")
	}
	out := buf.String()
	if syncer.Undecryptable() != 2 || !strings.Contains(out, "could not be decrypted") || !strings.Contains(out, "200@g.us") || !strings.Contains(out, `"total":2`) {
		t.Fatalf("count=%d log=%s", syncer.Undecryptable(), out)
	}
}

// Without a thread row in this process, a "<key>@g.us" group that already
// holds messages from the encrypted socket is encrypted: Lightspeed rows for
// it are not stored and do not set its thread key.
func TestInboxMessageSkipsEncryptedGroupWithUnknownType(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	jid := "7070@g.us"
	chatID := groupChatID(jid)
	if err := st.UpsertChat(ctx, store.Chat{ID: chatID, Kind: "group", Name: "Secret", LiveJID: jid}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertMessages(ctx, []store.Message{{ChatID: chatID, ID: "7523410000000000001", SenderID: "fbp:9", TS: 1000, Text: "from e2ee"}}); err != nil {
		t.Fatal(err)
	}
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	if err := syncer.ApplyTable(ctx, &table.LSTable{
		LSInsertMessage:    []*table.LSInsertMessage{{ThreadKey: 7070, MessageId: "mid.$x", SenderId: 9, TimestampMs: 2000, Text: "copy"}},
		LSMarkThreadReadV2: []*table.LSMarkThreadReadV2{{ThreadKey: 7070, LastReadWatermarkTimestampMs: 2000}},
	}); err != nil {
		t.Fatal(err)
	}
	chat, err := st.Chat(ctx, chatID)
	if err != nil {
		t.Fatal(err)
	}
	if msgs := groupMessages(t, st, chatID); len(msgs) != 1 || chat.FBThreadKey != 0 || chat.LastRead != 0 {
		t.Fatalf("chat = %+v msgs = %+v", chat, msgs)
	}
}

// A message without a timestamp is stored at arrival time, like the media path.
func TestInboxGroupMessageWithoutTimestamp(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	jid := "8080@g.us"
	if err := st.UpsertChat(ctx, store.Chat{ID: groupChatID(jid), Kind: "group", Name: "Run", LiveJID: jid}); err != nil {
		t.Fatal(err)
	}
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	before := time.Now().UnixMilli()
	if err := syncer.ApplyTable(ctx, &table.LSTable{LSInsertMessage: []*table.LSInsertMessage{{ThreadKey: 8080, MessageId: "mid.$t", SenderId: 9, Text: "hi"}}}); err != nil {
		t.Fatal(err)
	}
	msgs := groupMessages(t, st, groupChatID(jid))
	if len(msgs) != 1 || msgs[0].TS < before {
		t.Fatalf("msgs = %+v", msgs)
	}
}

// Our own photo in a plain group with no thread row seen yet goes to the
// group, not to a one-to-one chat keyed by the thread.
func TestOwnInboxPhotoInUnlinkedGroup(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	jid := "9090@g.us"
	if err := st.UpsertChat(ctx, store.Chat{ID: groupChatID(jid), Kind: "group", Name: "Run", LiveJID: jid}); err != nil {
		t.Fatal(err)
	}
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	chatID, err := syncer.chatForThread(ctx, 9090, 111, 3000)
	if err != nil || chatID != groupChatID(jid) {
		t.Fatalf("chat = %q err = %v", chatID, err)
	}
	if _, err = st.Chat(ctx, "fb:live:9090"); !isNotFound(err) {
		t.Fatalf("one-to-one chat was created: %v", err)
	}
}

func TestUndecryptableLogIsRateLimited(t *testing.T) {
	logged := 0
	for n := int64(1); n <= 200; n++ {
		if undecryptableLogged(n) {
			logged++
		}
	}
	if logged != 5+4 {
		t.Fatalf("logged %d of 200", logged)
	}
}

// The media path can put the thread key on an encrypted group before this
// process sees its thread row. Lightspeed copies of its messages would sit
// next to the encrypted ones under other ids, so the key match is not enough.
func TestInboxMessageSkipsEncryptedGroupLinkedByKey(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		encrypted bool
	}{{"has encrypted messages", false}, {"encrypted chat", true}} {
		t.Run(tc.name, func(t *testing.T) {
			st := testStore(t)
			jid := "8080@g.us"
			chatID := groupChatID(jid)
			if err := st.UpsertChat(ctx, store.Chat{ID: chatID, Kind: "group", Name: "Secret", LiveJID: jid, FBThreadKey: 8080, Encrypted: tc.encrypted}); err != nil {
				t.Fatal(err)
			}
			if !tc.encrypted {
				if err := st.UpsertMessages(ctx, []store.Message{{ChatID: chatID, ID: "7523410000000000002", SenderID: "fbp:9", TS: 1000, Text: "from e2ee"}}); err != nil {
					t.Fatal(err)
				}
			}
			syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
			if err := syncer.ApplyTable(ctx, &table.LSTable{
				LSInsertMessage:    []*table.LSInsertMessage{{ThreadKey: 8080, MessageId: "mid.$dup", SenderId: 9, TimestampMs: 2000, Text: "copy"}},
				LSMarkThreadReadV2: []*table.LSMarkThreadReadV2{{ThreadKey: 8080, LastReadWatermarkTimestampMs: 2000}},
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.Message(ctx, chatID, "mid.$dup"); err == nil {
				t.Fatalf("Lightspeed copy stored in an encrypted group")
			}
			if chat, err := st.Chat(ctx, chatID); err != nil || chat.LastRead != 0 {
				t.Fatalf("chat = %+v, %v", chat, err)
			}
		})
	}
}

// An admin line has no author, is never unread and yields no proposals.
func TestInboxAdminLineIsNotUnread(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	jid := "4343@g.us"
	chatID := groupChatID(jid)
	if err := st.UpsertChat(ctx, store.Chat{ID: chatID, Kind: "group", Name: "Run", LiveJID: jid}); err != nil {
		t.Fatal(err)
	}
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	if err := syncer.ApplyTable(ctx, &table.LSTable{LSInsertMessage: []*table.LSInsertMessage{
		{ThreadKey: 4343, MessageId: "mid.$sys", SenderId: 222, TimestampMs: 3000, Text: "Ana added Ion", IsAdminMessage: true},
	}}); err != nil {
		t.Fatal(err)
	}
	msgs := groupMessages(t, st, chatID)
	if len(msgs) != 1 || msgs[0].SenderID != "" || msgs[0].FromMe || msgs[0].Kind != "system" {
		t.Fatalf("msgs = %+v", msgs)
	}
	if st.ContactName(ctx, "fbp:222") != "" {
		t.Fatalf("admin line stored a placeholder contact")
	}
	chat, err := st.Chat(ctx, chatID)
	if err != nil || chat.UnreadMessages != 0 {
		t.Fatalf("chat = %+v, %v", chat, err)
	}
	if unread, err := st.UnreadChats(ctx, 10); err != nil || len(unread) != 0 {
		t.Fatalf("unread chats = %+v, %v", unread, err)
	}
}

// An unnamed plain group created from the inbox before its JID is known gets
// "Group <key>". That title is generated: a later name replaces it, and a
// later unnamed thread row never replaces a real title.
func TestUnnamedInboxGroupTitleIsPlaceholder(t *testing.T) {
	ctx := context.Background()
	st := testStore(t)
	syncer := NewSyncer(ctx, st, 111, "Me", nil, nil, zerolog.Nop())
	// A photo from someone else on a thread this process has not seen.
	if _, err := syncer.chatForThread(ctx, 4545, 777, 1000); err != nil {
		t.Fatal(err)
	}
	chat, err := st.ChatByThreadKey(ctx, 4545)
	if err != nil || chat.Name != "Group 4545" || chat.LiveJID != "" {
		t.Fatalf("chat = %+v, %v", chat, err)
	}
	if generated, err := st.GeneratedGroupTitle(ctx, chat); err != nil || !generated {
		t.Fatalf("Group <key> is not generated: %v %v", generated, err)
	}
	if changed, err := st.ImproveGroupName(ctx, chat.ID, "Group: Ana"); err != nil || !changed {
		t.Fatalf("placeholder-shaped name did not replace Group <key>: %v %v", changed, err)
	}
	if _, err = st.ImproveGroupName(ctx, chat.ID, "Run club"); err != nil {
		t.Fatal(err)
	}
	if _, err = syncer.ensureInboxThread(ctx, 4545, "", 2000); err != nil {
		t.Fatal(err)
	}
	if chat, err = st.Chat(ctx, chat.ID); err != nil || chat.Name != "Run club" {
		t.Fatalf("real title was replaced: %+v, %v", chat, err)
	}
}
