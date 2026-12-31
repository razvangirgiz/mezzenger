package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

// approver answers every approval prompt with result and counts the prompts.
type approver struct {
	result  *mcp.ElicitResult
	prompts int
}

func (a *approver) options() *mcp.ClientOptions {
	return &mcp.ClientOptions{
		ElicitationHandler: func(ctx context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			a.prompts++
			return a.result, nil
		},
	}
}

func sendFixture(t *testing.T, opts Options, a *approver) (*fixture, *fakeLive) {
	t.Helper()
	sender := &fakeLive{ready: true}
	opts.AllowSend = true
	opts.Live = sender
	f := newFixtureWithClientOptions(t, opts, a.options(), &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	f.seed(t)
	ctx := context.Background()
	confirmAnaLink(t, f.store)
	if err := f.store.SetLiveJID(ctx, "200", "200@g.us"); err != nil {
		t.Fatal(err)
	}
	return f, sender
}

func saveDraft(t *testing.T, f *fixture, chatID, text string) map[string]any {
	t.Helper()
	d := structured(t, call(t, f.session, "save_reply_draft", map[string]any{"chat_id": chatID, "text": text}))
	return map[string]any{"draft_id": d["draft_id"], "revision": d["revision"]}
}

func readJournal(t *testing.T, path string) []sendRecord {
	t.Helper()
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []sendRecord
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var rec sendRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("journal line %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

// Hermes answers a form elicitation with action accept and empty content: the
// user pressed the approve button. That must send; an explicit false must not.
func TestSendAcceptsApprovalWithoutContent(t *testing.T) {
	cases := []struct {
		name   string
		result *mcp.ElicitResult
		sent   bool
	}{
		{"accept empty content", &mcp.ElicitResult{Action: "accept", Content: map[string]any{}}, true},
		{"accept nil content", &mcp.ElicitResult{Action: "accept"}, true},
		{"accept approve true", &mcp.ElicitResult{Action: "accept", Content: map[string]any{"approve": true}}, true},
		{"accept approve false", &mcp.ElicitResult{Action: "accept", Content: map[string]any{"approve": false}}, false},
		{"decline", &mcp.ElicitResult{Action: "decline"}, false},
		{"cancel", &mcp.ElicitResult{Action: "cancel"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := &approver{result: tc.result}
			f, sender := sendFixture(t, Options{}, a)
			res := call(t, f.session, "send_message", saveDraft(t, f, "ana", "salut"))
			if a.prompts != 1 || res.IsError == tc.sent || (sender.sendCalls == 1) != tc.sent {
				t.Fatalf("prompts=%d sends=%d: %s", a.prompts, sender.sendCalls, resultText(t, res))
			}
			if !tc.sent && !strings.Contains(resultText(t, res), "not confirmed") {
				t.Fatalf("refusal text: %s", resultText(t, res))
			}
		})
	}
}

const liveGroup = "fb:live:group:999@g.us"

func addLiveGroup(t *testing.T, st *store.Store) {
	t.Helper()
	ctx := context.Background()
	if err := st.UpsertChat(ctx, store.Chat{ID: liveGroup, Kind: "group", Name: "Transport UK", LiveJID: "999@g.us", LastActivity: testBase}); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceGroupMembers(ctx, liveGroup, []store.Contact{{ID: "fbp:1", Name: "Ana"}, {ID: "fbp:2", Name: "Ion"}, {ID: "fbp:3", Name: "Maria"}}); err != nil {
		t.Fatal(err)
	}
}

func TestSendToGroupsIsOnByDefaultAndShowsTheAudience(t *testing.T) {
	a := &approver{result: &mcp.ElicitResult{Action: "accept"}}
	var prompt string
	opts := a.options()
	opts.ElicitationHandler = func(ctx context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		a.prompts++
		prompt = req.Params.Message
		return a.result, nil
	}
	sender := &fakeLive{ready: true}
	f := newFixtureWithClientOptions(t, Options{AllowSend: true, Live: sender}, opts, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	f.seed(t)
	addLiveGroup(t, f.store)
	saved := call(t, f.session, "save_reply_draft", map[string]any{"chat_id": liveGroup, "text": "Plecăm la 9"})
	if text := resultText(t, saved); !strings.Contains(text, "GROUP chat: 3 other people will see it") || strings.Contains(text, "turned off") {
		t.Fatalf("group preview: %s", text)
	}
	d := structured(t, saved)
	res := call(t, f.session, "send_message", map[string]any{"draft_id": d["draft_id"], "revision": d["revision"]})
	if res.IsError || a.prompts != 1 || sender.sendCalls != 1 || sender.chatID != liveGroup {
		t.Fatalf("group send: prompts=%d sends=%d: %s", a.prompts, sender.sendCalls, resultText(t, res))
	}
	if !strings.Contains(prompt, "GROUP chat: 3 other people") || !strings.Contains(prompt, "Transport UK") {
		t.Fatalf("approval prompt must name the group and say it is one: %s", prompt)
	}
}

// An archive group whose live address was never confirmed may be the wrong
// group: it is never written to.
func TestSendRefusesUnconfirmedArchiveGroupLinks(t *testing.T) {
	a := &approver{result: &mcp.ElicitResult{Action: "accept"}}
	f, sender := sendFixture(t, Options{}, a)
	d := structured(t, call(t, f.session, "save_reply_draft", map[string]any{"chat_id": "200", "text": "Plecăm la 9"}))
	res := call(t, f.session, "send_message", map[string]any{"draft_id": d["draft_id"], "revision": d["revision"]})
	if !res.IsError || !strings.Contains(resultText(t, res), "unconfirmed live link") || a.prompts != 0 || sender.sendCalls != 0 {
		t.Fatalf("archive group: prompts=%d sends=%d: %s", a.prompts, sender.sendCalls, resultText(t, res))
	}
}

func TestSendAllowsConfirmedArchiveGroupLink(t *testing.T) {
	a := &approver{result: &mcp.ElicitResult{Action: "accept"}}
	f, sender := sendFixture(t, Options{}, a)
	ctx := context.Background()
	archiveID := "fb:archive:transport"
	liveID := "fb:live:group:201@g.us"
	if err := f.store.UpsertChat(ctx, store.Chat{ID: archiveID, Kind: "group", Name: "Transport", LastActivity: testBase}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpsertChat(ctx, store.Chat{ID: liveID, Kind: "group", Name: "Transport", LiveJID: "201@g.us", LastActivity: testBase}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.LinkChat(ctx, archiveID, liveID); err != nil {
		t.Fatal(err)
	}
	d := structured(t, call(t, f.session, "save_reply_draft", map[string]any{"chat_id": archiveID, "text": "Plecăm la 9"}))
	res := call(t, f.session, "send_message", map[string]any{"draft_id": d["draft_id"], "revision": d["revision"]})
	if res.IsError || a.prompts != 1 || sender.sendCalls != 1 || sender.chatID != archiveID {
		t.Fatalf("confirmed archive group: prompts=%d sends=%d: %s", a.prompts, sender.sendCalls, resultText(t, res))
	}
}

func TestSendRefusesGroupsWhenTurnedOffOrNotAllowed(t *testing.T) {
	for _, policy := range []SendPolicy{{GroupsOff: true}, {AllowGroups: []string{"other"}}} {
		a := &approver{result: &mcp.ElicitResult{Action: "accept"}}
		f, sender := sendFixture(t, Options{Send: policy}, a)
		addLiveGroup(t, f.store)
		saved := call(t, f.session, "save_reply_draft", map[string]any{"chat_id": liveGroup, "text": "Plecăm la 9"})
		if !strings.Contains(resultText(t, saved), "turned off") {
			t.Fatalf("draft preview should warn about groups: %s", resultText(t, saved))
		}
		d := structured(t, saved)
		res := call(t, f.session, "send_message", map[string]any{"draft_id": d["draft_id"], "revision": d["revision"]})
		if !res.IsError || !strings.Contains(resultText(t, res), "group") || a.prompts != 0 || sender.sendCalls != 0 {
			t.Fatalf("group send: prompts=%d sends=%d: %s", a.prompts, sender.sendCalls, resultText(t, res))
		}
	}

	a := &approver{result: &mcp.ElicitResult{Action: "accept"}}
	f, sender := sendFixture(t, Options{Send: SendPolicy{AllowGroups: []string{liveGroup}}}, a)
	addLiveGroup(t, f.store)
	d := structured(t, call(t, f.session, "save_reply_draft", map[string]any{"chat_id": liveGroup, "text": "Plecăm la 9"}))
	res := call(t, f.session, "send_message", map[string]any{"draft_id": d["draft_id"], "revision": d["revision"]})
	if res.IsError || a.prompts != 1 || sender.sendCalls != 1 || sender.chatID != liveGroup {
		t.Fatalf("allowed group: prompts=%d sends=%d: %s", a.prompts, sender.sendCalls, resultText(t, res))
	}
}

func TestSendPolicyFromEnvGroups(t *testing.T) {
	t.Setenv("MEZZENGER_SEND_GROUPS", "")
	t.Setenv("MEZZENGER_SEND_ALLOW_GROUPS", "")
	p, err := SendPolicyFromEnv()
	if err != nil || p.GroupsOff || !p.groupAllowed("any") || p.ReactionsWithoutApproval {
		t.Fatalf("default policy: %+v %v", p, err)
	}
	t.Setenv("MEZZENGER_SEND_GROUPS", "off")
	if p, err = SendPolicyFromEnv(); err != nil || p.groupAllowed("any") {
		t.Fatalf("off: %+v %v", p, err)
	}
	t.Setenv("MEZZENGER_SEND_GROUPS", "maybe")
	if _, err = SendPolicyFromEnv(); err == nil {
		t.Fatal("an unknown value must be refused")
	}
	t.Setenv("MEZZENGER_SEND_GROUPS", "on")
	t.Setenv("MEZZENGER_REACT_WITHOUT_APPROVAL", "1")
	if p, err = SendPolicyFromEnv(); err != nil || !p.ReactionsWithoutApproval {
		t.Fatalf("react opt-out: %+v %v", p, err)
	}
}

func TestSendRateLimitPerHour(t *testing.T) {
	a := &approver{result: &mcp.ElicitResult{Action: "accept"}}
	f, sender := sendFixture(t, Options{Send: SendPolicy{MaxPerHour: 2}}, a)
	for i := 0; i < 2; i++ {
		if res := call(t, f.session, "send_message", saveDraft(t, f, "ana", "mesaj "+string(rune('a'+i)))); res.IsError {
			t.Fatalf("send %d: %s", i, resultText(t, res))
		}
	}
	res := call(t, f.session, "send_message", saveDraft(t, f, "ana", "al treilea"))
	if !res.IsError || !strings.Contains(resultText(t, res), "send limit reached") || a.prompts != 2 || sender.sendCalls != 2 {
		t.Fatalf("third send: prompts=%d sends=%d: %s", a.prompts, sender.sendCalls, resultText(t, res))
	}
	// The budget is counted from the archive, so a restart does not reset it.
	n, err := f.store.CountSendAttemptsSince(context.Background(), time.Now().Add(-time.Hour).UnixMilli())
	if err != nil || n != 2 {
		t.Fatalf("count = %d, %v", n, err)
	}
	n, err = f.store.CountSendAttemptsSince(context.Background(), time.Now().Add(time.Minute).UnixMilli())
	if err != nil || n != 0 {
		t.Fatalf("future window count = %d, %v", n, err)
	}
}

func TestSendRateLimitHoldsForConcurrentSends(t *testing.T) {
	// Both approvals are open at once, as Hermes allows: the budget of one
	// must still let only one message out.
	sender := &syncLive{}
	var mu sync.Mutex
	prompts := 0
	both := make(chan struct{})
	opts := &mcp.ClientOptions{
		ElicitationHandler: func(ctx context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			mu.Lock()
			prompts++
			if prompts == 2 {
				close(both)
			}
			mu.Unlock()
			// Approve only once both prompts are open; a lone prompt declines, so
			// a run where they never overlap sends nothing and fails below.
			select {
			case <-both:
				return &mcp.ElicitResult{Action: "accept"}, nil
			case <-time.After(5 * time.Second):
				return &mcp.ElicitResult{Action: "decline"}, nil
			}
		},
	}
	f := newFixtureWithClientOptions(t, Options{AllowSend: true, Live: sender, Send: SendPolicy{MaxPerHour: 1}}, opts,
		&mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	f.seed(t)
	confirmAnaLink(t, f.store)
	args := []map[string]any{saveDraft(t, f, "ana", "unu"), saveDraft(t, f, "ana", "doi")}
	results := make([]*mcp.CallToolResult, 2)
	var wg sync.WaitGroup
	for i := range args {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res, err := f.session.CallTool(context.Background(), &mcp.CallToolParams{Name: "send_message", Arguments: args[i]})
			if err != nil {
				t.Error(err)
				return
			}
			results[i] = res
		}(i)
	}
	wg.Wait()
	mu.Lock()
	open := prompts
	mu.Unlock()
	if open != 2 {
		t.Fatalf("the two approvals were not open at the same time (%d prompts)", open)
	}
	if sender.calls() != 1 {
		t.Fatalf("sent %d messages with a budget of 1", sender.calls())
	}
	refused := 0
	for _, res := range results {
		if res != nil && res.IsError && strings.Contains(resultText(t, res), "send limit reached") {
			refused++
		}
	}
	if refused != 1 {
		t.Fatalf("want one send refused by the limit, got %d", refused)
	}
}

func TestSendRateLimitCountsUncertainSends(t *testing.T) {
	a := &approver{result: &mcp.ElicitResult{Action: "accept"}}
	f, sender := sendFixture(t, Options{Send: SendPolicy{MaxPerHour: 1}}, a)
	sender.err = errors.New("lost acknowledgment")
	if res := call(t, f.session, "send_message", saveDraft(t, f, "ana", "poate")); !strings.Contains(resultText(t, res), "uncertain") {
		t.Fatalf("first send: %s", resultText(t, res))
	}
	sender.err = nil
	res := call(t, f.session, "send_message", saveDraft(t, f, "ana", "al doilea"))
	if !res.IsError || !strings.Contains(resultText(t, res), "send limit reached") || sender.sendCalls != 1 || a.prompts != 1 {
		t.Fatalf("an uncertain send must count: %s", resultText(t, res))
	}
}

func TestSendClientApprovalOnlySendsAfterClientYes(t *testing.T) {
	a := &approver{result: &mcp.ElicitResult{Action: "accept"}}
	f, sender := sendFixture(t, Options{Send: SendPolicy{ClientApprovalOnly: true}}, a)
	res := call(t, f.session, "send_message", draftArgs(t, f, true))
	if res.IsError || a.prompts != 1 || sender.sendCalls != 1 {
		t.Fatalf("client-only with a yes: prompts=%d sends=%d: %s", a.prompts, sender.sendCalls, resultText(t, res))
	}
	recs := readJournal(t, filepath.Join(filepath.Dir(f.path), "sent-messages.jsonl"))
	if len(recs) != 1 || recs[0].ApprovedVia != "client" {
		t.Fatalf("journal: %+v", recs)
	}
}

func TestSendJournalTightensAnOlderFile(t *testing.T) {
	a := &approver{result: &mcp.ElicitResult{Action: "accept"}}
	f, _ := sendFixture(t, Options{}, a)
	path := filepath.Join(filepath.Dir(f.path), "sent-messages.jsonl")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if res := call(t, f.session, "send_message", saveDraft(t, f, "ana", "salut")); res.IsError {
		t.Fatal(resultText(t, res))
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("journal mode: %v %v", info, err)
	}
}

type syncLive struct {
	mu sync.Mutex
	n  int
}

func (l *syncLive) Ready() bool { return true }

func (l *syncLive) MarkRead(context.Context, string, int64) (bool, error) { return true, nil }

func (l *syncLive) SendApproved(ctx context.Context, r store.ReplyRecipient, text string) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.n++
	return "out-" + text, nil
}

func (l *syncLive) calls() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.n
}

func TestSendRetryAfterNotAttemptedJournalsStoredApproval(t *testing.T) {
	for _, clientOnly := range []bool{false, true} {
		a := &approver{result: &mcp.ElicitResult{Action: "accept"}}
		f, sender := sendFixture(t, Options{Send: SendPolicy{ClientApprovalOnly: clientOnly}}, a)
		args := saveDraft(t, f, "ana", "salut")
		sender.err = store.ErrReplyNotSent
		call(t, f.session, "send_message", args)
		sender.err = nil
		if res := call(t, f.session, "send_message", args); res.IsError {
			t.Fatal(resultText(t, res))
		}
		recs := readJournal(t, filepath.Join(filepath.Dir(f.path), "sent-messages.jsonl"))
		wantVia, wantPrompts := "stored", 1
		if clientOnly {
			wantVia, wantPrompts = "client", 2
		}
		if len(recs) != 1 || recs[0].ApprovedVia != wantVia || a.prompts != wantPrompts {
			t.Fatalf("clientOnly=%v prompts=%d journal=%+v", clientOnly, a.prompts, recs)
		}
	}
}

func TestSendDefaultRateLimitIsTen(t *testing.T) {
	if got := (SendPolicy{}).maxPerHour(); got != 10 {
		t.Fatalf("default limit %d", got)
	}
	if got := (SendPolicy{MaxPerHour: -3}).maxPerHour(); got != 10 {
		t.Fatalf("negative limit %d", got)
	}
}

func TestSendJournal(t *testing.T) {
	a := &approver{result: &mcp.ElicitResult{Action: "accept"}}
	f, sender := sendFixture(t, Options{}, a)
	path := filepath.Join(filepath.Dir(f.path), "sent-messages.jsonl")

	if res := call(t, f.session, "send_message", saveDraft(t, f, "ana", "Bună, Ana!")); res.IsError {
		t.Fatal(resultText(t, res))
	}
	sender.err = errors.New("lost acknowledgment")
	call(t, f.session, "send_message", saveDraft(t, f, "ana", "poate a ajuns"))
	sender.err = store.ErrReplyNotSent
	call(t, f.session, "send_message", saveDraft(t, f, "ana", "nu a plecat"))

	recs := readJournal(t, path)
	if len(recs) != 2 {
		t.Fatalf("journal has %d lines, want sent + uncertain: %+v", len(recs), recs)
	}
	first := recs[0]
	if first.Outcome != store.DraftSent || first.ChatID != "ana" || first.Text != "Bună, Ana!" ||
		first.MessageID != "out-1" || first.ApprovedVia != "client" || first.Kind != "individual" || first.Time == "" {
		t.Fatalf("sent record: %+v", first)
	}
	if recs[1].Outcome != store.DraftUncertain || recs[1].Error == "" || recs[1].Text != "poate a ajuns" {
		t.Fatalf("uncertain record: %+v", recs[1])
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("journal mode: %v %v", info, err)
	}
}

func TestSendJournalFailureStillReportsTheSend(t *testing.T) {
	a := &approver{result: &mcp.ElicitResult{Action: "accept"}}
	dir := filepath.Join(t.TempDir(), "missing-dir", "journal.jsonl")
	f, sender := sendFixture(t, Options{Send: SendPolicy{LogPath: dir}}, a)
	res := call(t, f.session, "send_message", saveDraft(t, f, "ana", "salut"))
	text := resultText(t, res)
	if res.IsError || sender.sendCalls != 1 || !strings.Contains(text, "Sent to") || !strings.Contains(text, "send journal could not be written") {
		t.Fatalf("journal failure: %s", text)
	}
}

func TestSendClientApprovalOnlyIgnoresTerminalApproval(t *testing.T) {
	// No elicitation handler: like a cron run nobody can answer.
	sender := &fakeLive{ready: true}
	f := newFixtureWithOptions(t, Options{AllowSend: true, Live: sender, Send: SendPolicy{ClientApprovalOnly: true}})
	f.seed(t)
	res := call(t, f.session, "send_message", draftArgs(t, f, true))
	if !res.IsError || !strings.Contains(resultText(t, res), "not confirmed") || sender.sendCalls != 0 {
		t.Fatalf("pre-approved draft sent without the client: %s", resultText(t, res))
	}
	if strings.Contains(resultText(t, res), "approve-draft") {
		t.Fatalf("should not point at the terminal: %s", resultText(t, res))
	}
	init := f.session.InitializeResult()
	if strings.Contains(init.Instructions, "approve-draft") || !strings.Contains(init.Instructions, "terminal approvals are not accepted") {
		t.Fatalf("client-only instructions: %s", init.Instructions)
	}

	// Without the option the terminal approval still sends, as before.
	sender = &fakeLive{ready: true}
	f = newFixtureWithOptions(t, Options{AllowSend: true, Live: sender})
	f.seed(t)
	res = call(t, f.session, "send_message", draftArgs(t, f, true))
	if res.IsError || sender.sendCalls != 1 {
		t.Fatalf("terminal approval: %s", resultText(t, res))
	}
	recs := readJournal(t, filepath.Join(filepath.Dir(f.path), "sent-messages.jsonl"))
	if len(recs) != 1 || recs[0].ApprovedVia != "stored" {
		t.Fatalf("journal: %+v", recs)
	}
}

func TestSendPolicyFromEnv(t *testing.T) {
	t.Setenv("MEZZENGER_SEND_ALLOW_GROUPS", " 200, ,300 ")
	t.Setenv("MEZZENGER_SEND_MAX_PER_HOUR", "4")
	t.Setenv("MEZZENGER_SEND_CLIENT_APPROVAL_ONLY", "1")
	p, err := SendPolicyFromEnv()
	if err != nil || len(p.AllowGroups) != 2 || !p.groupAllowed("300") || p.groupAllowed("") ||
		p.maxPerHour() != 4 || !p.ClientApprovalOnly {
		t.Fatalf("policy %+v, %v", p, err)
	}
	for _, bad := range []string{"0", "-1", "zece"} {
		t.Setenv("MEZZENGER_SEND_MAX_PER_HOUR", bad)
		if _, err := SendPolicyFromEnv(); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
	t.Setenv("MEZZENGER_SEND_MAX_PER_HOUR", "")
	t.Setenv("MEZZENGER_SEND_ALLOW_GROUPS", "")
	t.Setenv("MEZZENGER_SEND_CLIENT_APPROVAL_ONLY", "")
	p, err = SendPolicyFromEnv()
	if err != nil || len(p.AllowGroups) != 0 || p.maxPerHour() != DefaultSendMaxPerHour || p.ClientApprovalOnly {
		t.Fatalf("empty env policy %+v, %v", p, err)
	}
}

func TestSaveDraftRefusesEmptyAndLongText(t *testing.T) {
	a := &approver{result: &mcp.ElicitResult{Action: "accept"}}
	f, _ := sendFixture(t, Options{}, a)
	for _, text := range []string{"", "   \n ", strings.Repeat("a", 4001)} {
		res := call(t, f.session, "save_reply_draft", map[string]any{"chat_id": "ana", "text": text})
		if !res.IsError {
			t.Fatalf("saved %d chars", len(text))
		}
	}
}
