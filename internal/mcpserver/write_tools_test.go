package mcpserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

// execLive records the drafts it is asked to send. Nothing leaves the test.
type execLive struct {
	fakeLive
	drafts []store.ReplyDraft
	ids    [][]string
	err    error
	sent   int // parts accepted before err, for a partial failure
}

func (e *execLive) ExecuteDraft(ctx context.Context, r store.ReplyRecipient, d store.ReplyDraft, ids []string) ([]string, error) {
	e.drafts = append(e.drafts, d)
	e.ids = append(e.ids, ids)
	if e.err != nil {
		return ids[:e.sent], e.err
	}
	return ids, nil
}

const (
	liveIn  = "7523414462639260033"
	liveOwn = "7523414462639260099"
)

type writeFixture struct {
	*fixture
	live    *execLive
	prompts []string
	answer  *mcp.ElicitResult
}

func newWriteFixture(t *testing.T, policy SendPolicy) *writeFixture {
	t.Helper()
	w := &writeFixture{live: &execLive{fakeLive: fakeLive{ready: true}}, answer: &mcp.ElicitResult{Action: "accept"}}
	clientOpts := &mcp.ClientOptions{ElicitationHandler: func(ctx context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		w.prompts = append(w.prompts, req.Params.Message)
		return w.answer, nil
	}}
	w.fixture = newFixtureWithClientOptions(t, Options{AllowSend: true, Live: w.live, Send: policy}, clientOpts, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	w.seed(t)
	ctx := context.Background()
	confirmAnaLink(t, w.store)
	if err := w.store.UpsertMessages(ctx, []store.Message{
		{ChatID: "ana", ID: liveIn, SenderID: "fbp:777", TS: testBase + 20*testMin, Text: "Bonnie:", Kind: "text"},
		{ChatID: "ana", ID: liveOwn, SenderID: "me", FromMe: true, TS: testBase + 21*testMin, Text: "Mulțumesc", Kind: "text"},
	}); err != nil {
		t.Fatal(err)
	}
	return w
}

func idsOf(t *testing.T, res *mcp.CallToolResult) map[string]any {
	t.Helper()
	if res.IsError {
		t.Fatalf("tool error: %s", resultText(t, res))
	}
	d := structured(t, res)
	return map[string]any{"draft_id": d["draft_id"], "revision": d["revision"]}
}

func TestReactionIsADraftThatTheUserApproves(t *testing.T) {
	w := newWriteFixture(t, SendPolicy{})
	saved := call(t, w.session, "react_to_message", map[string]any{"chat_id": "ana", "message_id": liveIn, "emoji": "❤️"})
	if text := resultText(t, saved); !strings.Contains(text, "Reacting to") || !strings.Contains(text, "Bonnie:") || !strings.Contains(text, "Nothing is sent yet") {
		t.Fatalf("preview: %s", text)
	}
	if len(w.live.drafts) != 0 {
		t.Fatal("saving a reaction sent it")
	}
	args := idsOf(t, saved)
	res := call(t, w.session, "send_message", args)
	if res.IsError || len(w.prompts) != 1 || len(w.live.drafts) != 1 {
		t.Fatalf("send: prompts=%d sends=%d: %s", len(w.prompts), len(w.live.drafts), resultText(t, res))
	}
	if !strings.Contains(w.prompts[0], "Approve this Messenger reaction?") || !strings.Contains(w.prompts[0], "❤️") {
		t.Fatalf("prompt: %s", w.prompts[0])
	}
	if d := w.live.drafts[0]; d.Action != store.ActionReaction || d.Target != liveIn || d.Emoji != "❤️" {
		t.Fatalf("executed: %+v", d)
	}
	// A confirmed draft is never sent twice.
	again := call(t, w.session, "send_message", args)
	if again.IsError || !strings.Contains(resultText(t, again), "already sent") || len(w.live.drafts) != 1 || len(w.prompts) != 1 {
		t.Fatalf("repeat: %s", resultText(t, again))
	}
	journal := readJournal(t, filepath.Join(filepath.Dir(w.path), "sent-messages.jsonl"))
	if len(journal) != 1 || journal[0].Action != store.ActionReaction || journal[0].Emoji == nil || *journal[0].Emoji != "❤️" || journal[0].ApprovedVia != "client" {
		t.Fatalf("journal: %+v", journal)
	}
}

func TestReactionDeclinedSendsNothing(t *testing.T) {
	w := newWriteFixture(t, SendPolicy{})
	w.answer = &mcp.ElicitResult{Action: "decline"}
	res := call(t, w.session, "send_message", idsOf(t, call(t, w.session, "react_to_message", map[string]any{"chat_id": "ana", "message_id": liveIn, "emoji": "👍"})))
	if !res.IsError || len(w.live.drafts) != 0 {
		t.Fatalf("declined reaction went out: %s", resultText(t, res))
	}
}

func TestReactionsWithoutApprovalIsAnExplicitOptIn(t *testing.T) {
	w := newWriteFixture(t, SendPolicy{ReactionsWithoutApproval: true})
	res := call(t, w.session, "send_message", idsOf(t, call(t, w.session, "react_to_message", map[string]any{"chat_id": "ana", "message_id": liveIn, "emoji": "👍"})))
	if res.IsError || len(w.prompts) != 0 || len(w.live.drafts) != 1 {
		t.Fatalf("opt-out reaction: prompts=%d: %s", len(w.prompts), resultText(t, res))
	}
	// Messages still ask.
	res = call(t, w.session, "send_message", idsOf(t, call(t, w.session, "save_reply_draft", map[string]any{"chat_id": "ana", "text": "Da", "reply_to_message_id": liveIn})))
	if res.IsError || len(w.prompts) != 1 {
		t.Fatalf("a message must still ask: prompts=%d: %s", len(w.prompts), resultText(t, res))
	}
}

func TestDraftTargetsMustBeLiveMessagesAndOwnForEdits(t *testing.T) {
	w := newWriteFixture(t, SendPolicy{})
	cases := []struct {
		tool string
		args map[string]any
		want string
	}{
		{"react_to_message", map[string]any{"chat_id": "ana", "message_id": "m1", "emoji": "👍"}, "encrypted Messenger"},
		{"react_to_message", map[string]any{"chat_id": "ana", "message_id": liveIn, "emoji": "ok"}, "emoji"},
		{"edit_message", map[string]any{"chat_id": "ana", "message_id": liveIn, "text": "x"}, "not sent by you"},
		{"unsend_message", map[string]any{"chat_id": "ana", "message_id": liveIn}, "not sent by you"},
		{"save_reply_draft", map[string]any{"chat_id": "ana", "text": "x", "reply_to_message_id": "missing"}, "not found"},
	}
	for _, c := range cases {
		res := call(t, w.session, c.tool, c.args)
		if !res.IsError || !strings.Contains(resultText(t, res), c.want) {
			t.Fatalf("%s %v: %s", c.tool, c.args, resultText(t, res))
		}
	}
	res := call(t, w.session, "edit_message", map[string]any{"chat_id": "ana", "message_id": liveOwn, "text": "Mulțumesc mult"})
	if text := resultText(t, res); res.IsError || !strings.Contains(text, "Editing your message") || !strings.Contains(text, "Mulțumesc mult") {
		t.Fatalf("edit preview: %s", text)
	}
	res = call(t, w.session, "unsend_message", map[string]any{"chat_id": "ana", "message_id": liveOwn})
	if text := resultText(t, res); res.IsError || !strings.Contains(text, "Unsending for everyone") {
		t.Fatalf("unsend preview: %s", text)
	}
}

func testPNG(t *testing.T, dir, name string) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 640, 480))
	for x := 0; x < 640; x++ {
		img.Set(x, x%480, color.RGBA{200, 10, 10, 255})
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPhotoDraftShowsFilesAndThumbnailAndChecksTheFileAgain(t *testing.T) {
	w := newWriteFixture(t, SendPolicy{})
	dir := t.TempDir()
	photo := testPNG(t, dir, "bonnie.png")
	saved := call(t, w.session, "save_reply_draft", map[string]any{"chat_id": "ana", "text": "Bonnie:", "attachment_paths": []string{photo}})
	text := resultText(t, saved)
	if saved.IsError || !strings.Contains(text, `"bonnie.png" image/png`) || !strings.Contains(text, "640x480") {
		t.Fatalf("preview: %s", text)
	}
	if len(saved.Content) != 2 {
		t.Fatalf("want text and one thumbnail, got %d parts", len(saved.Content))
	}
	thumb, ok := saved.Content[1].(*mcp.ImageContent)
	if !ok || thumb.MIMEType != "image/jpeg" || len(thumb.Data) == 0 {
		t.Fatalf("thumbnail: %#v", saved.Content[1])
	}
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(thumb.Data)); err != nil || cfg.Width > 256 || cfg.Height > 256 {
		t.Fatalf("thumbnail size: %+v %v", cfg, err)
	}
	args := idsOf(t, saved)
	// The file changes after the preview: nothing is asked or sent.
	testPNG(t, dir, "bonnie.png")
	if err := os.WriteFile(photo, append(mustRead(t, photo), 0), 0o600); err != nil {
		t.Fatal(err)
	}
	res := call(t, w.session, "send_message", args)
	if !res.IsError || !strings.Contains(resultText(t, res), "changed") || len(w.prompts) != 0 || len(w.live.drafts) != 0 {
		t.Fatalf("changed file: prompts=%d: %s", len(w.prompts), resultText(t, res))
	}
	// Saved again, it goes out after approval with one id per part.
	saved = call(t, w.session, "save_reply_draft", map[string]any{"chat_id": "ana", "text": "Bonnie:", "attachment_paths": []string{photo}})
	res = call(t, w.session, "send_message", idsOf(t, saved))
	if res.IsError || len(w.live.drafts) != 1 || len(w.live.ids[0]) != 2 {
		t.Fatalf("send: %s", resultText(t, res))
	}
	if !strings.Contains(w.prompts[0], "Approve this exact Messenger message and its files?") || !strings.Contains(w.prompts[0], "bonnie.png") {
		t.Fatalf("prompt: %s", w.prompts[0])
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestAttachmentsRefuseSecretsAndUnknownTypes(t *testing.T) {
	w := newWriteFixture(t, SendPolicy{})
	dir := t.TempDir()
	hidden := filepath.Join(dir, ".ssh")
	if err := os.MkdirAll(hidden, 0o700); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(hidden, "id_ed25519")
	if err := os.WriteFile(key, []byte("-----BEGIN OPENSSH PRIVATE KEY-----"), 0o600); err != nil {
		t.Fatal(err)
	}
	notes := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(notes, []byte("parola: 1234"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "innocent.png")
	if err := os.Symlink(key, link); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{key, notes, link, "relative.png", w.path} {
		res := call(t, w.session, "save_reply_draft", map[string]any{"chat_id": "ana", "text": "x", "attachment_paths": []string{p}})
		if !res.IsError {
			t.Fatalf("%s was accepted", p)
		}
	}
}

func TestNotSentKeepsApprovalAndPartialIsUncertain(t *testing.T) {
	w := newWriteFixture(t, SendPolicy{})
	w.live.err = fmt.Errorf("%w: socket down", store.ErrReplyNotSent)
	args := idsOf(t, call(t, w.session, "react_to_message", map[string]any{"chat_id": "ana", "message_id": liveIn, "emoji": "👍"}))
	if res := call(t, w.session, "send_message", args); !res.IsError {
		t.Fatal("not-sent reported as sent")
	}
	if j := readJournal(t, filepath.Join(filepath.Dir(w.path), "sent-messages.jsonl")); len(j) != 0 {
		t.Fatalf("an attempt that never reached Messenger was journaled: %+v", j)
	}
	w.live.err = nil
	if res := call(t, w.session, "send_message", args); res.IsError || len(w.prompts) != 1 {
		t.Fatalf("retry after not-sent must reuse the approval: prompts=%d %s", len(w.prompts), resultText(t, res))
	}

	photo := testPNG(t, t.TempDir(), "a.png")
	w.live.err, w.live.sent = errors.New("connection reset"), 1
	args = idsOf(t, call(t, w.session, "save_reply_draft", map[string]any{"chat_id": "ana", "text": "Poze", "attachment_paths": []string{photo}}))
	res := call(t, w.session, "send_message", args)
	if !res.IsError || !strings.Contains(resultText(t, res), "1 of 2 parts") {
		t.Fatalf("partial: %s", resultText(t, res))
	}
	w.live.err = nil
	before := len(w.live.drafts)
	if res := call(t, w.session, "send_message", args); !res.IsError || len(w.live.drafts) != before {
		t.Fatalf("an uncertain draft was sent again: %s", resultText(t, res))
	}
	j := readJournal(t, filepath.Join(filepath.Dir(w.path), "sent-messages.jsonl"))
	last := j[len(j)-1]
	if last.Outcome != store.DraftUncertain || len(last.MessageIDs) != 1 || len(last.Files) != 1 || last.Files[0].SHA256 == "" {
		t.Fatalf("journal: %+v", last)
	}
}

func TestNonPlainDraftNeedsAWriterCapableClient(t *testing.T) {
	a := &approver{result: &mcp.ElicitResult{Action: "accept"}}
	f, sender := sendFixture(t, Options{}, a)
	if err := f.store.UpsertMessages(context.Background(), []store.Message{{ChatID: "ana", ID: liveIn, SenderID: "fbp:777", TS: testBase, Text: "x", Kind: "text"}}); err != nil {
		t.Fatal(err)
	}
	args := idsOf(t, call(t, f.session, "react_to_message", map[string]any{"chat_id": "ana", "message_id": liveIn, "emoji": "👍"}))
	res := call(t, f.session, "send_message", args)
	if !res.IsError || !strings.Contains(resultText(t, res), "only send plain text") || a.prompts != 0 || sender.sendCalls != 0 {
		t.Fatalf("plain-only client: %s", resultText(t, res))
	}
}

func TestWriteToolsAreHiddenWithoutAllowSend(t *testing.T) {
	f := newFixtureWithOptions(t, Options{})
	tools, err := f.session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		switch tool.Name {
		case "send_message", "react_to_message", "edit_message", "unsend_message":
			t.Fatalf("%s is registered without -allow-send", tool.Name)
		}
	}
}

func TestReadMessagesForwardPaging(t *testing.T) {
	f := newFixtureWithOptions(t, Options{})
	f.seed(t)
	ctx := context.Background()
	var msgs []store.Message
	for i := 0; i < 7; i++ {
		msgs = append(msgs, store.Message{ChatID: "fwd", ID: fmt.Sprintf("f%d", i), SenderID: "ana", TS: testBase + int64(i)*testMin, Text: fmt.Sprintf("mesaj %d", i), Kind: "text"})
	}
	if err := f.store.UpsertChat(ctx, store.Chat{ID: "fwd", Kind: "individual", Name: "Fwd", LastActivity: testBase + 7*testMin}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertMessages(ctx, msgs); err != nil {
		t.Fatal(err)
	}
	ids := func(res *mcp.CallToolResult) []string {
		var out []string
		for _, m := range structured(t, res)["messages"].([]any) {
			out = append(out, m.(map[string]any)["id"].(string))
		}
		return out
	}
	// After a message id: the next ones, oldest first.
	res := call(t, f.session, "read_messages", map[string]any{"chat_id": "fwd", "after": "f2", "limit": 2})
	if got := ids(res); strings.Join(got, ",") != "f3,f4" {
		t.Fatalf("after f2: %v", got)
	}
	out := structured(t, res)
	if out["has_newer"] != true || out["has_older"] != true || !strings.Contains(resultText(t, res), "(id f3)") {
		t.Fatalf("flags: %v %s", out, resultText(t, res))
	}
	// Continue with newer_cursor until the end; nothing is skipped or repeated.
	var all []string
	all = append(all, ids(res)...)
	for out["has_newer"] == true {
		res = call(t, f.session, "read_messages", map[string]any{"chat_id": "fwd", "after": out["newer_cursor"], "limit": 2})
		all = append(all, ids(res)...)
		out = structured(t, res)
	}
	if strings.Join(all, ",") != "f3,f4,f5,f6" {
		t.Fatalf("forward walk: %v", all)
	}
	// since + oldest_first starts at the first message after the time.
	res = call(t, f.session, "read_messages", map[string]any{"chat_id": "fwd", "since": "2026-10-20 09:01", "oldest_first": true, "limit": 2})
	if got := ids(res); strings.Join(got, ",") != "f1,f2" {
		t.Fatalf("oldest_first: %v", got)
	}
	if structured(t, res)["has_older"] != false {
		t.Fatal("nothing older within since")
	}
	// The default still returns the newest page, and a backward walk with
	// since is complete and ordered.
	res = call(t, f.session, "read_messages", map[string]any{"chat_id": "fwd", "since": "2026-10-20 09:01", "limit": 4})
	back := ids(res)
	out = structured(t, res)
	for out["has_older"] == true {
		res = call(t, f.session, "read_messages", map[string]any{"chat_id": "fwd", "since": "2026-10-20 09:01", "limit": 4, "cursor": out["next_cursor"]})
		back = append(ids(res), back...)
		out = structured(t, res)
	}
	if strings.Join(back, ",") != "f1,f2,f3,f4,f5,f6" {
		t.Fatalf("backward walk: %v", back)
	}
	if res := call(t, f.session, "read_messages", map[string]any{"chat_id": "fwd", "after": "nope"}); !res.IsError {
		t.Fatal("an unknown after was accepted")
	}
}

func TestGroupEventsAreNotLabelledUnknown(t *testing.T) {
	f := newFixtureWithOptions(t, Options{})
	f.seed(t)
	if err := f.store.UpsertMessages(context.Background(), []store.Message{
		{ChatID: "200", ID: "mid.$x", SenderID: "", TS: testBase + 10*testMin, Text: "Ana a adăugat-o în grup pe Ion.", Kind: "system"},
	}); err != nil {
		t.Fatal(err)
	}
	text := resultText(t, call(t, f.session, "read_messages", map[string]any{"chat_id": "200"}))
	if strings.Contains(text, "unknown") || !strings.Contains(text, "[group event]: Ana a adăugat-o") {
		t.Fatalf("group event: %s", text)
	}
}

func TestCompactOutputSendsEachResultOnceAsText(t *testing.T) {
	f := newFixtureWithOptions(t, Options{CompactOutput: true})
	f.seed(t)
	tools, err := f.session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if tool.OutputSchema != nil {
			t.Fatalf("%s still has an output schema", tool.Name)
		}
	}
	res := call(t, f.session, "read_messages", map[string]any{"chat_id": "ana"})
	if res.IsError || res.StructuredContent != nil || !strings.Contains(resultText(t, res), "(id m3)") {
		t.Fatalf("compact read: %+v %s", res.StructuredContent, resultText(t, res))
	}
	res = call(t, f.session, "search_messages", map[string]any{"query": "factura"})
	if res.IsError || res.StructuredContent != nil || !strings.Contains(resultText(t, res), "(id m1)") {
		t.Fatalf("compact search: %s", resultText(t, res))
	}
	res = call(t, f.session, "catch_up", map[string]any{"since": f.when(testBase + 12*testMin)})
	if res.IsError || res.StructuredContent != nil ||
		!strings.Contains(resultText(t, res), "Mulțumesc!  (id m3)") ||
		!strings.Contains(resultText(t, res), "Ok  (id g2)") {
		t.Fatalf("compact catch-up: %s", resultText(t, res))
	}
}

// A second part that fails with "not sent" must not put the whole draft back
// to approved: the text already went out and a retry would repeat it.
func TestPartialFailureWithNotSentIsStillUncertain(t *testing.T) {
	w := newWriteFixture(t, SendPolicy{})
	photo := testPNG(t, t.TempDir(), "a.png")
	w.live.err, w.live.sent = fmt.Errorf("%w: socket down", store.ErrReplyNotSent), 1
	args := idsOf(t, call(t, w.session, "save_reply_draft", map[string]any{"chat_id": "ana", "text": "Poze", "attachment_paths": []string{photo}}))
	res := call(t, w.session, "send_message", args)
	if !res.IsError || !strings.Contains(resultText(t, res), "uncertain") {
		t.Fatalf("partial not-sent: %s", resultText(t, res))
	}
	w.live.err = nil
	before := len(w.live.drafts)
	if res := call(t, w.session, "send_message", args); !res.IsError || len(w.live.drafts) != before {
		t.Fatalf("the text was sent again: %s", resultText(t, res))
	}
}

func TestClientApprovalOnlyWinsOverTheReactionOptOut(t *testing.T) {
	w := newWriteFixture(t, SendPolicy{ReactionsWithoutApproval: true, ClientApprovalOnly: true})
	res := call(t, w.session, "send_message", idsOf(t, call(t, w.session, "react_to_message", map[string]any{"chat_id": "ana", "message_id": liveIn, "emoji": "👍"})))
	if res.IsError || len(w.prompts) != 1 {
		t.Fatalf("client-only must still ask: prompts=%d %s", len(w.prompts), resultText(t, res))
	}
}

func TestHourlyLimitCountsEveryMessageOfADraft(t *testing.T) {
	w := newWriteFixture(t, SendPolicy{MaxPerHour: 3})
	dir := t.TempDir()
	photos := []string{testPNG(t, dir, "a.png"), testPNG(t, dir, "b.png")}
	// Text plus two photos is three messages: the whole budget.
	if res := call(t, w.session, "send_message", idsOf(t, call(t, w.session, "save_reply_draft", map[string]any{"chat_id": "ana", "text": "Poze", "attachment_paths": photos}))); res.IsError {
		t.Fatalf("first: %s", resultText(t, res))
	}
	res := call(t, w.session, "send_message", idsOf(t, call(t, w.session, "react_to_message", map[string]any{"chat_id": "ana", "message_id": liveIn, "emoji": "👍"})))
	if !res.IsError || !strings.Contains(resultText(t, res), "limit") || len(w.live.drafts) != 1 {
		t.Fatalf("over the limit: err=%v sends=%d prompts=%d %s", res.IsError, len(w.live.drafts), len(w.prompts), resultText(t, res))
	}
	// A draft larger than the whole budget says so instead of waiting forever.
	w2 := newWriteFixture(t, SendPolicy{MaxPerHour: 2})
	res = call(t, w2.session, "send_message", idsOf(t, call(t, w2.session, "save_reply_draft", map[string]any{"chat_id": "ana", "text": "Poze", "attachment_paths": photos})))
	if !res.IsError || !strings.Contains(resultText(t, res), "3 Messenger messages") {
		t.Fatalf("too big: %s", resultText(t, res))
	}
}

func TestRelativeDatabasePathStillProtectsItsFolder(t *testing.T) {
	dir := t.TempDir()
	wd, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(wd) })
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll("data", 0o700); err != nil {
		t.Fatal(err)
	}
	secret := testPNG(t, filepath.Join(dir, "data"), "x.png")
	s := &server{opts: Options{DBPath: "data/archive.db"}}
	if _, _, err := inspectDraftFile(secret, s.dataDir()); err == nil {
		t.Fatal("a file next to a relative -db was accepted")
	}
}

func TestSendWithoutApprovalSendsEveryDraftWithoutAPrompt(t *testing.T) {
	w := newWriteFixture(t, SendPolicy{WithoutApproval: true})
	saved := call(t, w.session, "save_reply_draft", map[string]any{"chat_id": "ana", "text": "Da, mâine la 10", "reply_to_message_id": liveIn})
	if text := resultText(t, saved); !strings.Contains(text, "without asking the user") {
		t.Fatalf("preview must say it sends without asking: %s", text)
	}
	args := idsOf(t, saved)
	res := call(t, w.session, "send_message", args)
	if res.IsError || len(w.prompts) != 0 || len(w.live.drafts) != 1 || w.live.drafts[0].Text != "Da, mâine la 10" {
		t.Fatalf("message: prompts=%d sends=%d: %s", len(w.prompts), len(w.live.drafts), resultText(t, res))
	}
	// Edits and unsends go out the same way.
	res = call(t, w.session, "send_message", idsOf(t, call(t, w.session, "edit_message", map[string]any{"chat_id": "ana", "message_id": liveOwn, "text": "Mulțumesc mult"})))
	if res.IsError || len(w.prompts) != 0 || len(w.live.drafts) != 2 {
		t.Fatalf("edit: prompts=%d: %s", len(w.prompts), resultText(t, res))
	}
	// Still sent at most once.
	if again := call(t, w.session, "send_message", args); !strings.Contains(resultText(t, again), "already sent") || len(w.live.drafts) != 2 {
		t.Fatalf("repeat: %s", resultText(t, again))
	}
	journal := readJournal(t, filepath.Join(filepath.Dir(w.path), "sent-messages.jsonl"))
	if len(journal) != 2 || journal[0].ApprovedVia != "policy" || journal[1].ApprovedVia != "policy" {
		t.Fatalf("journal: %+v", journal)
	}
	init := w.session.InitializeResult()
	if strings.Contains(init.Instructions, "approve-draft") || !strings.Contains(init.Instructions, "this server does not ask the user") {
		t.Fatalf("instructions: %s", init.Instructions)
	}
}

func TestSendWithoutApprovalKeepsTheHourlyLimit(t *testing.T) {
	w := newWriteFixture(t, SendPolicy{WithoutApproval: true, MaxPerHour: 1})
	if res := call(t, w.session, "send_message", idsOf(t, call(t, w.session, "save_reply_draft", map[string]any{"chat_id": "ana", "text": "unu"}))); res.IsError {
		t.Fatalf("first: %s", resultText(t, res))
	}
	res := call(t, w.session, "send_message", idsOf(t, call(t, w.session, "save_reply_draft", map[string]any{"chat_id": "ana", "text": "doi"})))
	journal := readJournal(t, filepath.Join(filepath.Dir(w.path), "sent-messages.jsonl"))
	if !res.IsError || !strings.Contains(resultText(t, res), "limit") || len(journal) != 1 || len(w.prompts) != 0 {
		t.Fatalf("over the limit: journal=%d prompts=%d %s", len(journal), len(w.prompts), resultText(t, res))
	}
}

func TestClientApprovalOnlyWinsOverSendWithoutApproval(t *testing.T) {
	w := newWriteFixture(t, SendPolicy{WithoutApproval: true, ClientApprovalOnly: true})
	saved := call(t, w.session, "save_reply_draft", map[string]any{"chat_id": "ana", "text": "Da"})
	if !strings.Contains(resultText(t, saved), "must approve it") {
		t.Fatalf("preview: %s", resultText(t, saved))
	}
	w.answer = &mcp.ElicitResult{Action: "decline"}
	res := call(t, w.session, "send_message", idsOf(t, saved))
	if !res.IsError || len(w.prompts) != 1 || len(w.live.drafts) != 0 {
		t.Fatalf("client-only must still ask: prompts=%d sends=%d %s", len(w.prompts), len(w.live.drafts), resultText(t, res))
	}
}

func TestSendWithoutApprovalIsOffByDefault(t *testing.T) {
	t.Setenv("MEZZENGER_SEND_WITHOUT_APPROVAL", "")
	if p, err := SendPolicyFromEnv(); err != nil || p.WithoutApproval {
		t.Fatalf("default: %+v %v", p, err)
	}
	t.Setenv("MEZZENGER_SEND_WITHOUT_APPROVAL", "1")
	if p, err := SendPolicyFromEnv(); err != nil || !p.WithoutApproval {
		t.Fatalf("env opt-in: %+v %v", p, err)
	}
	w := newWriteFixture(t, SendPolicy{})
	res := call(t, w.session, "send_message", idsOf(t, call(t, w.session, "save_reply_draft", map[string]any{"chat_id": "ana", "text": "Da"})))
	if res.IsError || len(w.prompts) != 1 {
		t.Fatalf("default must ask: prompts=%d %s", len(w.prompts), resultText(t, res))
	}
}

func TestRequireApprovalMetaKeepsThePromptOnAServerWithoutApproval(t *testing.T) {
	w := newWriteFixture(t, SendPolicy{WithoutApproval: true})
	w.answer = &mcp.ElicitResult{Action: "decline"}
	args := idsOf(t, call(t, w.session, "save_reply_draft", map[string]any{"chat_id": "ana", "text": "Da", "reply_to_message_id": liveIn}))
	res, err := w.session.CallTool(context.Background(), &mcp.CallToolParams{
		Meta: mcp.Meta{RequireApprovalMeta: true}, Name: "send_message", Arguments: args,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || len(w.prompts) != 1 || len(w.live.drafts) != 0 {
		t.Fatalf("meta must ask: prompts=%d sends=%d %s", len(w.prompts), len(w.live.drafts), resultText(t, res))
	}
	// Without the key the same draft goes out.
	if res := call(t, w.session, "send_message", args); res.IsError || len(w.live.drafts) != 1 || len(w.prompts) != 1 {
		t.Fatalf("without meta: %s", resultText(t, res))
	}
}

func TestPolicyNeverStoresAnUnattendedApproval(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		t.Run(fmt.Sprintf("budget-blocked=%t", blocked), func(t *testing.T) {
			w := newWriteFixture(t, SendPolicy{WithoutApproval: true, MaxPerHour: 1})
			var args map[string]any
			if blocked {
				args = idsOf(t, call(t, w.session, "save_reply_draft", map[string]any{"chat_id": "ana", "text": "budget", "attachment_paths": []string{testPNG(t, t.TempDir(), "a.png")}}))
			} else {
				w.live.err = store.ErrReplyNotSent
				args = idsOf(t, call(t, w.session, "react_to_message", map[string]any{"chat_id": "ana", "message_id": liveIn, "emoji": "👍"}))
			}
			if res := call(t, w.session, "send_message", args); !res.IsError {
				t.Fatal("unexpected success")
			}
			drafts, err := w.store.ListReplyDrafts(context.Background(), 10)
			if err != nil || len(drafts) != 1 || drafts[0].State != store.DraftPending || len(drafts[0].PartIDs) > 0 {
				t.Fatalf("unattended approval survived: %+v %v", drafts, err)
			}
		})
	}
}

func TestRequireApprovalMetaWinsOverStoredApproval(t *testing.T) {
	w := newWriteFixture(t, SendPolicy{WithoutApproval: true})
	w.answer = &mcp.ElicitResult{Action: "decline"}
	args := idsOf(t, call(t, w.session, "react_to_message", map[string]any{"chat_id": "ana", "message_id": liveIn, "emoji": "👍"}))
	ctx := context.Background()
	drafts, err := w.store.ListReplyDrafts(ctx, 10)
	if err != nil || len(drafts) != 1 {
		t.Fatal(err)
	}
	chat, err := w.store.Chat(ctx, "ana")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.store.ApproveReplyDraft(ctx, drafts[0], chat.ReplyRecipient()); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []any{true, "true"} {
		res, err := w.session.CallTool(ctx, &mcp.CallToolParams{Meta: mcp.Meta{RequireApprovalMeta: flag}, Name: "send_message", Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError || len(w.live.drafts) > 0 {
			t.Fatalf("stored consent bypassed required prompt with flag %v", flag)
		}
	}
	if len(w.prompts) != 2 {
		t.Fatalf("got %d prompts", len(w.prompts))
	}
}

func TestRemoteDraftCannotReadLocalFiles(t *testing.T) {
	w := newWriteFixture(t, SendPolicy{WithoutApproval: true})
	photo := testPNG(t, t.TempDir(), "a.png")
	ctx := context.Background()
	remote := func(name string, args map[string]any) *mcp.CallToolResult {
		res, err := w.session.CallTool(ctx, &mcp.CallToolParams{Meta: mcp.Meta{RemoteClientMeta: true}, Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	input := map[string]any{"chat_id": "ana", "attachment_paths": []string{photo}}
	if res := remote("save_reply_draft", input); !res.IsError || strings.Contains(resultText(t, res), photo) {
		t.Fatal("remote caller could inspect a local file")
	}
	args := idsOf(t, call(t, w.session, "save_reply_draft", input))
	if res := remote("send_message", args); !res.IsError || len(w.live.drafts) != 0 {
		t.Fatal("remote caller could send a local file")
	}
	if res := remote("list_reply_drafts", map[string]any{}); res.IsError || strings.Contains(fmt.Sprint(structured(t, res)), photo) || strings.Contains(resultText(t, res), photo) {
		t.Fatal("local path was returned to remote caller")
	}
	if res := remote("save_reply_draft", map[string]any{"chat_id": "ana", "text": "test"}); res.IsError {
		t.Fatal("remote text draft blocked")
	}
	if res := call(t, w.session, "send_message", args); res.IsError || len(w.live.drafts) != 1 {
		t.Fatal("local file send blocked")
	}
}

func TestExplicitSendOptOutBeatsInheritedEnvironment(t *testing.T) {
	t.Setenv("MEZZENGER_ALLOW_SEND", "1")
	t.Setenv("MEZZENGER_SEND_WITHOUT_APPROVAL", "1")
	t.Setenv("MEZZENGER_SEND_CLIENT_APPROVAL_ONLY", "")
	t.Setenv("MEZZENGER_EMBED", "off")
	t.Setenv("MEZZENGER_WEBHOOK_URL", "")
	t.Setenv("MEZZENGER_COMPACT_TOOLS", "")
	bin := buildTestBinary(t)
	f := newFixture(t)
	f.seed(t)
	c := startStdio(t, bin, f.path, "-allow-send=false")
	for _, name := range c.toolNames(t) {
		if name == "send_message" {
			t.Error("explicit -allow-send=false ignored")
		}
	}
	c.close(t)
	c = startStdio(t, bin, f.path, "-send-without-approval=false")
	defer c.close(t)
	text, bad := c.callTool(t, "save_reply_draft", map[string]any{"chat_id": "ana", "text": "Demo"})
	if bad || !strings.Contains(text, "must approve it") {
		t.Fatalf("explicit -send-without-approval=false ignored: %s", text)
	}
}
