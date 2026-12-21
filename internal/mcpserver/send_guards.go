package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

// DefaultSendMaxPerHour is the send budget when the operator sets none.
const DefaultSendMaxPerHour = 10

// SendPolicy is what send_message checks before it asks the user and again
// before it sends.
type SendPolicy struct {
	// GroupsOff refuses every group chat (MEZZENGER_SEND_GROUPS=off).
	// Groups are allowed by default; the approval prompt says it is a group
	// and how many people will see the message.
	GroupsOff bool
	// AllowGroups, when set, is the only group chat ids that may receive a
	// write. Empty allows every group unless GroupsOff.
	AllowGroups []string
	// ReactionsWithoutApproval skips the approval prompt for reaction
	// drafts only (MEZZENGER_REACT_WITHOUT_APPROVAL=1). Off by default: a
	// reaction is approved like any other write.
	ReactionsWithoutApproval bool
	// WithoutApproval sends every saved draft (message, files, reaction,
	// edit, unsend) without asking: -send-without-approval or
	// MEZZENGER_SEND_WITHOUT_APPROVAL=1. Off by default. For a trusted
	// client that cannot answer prompts. Drafts, previews, group rules, the
	// hourly limit, expiry, send-once and the journal (approved_via: policy)
	// still apply. ClientApprovalOnly wins over it.
	WithoutApproval bool
	// MaxPerHour caps sends in any rolling hour, counted from the archive so a
	// restart does not reset it. Zero or less uses DefaultSendMaxPerHour.
	MaxPerHour int
	// ClientApprovalOnly ignores approvals stored by mezzenger approve-draft:
	// every send asks the user through the MCP client, which an unattended
	// agent cannot answer.
	ClientApprovalOnly bool
	// LogPath is the append-only JSON Lines journal of send attempts.
	// Empty means sent-messages.jsonl beside the database, or no journal
	// when the database path is unknown.
	LogPath string
}

// RequireApprovalMeta is a tools/call _meta key. When true, send_message asks
// the user even on a server started with -send-without-approval or
// MEZZENGER_REACT_WITHOUT_APPROVAL=1. A gateway that serves several clients
// from one server sets it for the clients that must keep approving. It can
// only make a send stricter.
const RequireApprovalMeta = "mezzenger/require_approval"

// RemoteClientMeta is a tools/call _meta key set by a gateway when the caller
// arrived from a remote network (e.g. Cloudflare Tunnel). Tools that read
// arbitrary local host paths (such as search_by_image's file_path) refuse them
// when true and ask for inline data_base64 instead.
const RemoteClientMeta = "mezzenger/remote_client"

func approvalRequired(req *mcp.CallToolRequest) bool {
	if req == nil || req.Params == nil {
		return false
	}
	v, ok := req.Params.Meta[RequireApprovalMeta]
	return ok && v != false
}

func isRemoteClient(req *mcp.CallToolRequest) bool {
	if req == nil {
		return false
	}
	// A known gateway remains remote even when forwarding from loopback or
	// dropping _meta. Other stdio bridges must set the marker themselves.
	if req.Extra != nil || strings.EqualFold(strings.TrimSpace(sessionClientName(req)), "mezzenger-gateway") {
		return true
	}
	if req.Params == nil {
		return false
	}
	v, ok := req.Params.Meta[RemoteClientMeta]
	return ok && v != false
}

// skipsApproval reports whether a draft with this action is sent without
// asking the user. Client approval only always asks.
func (p SendPolicy) skipsApproval(action string) bool {
	if p.ClientApprovalOnly {
		return false
	}
	return p.WithoutApproval || action == store.ActionReaction && p.ReactionsWithoutApproval
}

func (p SendPolicy) maxPerHour() int {
	if p.MaxPerHour <= 0 {
		return DefaultSendMaxPerHour
	}
	return p.MaxPerHour
}

func (p SendPolicy) groupAllowed(chatID string) bool {
	if p.GroupsOff {
		return false
	}
	if len(p.AllowGroups) == 0 {
		return true
	}
	for _, id := range p.AllowGroups {
		if id == chatID {
			return true
		}
	}
	return false
}

// SendPolicyFromEnv reads MEZZENGER_SEND_GROUPS (on or off, default on),
// MEZZENGER_SEND_ALLOW_GROUPS (comma-separated chat ids; only these groups),
// MEZZENGER_SEND_MAX_PER_HOUR, MEZZENGER_SEND_CLIENT_APPROVAL_ONLY=1,
// MEZZENGER_REACT_WITHOUT_APPROVAL=1 and MEZZENGER_SEND_WITHOUT_APPROVAL=1.
func SendPolicyFromEnv() (SendPolicy, error) {
	var p SendPolicy
	switch v := strings.ToLower(strings.TrimSpace(os.Getenv("MEZZENGER_SEND_GROUPS"))); v {
	case "", "on", "1", "true", "yes":
	case "off", "0", "false", "no":
		p.GroupsOff = true
	default:
		return p, fmt.Errorf("MEZZENGER_SEND_GROUPS=%q: want on or off", v)
	}
	p.ReactionsWithoutApproval = strings.TrimSpace(os.Getenv("MEZZENGER_REACT_WITHOUT_APPROVAL")) == "1"
	for _, id := range strings.Split(os.Getenv("MEZZENGER_SEND_ALLOW_GROUPS"), ",") {
		if id = strings.TrimSpace(id); id != "" {
			p.AllowGroups = append(p.AllowGroups, id)
		}
	}
	if raw := strings.TrimSpace(os.Getenv("MEZZENGER_SEND_MAX_PER_HOUR")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			return p, fmt.Errorf("MEZZENGER_SEND_MAX_PER_HOUR=%q: want a whole number of at least 1", raw)
		}
		p.MaxPerHour = n
	}
	p.ClientApprovalOnly = strings.TrimSpace(os.Getenv("MEZZENGER_SEND_CLIENT_APPROVAL_ONLY")) == "1"
	p.WithoutApproval = strings.TrimSpace(os.Getenv("MEZZENGER_SEND_WITHOUT_APPROVAL")) == "1"
	return p, nil
}

func (s *server) sendLogPath() string {
	if s.opts.Send.LogPath != "" {
		return s.opts.Send.LogPath
	}
	if s.opts.DBPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(s.opts.DBPath), "sent-messages.jsonl")
}

// checkSendPolicy refuses a group the operator did not allow, and a send over
// the hourly budget. It runs before the approval prompt, so the user is not
// asked about a message that would be refused. The claim re-checks the budget
// atomically (store.ClaimReplyDraftWithinLimit).
func (s *server) checkSendPolicy(ctx context.Context, r store.ReplyRecipient) error {
	if r.Kind == "group" && !s.opts.Send.groupAllowed(r.ChatID) {
		return fmt.Errorf("sending to this group is turned off in the server settings; %q is a group. The draft is saved. Only the user can change that", r.Name)
	}
	// A live association on an archive conversation is trusted only after the
	// owner confirms the exact destination. Older automatic matches used names
	// or participant names, which a sender can choose.
	if r.Linked() && !store.HasLiveChatID(r.ChatID) && !r.LinkConfirmed {
		return fmt.Errorf("%q is an archive conversation with an unconfirmed live link (%s), so nothing is sent to it", r.Name, r.LiveDestination())
	}
	limit := s.opts.Send.maxPerHour()
	n, err := s.store.CountSendAttemptsSince(ctx, time.Now().Add(-time.Hour).UnixMilli())
	if err != nil {
		return fmt.Errorf("could not check the send limit: %w", err)
	}
	if n >= limit {
		return fmt.Errorf("send limit reached: %d Messenger messages in the last hour (limit %d). The draft is saved; try again later", n, limit)
	}
	return nil
}

func (s *server) groupSendNote(r store.ReplyRecipient) string {
	if !s.opts.AllowSend || r.Kind != "group" || s.opts.Send.groupAllowed(r.ChatID) {
		return ""
	}
	return "\nNote: sending to this group is turned off in the server settings, so send_message will refuse this draft."
}

// sendRecord is one line of the send journal.
type sendRecord struct {
	Time        string        `json:"time"`
	Outcome     string        `json:"outcome"`
	Action      string        `json:"action"`
	DraftID     int64         `json:"draft_id"`
	Revision    int64         `json:"revision"`
	ChatID      string        `json:"chat_id"`
	Recipient   string        `json:"recipient"`
	Kind        string        `json:"chat_kind"`
	Audience    int           `json:"audience,omitempty"`
	Text        string        `json:"text"`
	ReplyTo     string        `json:"reply_to,omitempty"`
	Target      string        `json:"target_message_id,omitempty"`
	Emoji       *string       `json:"emoji,omitempty"`
	Files       []journalFile `json:"files,omitempty"`
	MessageID   string        `json:"message_id,omitempty"`
	MessageIDs  []string      `json:"message_ids,omitempty"`
	ApprovedVia string        `json:"approved_via"`
	Error       string        `json:"error,omitempty"`
}

type journalFile struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Mime   string `json:"mime"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// journalSend appends one line per delivery attempt that reached, or may have
// reached, Messenger. The draft row stays the source of truth; the journal is
// the human-readable audit trail and is never rewritten.
func (s *server) journalSend(rec sendRecord) error {
	path := s.sendLogPath()
	if path == "" {
		return nil
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	// The mode on OpenFile applies only on create; tighten an older file too.
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	_, werr := f.Write(append(line, '\n'))
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return werr
}

// approvalAccepted is true when the user pressed accept. Some clients (Hermes)
// answer the form with accept and no content: the button press is the
// approval. An explicit approve that is not true is a refusal.
func approvalAccepted(result *mcp.ElicitResult) bool {
	if result == nil || result.Action != "accept" {
		return false
	}
	v, ok := result.Content["approve"]
	return !ok || v == true
}

func resultTextOf(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			b.WriteString(t.Text)
		}
	}
	return b.String()
}
