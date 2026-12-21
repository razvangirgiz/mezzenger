package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

func (s *server) addWorkInboxTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:  "work_inbox",
		Title: "See who is waiting for a reply",
		Description: "Find recent questions and explicit requests in direct conversations that likely still need a reply, " +
			"even when read, plus saved open next steps. Includes the source message and live status.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, s.workInbox)
}

type workInboxInput struct {
	Days  int `json:"days,omitempty" jsonschema:"Look back this many days for questions (1-365; default 30). Saved open steps have no time filter."`
	Limit int `json:"limit,omitempty" jsonschema:"Maximum conversations and maximum contacts with open steps (1-50; default 20)."`
}

type workReply struct {
	ChatID   string     `json:"chat_id"`
	ChatName string     `json:"chat_name"`
	Reason   string     `json:"reason"`
	Waiting  string     `json:"waiting"`
	Message  messageRef `json:"message"`
}

type workInboxOutput struct {
	Source        inboxSource      `json:"source"`
	ReplyNeeded   []workReply      `json:"reply_needed"`
	OpenNextSteps []waitingContact `json:"open_next_steps"`
}

func (s *server) workInbox(ctx context.Context, _ *mcp.CallToolRequest, in workInboxInput) (*mcp.CallToolResult, workInboxOutput, error) {
	days := clampInt(in.Days, 30, 365)
	limit := clampInt(in.Limit, 20, 50)
	now := time.Now()
	replies, err := s.store.ReplyCandidates(ctx, now.AddDate(0, 0, -days).UnixMilli(), limit)
	if err != nil {
		return nil, workInboxOutput{}, fmt.Errorf("read possible replies: %w", err)
	}
	steps, err := s.openNextStepViews(ctx, limit)
	if err != nil {
		return nil, workInboxOutput{}, fmt.Errorf("read open next steps: %w", err)
	}
	messages := make([]store.Message, 0, len(replies))
	for _, reply := range replies {
		messages = append(messages, reply.Message)
	}
	names, err := s.senderNames(ctx, messages)
	if err != nil {
		return nil, workInboxOutput{}, fmt.Errorf("read sender names: %w", err)
	}
	out := workInboxOutput{
		Source: s.inboxSource(), ReplyNeeded: make([]workReply, 0, len(replies)), OpenNextSteps: steps,
	}
	for _, reply := range replies {
		reason := "An incoming question without a newer reply"
		if !strings.Contains(reply.Text, "?") {
			reason = "An incoming " + strings.ReplaceAll(reply.Intent, "_", " ") + " without a newer reply"
		}
		out.ReplyNeeded = append(out.ReplyNeeded, workReply{
			ChatID: reply.ChatID, ChatName: reply.ChatName, Reason: reason, Waiting: messageAge(now, reply.TS),
			Message: s.snippetView(reply.Message, names, snippetRunes),
		})
	}
	var b strings.Builder
	b.WriteString(out.Source.text())
	fmt.Fprintf(&b, "\n\nLikely needs a reply (last %d days): %d.", days, len(out.ReplyNeeded))
	for _, reply := range out.ReplyNeeded {
		fmt.Fprintf(&b, "\n\n- %s (%s), %s\n  %s\n  %s [message_id=%s]",
			displayName(reply.ChatName), reply.ChatID, reply.Waiting, reply.Reason,
			displaySnippet(reply.Message), reply.Message.ID)
	}
	b.WriteString("\n\n" + renderOpenNextSteps(listOpenNextStepsOutput{Contacts: steps}))
	return textResult(b.String()), out, nil
}
