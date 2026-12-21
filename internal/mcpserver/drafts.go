package mcpserver

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/live"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

// draftExecutor is the live client part that sends replies, files,
// reactions, edits and unsends. *live.Syncer implements it; a client without
// it can only send plain text drafts.
type draftExecutor interface {
	ExecuteDraft(ctx context.Context, recipient store.ReplyRecipient, d store.ReplyDraft, ids []string) ([]string, error)
}

const approveHint = "Nothing is sent yet. To send it, call send_message with this draft_id and revision: the user is shown this preview and must approve it."

// noApprovalHint replaces approveHint when the server sends without asking.
const noApprovalHint = "Nothing is sent yet. send_message with this draft_id and revision sends it at once, without asking the user: call it only when the user asked for exactly this to be sent."

// draftHint is the note under a draft preview for this server's policy.
func (s *server) draftHint(req *mcp.CallToolRequest, action string) string {
	if s.opts.Send.skipsApproval(action) && !approvalRequired(req) {
		return noApprovalHint
	}
	return approveHint
}

func (s *server) addDraftTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "save_reply_draft", Title: "Save a message draft",
		Description: "Save the exact message for one conversation locally; nothing is sent. A draft can have text, quote one earlier message (reply_to_message_id, a quoted reply) and attach local files (attachment_paths: photos, videos, audio or PDF, at most 10, 25 MB each, absolute paths, trusted local clients only). " +
			"Group chats work like one-to-one chats; the preview says it is a group and how many people will see it. " +
			"The result is a preview with draft_id and revision (and thumbnails of attached photos). To send, call send_message with them and follow the approval policy in the preview. Editing needs the current revision, replaces the whole draft and invalidates approval. Drafts expire 24 hours after the last save.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(false)},
	}, s.saveReplyDraft)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "list_reply_drafts", Title: "Reopen saved drafts",
		Description: "List unfinished drafts (messages, replies, files, reactions, edits, unsends) or retrieve one by id, including a sent draft and its Messenger message ids.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, s.listReplyDrafts)
	if !s.opts.AllowSend {
		return
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name: "react_to_message", Title: "Draft a reaction",
		Description: "Draft a reaction to one message: chat_id and message_id as returned by read_messages or search_messages, and one emoji (an empty emoji removes your reaction). Nothing is sent: the result is a preview with draft_id and revision; follow the approval policy in the preview before calling send_message. " +
			"Only messages that came over encrypted Messenger can be reacted to (not export history).",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(false)},
	}, s.reactToMessage)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "edit_message", Title: "Draft an edit of your message",
		Description: "Draft new text for one of your own sent messages (chat_id, message_id, text). Nothing is sent until send_message. Follow the approval policy in the preview. Messenger accepts edits only for about 15 minutes after sending.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(false)},
	}, s.editMessage)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "unsend_message", Title: "Draft unsending your message",
		Description: "Draft unsending one of your own messages for everyone (chat_id, message_id). Nothing is removed until send_message. Follow the approval policy in the preview.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(false)},
	}, s.unsendMessage)
	sendApproval := "Before anything is sent the user sees what will happen, the chat name, whether it is a group and how many people will see it, the quoted message, the exact text and the files, and must approve it in their client (a prompt they answer themselves) or, unless the server requires client approval, with mezzenger approve-draft in a terminal; without that answer nothing is sent. "
	if s.opts.Send.WithoutApproval && !s.opts.Send.ClientApprovalOnly {
		sendApproval = "This server sends without asking the user: the draft goes out as soon as you call this. Call it only when the user asked for exactly this message to this chat; show them the preview first when in doubt. "
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name: "send_message", Title: "Send an approved draft",
		Description: "Send one saved draft revision to Messenger: a message, a quoted reply, files, a reaction, an edit or an unsend. Takes draft_id and revision from save_reply_draft, react_to_message, edit_message, unsend_message or list_reply_drafts. " +
			sendApproval +
			"A sent message cannot be taken back. Sends are limited per hour, a draft is sent at most once, and every send is written to a local journal. If delivery is uncertain, check Messenger before saving the same text again.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(true)},
	}, s.sendMessage)
}

type saveDraftInput struct {
	ChatID           string   `json:"chat_id" jsonschema:"Conversation this draft is for, from list_chats, find_contacts or read_messages. Use the same id when editing."`
	Text             string   `json:"text,omitempty" jsonschema:"Text to send. Leading and trailing whitespace is trimmed. At most 4000 characters. May be empty when files are attached."`
	ReplyToMessageID string   `json:"reply_to_message_id,omitempty" jsonschema:"Quote this message (a quoted reply). A message_id from read_messages in the same chat; it must have come over encrypted Messenger."`
	AttachmentPaths  []string `json:"attachment_paths,omitempty" jsonschema:"Absolute paths of local files to send after the text, each as its own message: photos (JPEG, PNG, GIF, WebP), videos (MP4, MOV), audio or PDF. At most 10 files, 25 MB each. Hidden files and mezzenger's own data are refused."`
	DraftID          int64    `json:"draft_id,omitempty" jsonschema:"Set with revision to replace an existing message draft."`
	Revision         int64    `json:"revision,omitempty" jsonschema:"The current revision of the draft you are editing."`
}

type draftFileView struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Mime   string `json:"mime"`
	Kind   string `json:"kind"`
	Size   int64  `json:"size"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
}

type draftView struct {
	ID         int64           `json:"draft_id"`
	Revision   int64           `json:"revision"`
	Action     string          `json:"action"`
	ChatID     string          `json:"chat_id"`
	ChatName   string          `json:"chat_name,omitempty"`
	Kind       string          `json:"chat_kind,omitempty"`
	Text       string          `json:"text"`
	ReplyTo    string          `json:"reply_to_message_id,omitempty"`
	Target     string          `json:"message_id,omitempty"`
	Emoji      *string         `json:"emoji,omitempty"`
	Files      []draftFileView `json:"files,omitempty"`
	State      string          `json:"state"`
	UpdatedAt  string          `json:"updated_at"`
	ExpiresAt  string          `json:"expires_at,omitempty"`
	Expired    bool            `json:"expired,omitempty"`
	MessageID  string          `json:"sent_message_id,omitempty"`
	MessageIDs []string        `json:"sent_message_ids,omitempty"`
	Preview    string          `json:"preview,omitempty"`
}

func (s *server) draftView(d store.ReplyDraft, c store.Chat) draftView {
	v := draftView{
		ID: d.ID, Revision: d.Revision, Action: d.Action, ChatID: d.ChatID, ChatName: c.Name, Kind: c.Kind, Text: d.Text,
		ReplyTo: d.ReplyTo, Target: d.Target, State: d.State, UpdatedAt: s.when(d.UpdatedMS), MessageID: d.SentMessageID,
	}
	if d.Action == store.ActionReaction {
		e := d.Emoji
		v.Emoji = &e
	}
	if d.State == store.DraftPending || d.State == store.DraftApproved {
		v.ExpiresAt = s.when(time.UnixMilli(d.RevisedMS).Add(store.DraftTTL).UnixMilli())
		v.Expired = d.Expired(time.Now())
	}
	if d.State == store.DraftSent || d.State == store.DraftUncertain {
		v.MessageIDs = d.PartIDs
	}
	for _, f := range d.Files {
		v.Files = append(v.Files, draftFileView{Name: f.Name, Path: f.Path, Mime: f.Mime, Kind: f.Kind, Size: f.Size, Width: f.Width, Height: f.Height})
	}
	return v
}

// draftResult is the preview a draft tool returns: the approval text, the
// structured draft and a thumbnail per attached photo.
func (s *server) draftResult(ctx context.Context, draft store.ReplyDraft, thumbs [][]byte, note string) (*mcp.CallToolResult, draftView, error) {
	chat, err := s.store.Chat(ctx, draft.ChatID)
	if err != nil {
		return nil, draftView{}, fmt.Errorf("draft %d was saved; read its conversation: %w", draft.ID, err)
	}
	preview := s.store.DescribeDraft(ctx, draft, *chat, s.loc)
	view := s.draftView(draft, *chat)
	view.Preview = preview
	text := preview + "\nSaved locally."
	if note != "" {
		text += " " + note
	}
	res := textResult(text + s.groupSendNote(chat.ReplyRecipient()))
	for _, t := range thumbs {
		if len(t) > 0 {
			res.Content = append(res.Content, &mcp.ImageContent{MIMEType: "image/jpeg", Data: t})
		}
	}
	return res, view, nil
}

// dataDir is the absolute directory of the archive, which attachments may
// not come from. A relative -db is resolved against the working directory.
func (s *server) dataDir() string {
	if s.opts.DBPath == "" {
		return ""
	}
	dir, err := filepath.Abs(filepath.Dir(s.opts.DBPath))
	if err != nil {
		// Fail closed: the root is never a valid attachment folder.
		return string(filepath.Separator)
	}
	return dir
}

func (s *server) saveReplyDraft(ctx context.Context, req *mcp.CallToolRequest, in saveDraftInput) (*mcp.CallToolResult, draftView, error) {
	if len(in.AttachmentPaths) > 0 && isRemoteClient(req) {
		return nil, draftView{}, errors.New("attachment_paths requires a trusted local client")
	}
	if len(in.AttachmentPaths) > store.MaxDraftFiles {
		return nil, draftView{}, fmt.Errorf("at most %d files per message", store.MaxDraftFiles)
	}
	var files []store.DraftFile
	var thumbs [][]byte
	var total int64
	for _, p := range in.AttachmentPaths {
		f, thumb, err := inspectDraftFile(p, s.dataDir())
		if err != nil {
			return nil, draftView{}, fmt.Errorf("attachment %w", err)
		}
		total += f.Size
		files = append(files, f)
		thumbs = append(thumbs, thumb)
	}
	if total > 4*store.MaxDraftFileBytes {
		return nil, draftView{}, errors.New("the attached files add up to more than 100 MB; send them in several drafts")
	}
	draft, err := s.store.SaveDraft(ctx, store.DraftInput{
		ID: in.DraftID, Revision: in.Revision, ChatID: in.ChatID, Action: store.ActionMessage,
		Text: in.Text, ReplyTo: in.ReplyToMessageID, Files: files,
	})
	if err != nil {
		return nil, draftView{}, err
	}
	note := ""
	if s.opts.AllowSend {
		note = s.draftHint(req, draft.Action)
	}
	return s.draftResult(ctx, draft, thumbs, note)
}

type reactInput struct {
	ChatID    string `json:"chat_id" jsonschema:"Conversation of the message."`
	MessageID string `json:"message_id" jsonschema:"Message to react to, from read_messages or search_messages."`
	Emoji     string `json:"emoji" jsonschema:"One emoji, for example ❤️, 👍, 😂, 😮, 😢 or 🙏. An empty string removes your reaction."`
}

func (s *server) reactToMessage(ctx context.Context, req *mcp.CallToolRequest, in reactInput) (*mcp.CallToolResult, draftView, error) {
	draft, err := s.store.SaveDraft(ctx, store.DraftInput{ChatID: in.ChatID, Action: store.ActionReaction, Target: in.MessageID, Emoji: in.Emoji})
	if err != nil {
		return nil, draftView{}, err
	}
	return s.draftResult(ctx, draft, nil, s.draftHint(req, draft.Action))
}

type editInput struct {
	ChatID    string `json:"chat_id" jsonschema:"Conversation of the message."`
	MessageID string `json:"message_id" jsonschema:"One of your own messages, from read_messages."`
	Text      string `json:"text" jsonschema:"The complete new text, at most 4000 characters."`
}

func (s *server) editMessage(ctx context.Context, req *mcp.CallToolRequest, in editInput) (*mcp.CallToolResult, draftView, error) {
	draft, err := s.store.SaveDraft(ctx, store.DraftInput{ChatID: in.ChatID, Action: store.ActionEdit, Target: in.MessageID, Text: in.Text})
	if err != nil {
		return nil, draftView{}, err
	}
	return s.draftResult(ctx, draft, nil, s.draftHint(req, draft.Action))
}

type unsendInput struct {
	ChatID    string `json:"chat_id" jsonschema:"Conversation of the message."`
	MessageID string `json:"message_id" jsonschema:"One of your own messages, from read_messages."`
}

func (s *server) unsendMessage(ctx context.Context, req *mcp.CallToolRequest, in unsendInput) (*mcp.CallToolResult, draftView, error) {
	draft, err := s.store.SaveDraft(ctx, store.DraftInput{ChatID: in.ChatID, Action: store.ActionUnsend, Target: in.MessageID})
	if err != nil {
		return nil, draftView{}, err
	}
	return s.draftResult(ctx, draft, nil, s.draftHint(req, draft.Action))
}

type listDraftsInput struct {
	DraftID int64 `json:"draft_id,omitempty" jsonschema:"Retrieve one saved draft by id. Omit to list unfinished drafts."`
	Limit   int   `json:"limit,omitempty" jsonschema:"Maximum drafts to list (1-25, default 10)."`
}

type listDraftsOutput struct {
	Drafts []draftView `json:"drafts"`
}

func (s *server) listReplyDrafts(ctx context.Context, req *mcp.CallToolRequest, in listDraftsInput) (*mcp.CallToolResult, listDraftsOutput, error) {
	var drafts []store.ReplyDraft
	if in.DraftID != 0 {
		draft, err := s.store.ReplyDraft(ctx, in.DraftID)
		if err != nil {
			return nil, listDraftsOutput{}, err
		}
		drafts = []store.ReplyDraft{draft}
	} else {
		var err error
		drafts, err = s.store.ListReplyDrafts(ctx, clampInt(in.Limit, 10, 25))
		if err != nil {
			return nil, listDraftsOutput{}, err
		}
	}
	ids := make([]string, 0, len(drafts))
	for _, draft := range drafts {
		ids = append(ids, draft.ChatID)
	}
	chats, err := s.store.ChatsByID(ctx, ids)
	if err != nil {
		return nil, listDraftsOutput{}, err
	}
	out := listDraftsOutput{Drafts: make([]draftView, 0, len(drafts))}
	var b strings.Builder
	if len(drafts) == 0 {
		b.WriteString("No unfinished drafts.")
	}
	now := time.Now()
	remote := isRemoteClient(req)
	for _, draft := range drafts {
		if remote {
			for i := range draft.Files {
				draft.Files[i].Path = ""
			}
		}
		chat := chats[draft.ChatID]
		chat.ID = draft.ChatID // Keep the original id if the conversation was removed.
		out.Drafts = append(out.Drafts, s.draftView(draft, chat))
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		state := draft.State
		if (state == store.DraftPending || state == store.DraftApproved) && draft.Expired(now) {
			state += " (expired; save it again to send)"
		}
		fmt.Fprintf(&b, "%s\nState: %s", s.store.DescribeDraft(ctx, draft, chat, s.loc), state)
		if len(draft.PartIDs) > 0 && (draft.State == store.DraftSent || draft.State == store.DraftUncertain) {
			fmt.Fprintf(&b, "\nmessage_ids=%s", strings.Join(draft.PartIDs, ","))
		}
	}
	return textResult(b.String()), out, nil
}

type sendMessageInput struct {
	DraftID  int64 `json:"draft_id" jsonschema:"Saved draft id from save_reply_draft, react_to_message, edit_message, unsend_message or list_reply_drafts."`
	Revision int64 `json:"revision" jsonschema:"Exact revision to approve and send."`
}

type sendMessageOutput struct {
	DraftID    int64    `json:"draft_id"`
	Revision   int64    `json:"revision"`
	Action     string   `json:"action"`
	ChatID     string   `json:"chat_id"`
	ChatName   string   `json:"chat_name,omitempty"`
	MessageID  string   `json:"message_id"`
	MessageIDs []string `json:"message_ids,omitempty"`
	Text       string   `json:"text"`
	SentAt     string   `json:"sent_at"`
	SentAtMS   int64    `json:"sent_at_ms"`
}

// executorFor returns the live client that can send drafts other than plain
// text, or nil.
func (s *server) executorFor() draftExecutor {
	if slot, ok := s.live.(*LiveSlot); ok {
		if !slot.CanExecute() {
			return nil
		}
		return slot
	}
	if ex, ok := s.live.(draftExecutor); ok {
		return ex
	}
	return nil
}

func (s *server) sendMessage(ctx context.Context, req *mcp.CallToolRequest, in sendMessageInput) (*mcp.CallToolResult, sendMessageOutput, error) {
	if !s.opts.AllowSend {
		return nil, sendMessageOutput{}, errors.New("sending is disabled; restart with -allow-send or MEZZENGER_ALLOW_SEND=1")
	}
	draft, err := s.store.ReplyDraft(ctx, in.DraftID)
	if err != nil {
		return nil, sendMessageOutput{}, err
	}
	if draft.Revision != in.Revision {
		return nil, sendMessageOutput{}, store.ErrDraftChanged
	}
	switch draft.State {
	case store.DraftSent:
		return s.sentDraft(draft, "", true)
	case store.DraftSending, store.DraftUncertain:
		return nil, sendMessageOutput{}, errors.New("this draft has a delivery attempt; check Messenger before retrying the text")
	}
	if len(draft.Files) > 0 && isRemoteClient(req) {
		return nil, sendMessageOutput{}, errors.New("sending drafts with local files requires a trusted local client")
	}
	if draft.Expired(time.Now()) {
		return nil, sendMessageOutput{}, store.ErrDraftExpired
	}
	if s.live == nil || !s.live.Ready() {
		return nil, sendMessageOutput{}, fmt.Errorf("%s; the draft is saved", s.liveDownText())
	}
	if st, ok := s.live.(liveState); ok {
		if _, expired, _ := st.LiveStatus(); expired {
			return nil, sendMessageOutput{}, fmt.Errorf("%s; the draft is saved", s.liveDownText())
		}
	}
	var executor draftExecutor
	if !draft.Plain() {
		if executor = s.executorFor(); executor == nil {
			return nil, sendMessageOutput{}, errors.New("this live client can only send plain text; the draft is saved")
		}
	}
	chat, err := s.store.Chat(ctx, draft.ChatID)
	if err != nil {
		return nil, sendMessageOutput{}, err
	}
	recipient := chat.ReplyRecipient()
	if !recipient.Linked() {
		return nil, sendMessageOutput{}, errors.New("this conversation has no live link yet (or it is not end-to-end encrypted on Messenger); the draft is saved")
	}
	if err := s.checkSendPolicy(ctx, recipient); err != nil {
		return nil, sendMessageOutput{}, err
	}
	// A file that changed since the user saw the preview is refused before
	// anyone is asked or anything is claimed. The sender checks it again.
	for _, f := range draft.Files {
		cur, _, err := inspectDraftFile(f.Path, s.dataDir())
		if err != nil {
			return nil, sendMessageOutput{}, fmt.Errorf("attachment %w; save the draft again", err)
		}
		if cur.SHA256 != f.SHA256 || cur.Size != f.Size {
			return nil, sendMessageOutput{}, fmt.Errorf("file %q changed since the draft was saved; save the draft again", f.Name)
		}
	}
	// "stored": approved before this call, by approve-draft in a terminal or by
	// a client prompt whose send was then not attempted or hit the limit.
	approvedVia := "stored"
	claim := s.store.ClaimReplyDraftWithinLimit
	forcePrompt := s.opts.Send.ClientApprovalOnly || approvalRequired(req)
	switch {
	case s.opts.Send.skipsApproval(draft.Action) && !forcePrompt:
		approvedVia = "policy"
		claim = s.store.ClaimReplyDraftByPolicy
	case forcePrompt || !draft.ApprovedFor(recipient):
		approvedVia = "client"
		next, err := s.requestDraftApproval(ctx, req, draft, *chat)
		if err != nil || next != nil {
			return next, sendMessageOutput{}, err
		}
		draft, err = s.store.ApproveReplyDraft(ctx, draft, recipient)
		if err != nil {
			return nil, sendMessageOutput{}, err
		}
	}
	// One Messenger id per part, chosen before sending and stored with the
	// claim, so a crash leaves the ids that may have gone out.
	draft.PartIDs = make([]string, live.PartCount(draft))
	for i := range draft.PartIDs {
		draft.PartIDs[i] = live.NewMessageID()
	}
	// The prompt can take minutes and other sends may run meanwhile: the
	// budget is checked again in the same statement that claims the draft.
	limit := s.opts.Send.maxPerHour()
	if draft.Expired(time.Now()) {
		return nil, sendMessageOutput{}, store.ErrDraftExpired
	}
	if n := len(draft.PartIDs); n > limit {
		return nil, sendMessageOutput{}, fmt.Errorf("this draft is %d Messenger messages (text plus each file) and the limit is %d an hour; send fewer files per draft or raise MEZZENGER_SEND_MAX_PER_HOUR. The draft is saved", n, limit)
	}
	draft, err = claim(ctx, draft, recipient, time.Now().Add(-time.Hour).UnixMilli(), limit)
	if errors.Is(err, store.ErrSendLimit) {
		return nil, sendMessageOutput{}, fmt.Errorf("%w. The draft is saved; try again later", err)
	}
	if err != nil {
		return nil, sendMessageOutput{}, err
	}
	var ids []string
	var sendErr error
	if draft.Plain() {
		var id string
		id, sendErr = s.live.SendApproved(ctx, recipient, draft.Text)
		if id != "" {
			ids = []string{id}
		}
	} else {
		ids, sendErr = executor.ExecuteDraft(ctx, recipient, draft, draft.PartIDs)
	}
	if sendErr == nil && len(ids) == 0 {
		sendErr = errors.New("Messenger returned no receipt")
	}
	state := store.DraftSent
	switch {
	case errors.Is(sendErr, store.ErrReplyNotSent) && len(ids) == 0:
		state = store.DraftApproved
	case sendErr != nil:
		state = store.DraftUncertain
	}
	// The client may have canceled while delivery was in flight.
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 6*time.Second)
	defer cancel()
	var journalErr error
	if state != store.DraftApproved {
		rec := s.journalRecord(finishCtx, draft, *chat, state, ids, approvedVia, sendErr)
		if journalErr = s.journalSend(rec); journalErr != nil && s.opts.Logger != nil {
			s.opts.Logger.Warn("send journal write failed", "error", journalErr)
		}
	}
	draft, err = s.store.FinishDraft(finishCtx, draft, state, ids)
	if err != nil {
		return nil, sendMessageOutput{}, fmt.Errorf("could not record the delivery outcome; check Messenger before retrying: %w", err)
	}
	switch state {
	case store.DraftApproved:
		return nil, sendMessageOutput{}, fmt.Errorf("the draft is saved: %w", sendErr)
	case store.DraftUncertain:
		warn := ""
		if journalErr != nil {
			warn = "; the send journal could not be written: " + journalErr.Error()
		}
		partial := ""
		if len(ids) > 0 {
			partial = fmt.Sprintf(" %d of %d parts were accepted (message_ids=%s);", len(ids), live.PartCount(draft), strings.Join(ids, ","))
		}
		return nil, sendMessageOutput{}, fmt.Errorf("delivery is uncertain (%v);%s check Messenger before sending this again%s", sendErr, partial, warn)
	default:
		res, out, err := s.sentDraft(draft, recipient.Name, false)
		if journalErr != nil && err == nil {
			res = textResult(resultTextOf(res) + "\nWarning: the send journal could not be written: " + journalErr.Error())
		}
		return res, out, err
	}
}

func (s *server) journalRecord(ctx context.Context, d store.ReplyDraft, chat store.Chat, state string, ids []string, approvedVia string, sendErr error) sendRecord {
	r := chat.ReplyRecipient()
	audience, _ := s.store.ChatAudience(ctx, chat)
	rec := sendRecord{
		Time: time.Now().In(s.loc).Format(time.RFC3339), Outcome: state, Action: d.Action, DraftID: d.ID, Revision: d.Revision,
		ChatID: r.ChatID, Recipient: r.Name, Kind: r.Kind, Audience: audience.People, Text: d.Text,
		ReplyTo: d.ReplyTo, Target: d.Target, MessageIDs: ids, ApprovedVia: approvedVia,
	}
	if d.Action == store.ActionReaction {
		e := d.Emoji
		rec.Emoji = &e
	}
	if len(ids) > 0 {
		rec.MessageID = ids[0]
	}
	for _, f := range d.Files {
		rec.Files = append(rec.Files, journalFile{Name: f.Name, Path: f.Path, Mime: f.Mime, Size: f.Size, SHA256: f.SHA256})
	}
	if sendErr != nil {
		rec.Error = sendErr.Error()
	}
	return rec
}

func (s *server) requestDraftApproval(ctx context.Context, req *mcp.CallToolRequest, draft store.ReplyDraft, chat store.Chat) (*mcp.CallToolResult, error) {
	recipient := chat.ReplyRecipient()
	terminal := fmt.Sprintf("approve it in a terminal with mezzenger approve-draft -id %d -revision %d (use the server's -db)", draft.ID, draft.Revision)
	if s.opts.Send.ClientApprovalOnly || approvalRequired(req) {
		terminal = "this server only accepts approval from the user in the MCP client, and nobody could answer here"
	}
	message := approvalQuestion(draft) + "\n\n" + s.store.DescribeDraft(ctx, draft, chat, s.loc)
	state := func(sessionID string, expires int64) string {
		return s.draftApprovalState(draft, recipient, sessionID, expires)
	}
	return s.requestUserApproval(ctx, req, message, terminal, "approve_reply", state,
		"approval expired or the recipient changed; reopen the draft and approve it again",
		"not confirmed; the draft is saved")
}

func approvalQuestion(d store.ReplyDraft) string {
	switch d.Action {
	case store.ActionReaction:
		return "Approve this Messenger reaction?"
	case store.ActionEdit:
		return "Approve this edit of your Messenger message?"
	case store.ActionUnsend:
		return "Approve unsending this Messenger message for everyone?"
	}
	if len(d.Files) > 0 {
		return "Approve this exact Messenger message and its files?"
	}
	return "Approve this exact Messenger reply?"
}

// Modern MCP retries carry client-supplied state. Authenticate the exact
// revision, content and recipient shown in the original confirmation.
func (s *server) draftApprovalState(d store.ReplyDraft, r store.ReplyRecipient, sessionID string, expires int64) string {
	mac := hmac.New(sha256.New, []byte(s.draftApprovalKey))
	fmt.Fprintf(mac, "reply-draft/%d/%q/%d/%d/%q/%q/%q/%q/%q/%d/%t/%q/%q/%q/%q",
		expires, sessionID, d.ID, d.Revision, d.Text, r.ChatID, r.Name, r.Kind, r.LiveJID, r.ThreadKey, r.LinkConfirmed,
		d.Action, d.ReplyTo, d.Target, d.Emoji)
	for _, f := range d.Files {
		fmt.Fprintf(mac, "/%q/%s/%d", f.Path, f.SHA256, f.Size)
	}
	return strconv.FormatInt(expires, 10) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *server) sentDraft(draft store.ReplyDraft, name string, repeat bool) (*mcp.CallToolResult, sendMessageOutput, error) {
	out := sendMessageOutput{
		DraftID: draft.ID, Revision: draft.Revision, Action: draft.Action, ChatID: draft.ChatID, ChatName: name, MessageID: draft.SentMessageID,
		Text: draft.Text, SentAt: s.when(draft.UpdatedMS), SentAtMS: draft.UpdatedMS,
	}
	if len(draft.PartIDs) > 1 {
		out.MessageIDs = draft.PartIDs
	}
	ids := out.MessageID
	if len(out.MessageIDs) > 1 {
		ids = strings.Join(out.MessageIDs, ",")
	}
	if repeat {
		return textResult(fmt.Sprintf("Draft %d was already sent to %s.\nmessage_id=%s", out.DraftID, out.ChatID, ids)), out, nil
	}
	var text string
	switch draft.Action {
	case store.ActionReaction:
		if draft.Emoji == "" {
			text = fmt.Sprintf("Removed your reaction in %s (%s) from message %s.", displayName(name), out.ChatID, draft.Target)
		} else {
			text = fmt.Sprintf("Reacted %s in %s (%s) to message %s.", draft.Emoji, displayName(name), out.ChatID, draft.Target)
		}
	case store.ActionEdit:
		text = fmt.Sprintf("Edited message %s in %s (%s):\n%s", draft.Target, displayName(name), out.ChatID, out.Text)
	case store.ActionUnsend:
		text = fmt.Sprintf("Unsent message %s in %s (%s).", draft.Target, displayName(name), out.ChatID)
	default:
		text = fmt.Sprintf("Sent to %s (%s):\n%s", displayName(name), out.ChatID, out.Text)
		if n := len(draft.Files); n > 0 {
			text += fmt.Sprintf("\n+ %s", count(n, "file", "files"))
		}
		text += "\nmessage_id=" + ids
	}
	return textResult(text), out, nil
}
