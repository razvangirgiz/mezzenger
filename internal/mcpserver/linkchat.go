package mcpserver

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func (s *server) addLinkChatTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "link_chat", Title: "Confirm and merge a live conversation",
		Description: "Permanently confirm that one archive conversation and one separate live conversation are the same Messenger thread, then merge the live conversation into the archive id. " +
			"Use this only when the two are already known to the user. Display names and participant names are not proof. The approval shows the exact Facebook id or live JID; the user must verify it in Messenger before accepting. " +
			"The archive conversation is kept, messages/participants/labels/facts/drafts/media work move from the live conversation, and for a one-to-one chat the archive person's identity is merged into the confirmed Facebook id.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(false)},
	}, s.linkChat)
}

type linkChatInput struct {
	ArchiveChatID string `json:"archive_chat_id" jsonschema:"Archive conversation id to keep, for example fb:inbox/maria-popescu or fb:archive:130."`
	LiveChatID    string `json:"live_chat_id" jsonschema:"Separate live conversation id to merge, for example fb:live:100000000000077 or fb:live:group:900000000000001@g.us."`
}

type identityMergeOutput struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type linkChatOutput struct {
	ChatID          string                `json:"chat_id"`
	MergedChatID    string                `json:"merged_chat_id"`
	Kind            string                `json:"kind"`
	Name            string                `json:"name"`
	LiveDestination string                `json:"live_destination"`
	MovedMessages   int                   `json:"moved_messages"`
	IdentityMerges  []identityMergeOutput `json:"identity_merges,omitempty"`
}

func (s *server) linkChat(ctx context.Context, req *mcp.CallToolRequest, in linkChatInput) (*mcp.CallToolResult, linkChatOutput, error) {
	preview, err := s.store.ChatLinkPreview(ctx, in.ArchiveChatID, in.LiveChatID)
	if err != nil {
		return nil, linkChatOutput{}, err
	}
	terminal := fmt.Sprintf("confirm it in a terminal with mezzenger link-chat -archive %q -live %q (use the server's -db)", preview.Archive.ID, preview.Live.ID)
	message := "Link these Messenger conversations permanently?\n\n" + preview.Describe() +
		"\n\nDisplay names and participant names are not proof. Approve only after verifying this exact live destination in Messenger yourself."
	state := func(sessionID string, expires int64) string {
		return s.linkApprovalState(preview, sessionID, expires)
	}
	res, err := s.requestUserApproval(ctx, req, message, terminal, "approve_link", state,
		"link confirmation expired or the conversations changed; call link_chat again",
		"not confirmed; the conversations were not linked")
	if res != nil || err != nil {
		return res, linkChatOutput{}, err
	}
	linked, err := s.store.LinkChatConfirmed(ctx, preview)
	if err != nil {
		return nil, linkChatOutput{}, err
	}
	chat, err := s.store.Chat(ctx, linked.ChatID)
	if err != nil {
		return nil, linkChatOutput{}, err
	}
	destination := chat.LiveDestination()
	out := linkChatOutput{
		ChatID: linked.ChatID, MergedChatID: linked.MergedChatID, Kind: linked.Kind, Name: linked.Name,
		LiveDestination: destination, MovedMessages: linked.MovedMessages,
	}
	for _, link := range linked.IdentityLinks {
		out.IdentityMerges = append(out.IdentityMerges, identityMergeOutput{From: link.From, To: link.To})
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Linked %s into %s (%s).", linked.MergedChatID, linked.ChatID, displayName(linked.Name))
	if destination != "" {
		fmt.Fprintf(&b, "\nLive destination: %s", destination)
	}
	fmt.Fprintf(&b, "\nMoved %s.", count(linked.MovedMessages, "message", "messages"))
	for _, merge := range out.IdentityMerges {
		fmt.Fprintf(&b, "\nMerged archive identity %s into %s.", merge.From, merge.To)
	}
	return textResult(b.String()), out, nil
}

// Modern MCP retries carry client-supplied state. Authenticate the exact pair
// and live destination shown in the original confirmation.
func (s *server) linkApprovalState(p store.ChatLinkPreview, sessionID string, expires int64) string {
	mac := hmac.New(sha256.New, []byte(s.draftApprovalKey))
	fmt.Fprintf(mac, "link-chat/%d/%q/%q/%q/%q/%q/%q/%q/%q/%d/%q",
		expires, sessionID, p.Archive.ID, p.Archive.Name, p.Archive.Kind,
		p.Live.ID, p.Live.Name, p.Live.Kind, p.Live.LiveJID, p.Live.FBThreadKey, p.Live.LiveDestination())
	return strconv.FormatInt(expires, 10) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
