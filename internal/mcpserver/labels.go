package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func (s *server) addLabelTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:  "set_chat_label",
		Title: "Label a conversation",
		Description: "Add a local tag to a conversation, such as adopters, leads or personal. " +
			"The tag is stored in this archive only. Adding the same tag again changes nothing.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: boolPtr(false),
			IdempotentHint:  true,
			OpenWorldHint:   boolPtr(false),
		},
	}, s.setChatLabel)

	mcp.AddTool(srv, &mcp.Tool{
		Name:  "remove_chat_label",
		Title: "Remove a conversation label",
		Description: "Remove a local tag from a conversation. Removing a tag that is not set changes nothing. " +
			"Nothing is sent to Facebook.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: boolPtr(false),
			IdempotentHint:  true,
			OpenWorldHint:   boolPtr(false),
		},
	}, s.removeChatLabel)
}

type labelInput struct {
	ChatID string `json:"chat_id" jsonschema:"Conversation id from catch_up, list_chats or find_contacts."`
	Label  string `json:"label" jsonschema:"Tag to add or remove. Spaces become hyphens. Letters, digits, hyphens and underscores only, up to 32 characters."`
}

type labelOutput struct {
	ChatID string   `json:"chat_id"`
	Label  string   `json:"label"`
	Labels []string `json:"labels"`
}

func (s *server) setChatLabel(ctx context.Context, _ *mcp.CallToolRequest, in labelInput) (*mcp.CallToolResult, labelOutput, error) {
	return s.changeLabel(ctx, in, true)
}

func (s *server) removeChatLabel(ctx context.Context, _ *mcp.CallToolRequest, in labelInput) (*mcp.CallToolResult, labelOutput, error) {
	return s.changeLabel(ctx, in, false)
}

func (s *server) changeLabel(ctx context.Context, in labelInput, add bool) (*mcp.CallToolResult, labelOutput, error) {
	chatID := strings.TrimSpace(in.ChatID)
	if chatID == "" {
		return nil, labelOutput{}, errors.New("chat_id is required; use find_contacts or list_chats to get one")
	}
	var (
		labels []string
		err    error
	)
	if add {
		labels, err = s.store.SetChatLabel(ctx, chatID, in.Label)
	} else {
		labels, err = s.store.RemoveChatLabel(ctx, chatID, in.Label)
	}
	if errors.Is(err, store.ErrNotFound) {
		return nil, labelOutput{}, fmt.Errorf("chat_id %q not found; use find_contacts or list_chats to get a valid one", chatID)
	}
	if err != nil {
		return nil, labelOutput{}, err
	}
	normalized, err := store.NormalizeLabel(in.Label)
	if err != nil {
		return nil, labelOutput{}, err
	}
	out := labelOutput{ChatID: chatID, Label: normalized, Labels: labels}
	verb := "added"
	if !add {
		verb = "removed"
	}
	text := fmt.Sprintf("Label %q %s on %s. Labels: %s.", normalized, verb, chatID, labelList(labels))
	return textResult(text), out, nil
}

func labelList(labels []string) string {
	if len(labels) == 0 {
		return "(none)"
	}
	return strings.Join(labels, ", ")
}
