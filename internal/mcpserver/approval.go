package mcpserver

import (
	"context"
	"crypto/hmac"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// requestUserApproval shows one exact operation to the user through client
// elicitation. Modern MCP carries the approved form back as input responses;
// requestState authenticates that the response belongs to the operation and
// session originally shown. A nil result means the user accepted.
func (s *server) requestUserApproval(ctx context.Context, req *mcp.CallToolRequest, message, terminal, requestKey string, stateFor func(sessionID string, expires int64) string, expiredError, declinedError string) (*mcp.CallToolResult, error) {
	if req == nil {
		return nil, fmt.Errorf("not confirmed; %s", terminal)
	}
	caps := req.ClientCapabilities()
	if caps == nil || caps.Elicitation == nil || caps.Elicitation.Form == nil && caps.Elicitation.URL != nil {
		return nil, fmt.Errorf("not confirmed; %s", terminal)
	}
	form := &mcp.ElicitParams{
		Mode:    "form",
		Message: message,
		// No fields: pressing accept on this message is the approval. Hermes
		// answers accept with empty content; a checkbox with a default would
		// be filled with false by the SDK. A client that still sends
		// approve=false refuses; approve=true keeps working.
		RequestedSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
	}
	var result *mcp.ElicitResult
	if req.ProtocolVersion() >= "2026-07-28" {
		sessionID := ""
		if req.Session != nil {
			sessionID = req.Session.ID()
		}
		if len(req.Params.InputResponses) == 0 && req.Params.RequestState == "" {
			expires := time.Now().Add(5 * time.Minute).Unix()
			return &mcp.CallToolResult{
				InputRequests: mcp.InputRequestMap{requestKey: form},
				RequestState:  stateFor(sessionID, expires),
			}, nil
		}
		state := req.Params.RequestState
		expiry, _, _ := strings.Cut(state, ".")
		expires, err := strconv.ParseInt(expiry, 10, 64)
		if err != nil || expires < time.Now().Unix() ||
			!hmac.Equal([]byte(state), []byte(stateFor(sessionID, expires))) {
			return nil, errors.New(expiredError)
		}
		result, _ = req.Params.InputResponses[requestKey].(*mcp.ElicitResult)
	} else {
		if req.Session == nil {
			return nil, fmt.Errorf("not confirmed; %s", terminal)
		}
		var err error
		result, err = req.Session.Elicit(ctx, form)
		if err != nil {
			return nil, fmt.Errorf("could not request confirmation; %s: %w", terminal, err)
		}
	}
	if !approvalAccepted(result) {
		return nil, errors.New(declinedError)
	}
	return nil, nil
}
