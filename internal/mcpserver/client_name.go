package mcpserver

import (
	"context"
	"os"
	"regexp"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// AnswerFormat controls whether tool outputs include duplicated JSON
// structuredContent and outputSchema alongside the human-readable text.
const (
	AnswerFormatAuto = "auto"
	AnswerFormatText = "text"
	AnswerFormatFull = "full"
)

// assistantClientPatterns mirrors wazap's ASSISTANT_NAMES list: MCP clients
// driven by LLMs that read the text block and waste context tokens on
// duplicated structuredContent / outputSchema.
var assistantClientPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)^claude(?:$|[-_. ])`),
	regexp.MustCompile(`(?i)^codex`),
	regexp.MustCompile(`(?i)^cursor`),
	regexp.MustCompile(`(?i)^openai(?:$|[-_. ])`),
	regexp.MustCompile(`(?i)chatgpt`),
	regexp.MustCompile(`(?i)^gemini-cli`),
	regexp.MustCompile(`(?i)^hermes-agent(?:$|[-_. ])`),
	regexp.MustCompile(`(?i)^openclaw(?:$|[-_. ])`),
	regexp.MustCompile(`(?i)^antigravity(?:$|[-_. ])`),
	regexp.MustCompile(`(?i)^windsurf(?:$|[-_. ])`),
	regexp.MustCompile(`(?i)^opencode(?:$|[-_. ])`),
	regexp.MustCompile(`(?i)^cline(?:$|[-_. ])`),
}

// IsAssistantName reports whether an MCP initialize clientInfo.name belongs to
// an LLM assistant client that benefits from text-only compact answers.
func IsAssistantName(name string) bool {
	s := strings.TrimSpace(name)
	if s == "" {
		return false
	}
	for _, re := range assistantClientPatterns {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

// AnswerFormatFor resolves "text" or "full" for a configured setting and client name.
func AnswerFormatFor(setting, clientName string) string {
	switch strings.ToLower(strings.TrimSpace(setting)) {
	case AnswerFormatText, "compact", "1", "true":
		return AnswerFormatText
	case AnswerFormatFull, "0", "false":
		return AnswerFormatFull
	default:
		if IsAssistantName(clientName) {
			return AnswerFormatText
		}
		return AnswerFormatFull
	}
}

// AnswerFormatFromEnv reads -compact-output, MEZZENGER_COMPACT_OUTPUT, and
// MEZZENGER_ANSWER_FORMAT (defaulting to "auto").
func AnswerFormatFromEnv(compactFlag bool) string {
	if compactFlag || strings.TrimSpace(os.Getenv("MEZZENGER_COMPACT_OUTPUT")) == "1" {
		return AnswerFormatText
	}
	switch v := strings.ToLower(strings.TrimSpace(os.Getenv("MEZZENGER_ANSWER_FORMAT"))); v {
	case AnswerFormatText, AnswerFormatFull, AnswerFormatAuto:
		return v
	default:
		return AnswerFormatAuto
	}
}

func sessionClientName(req mcp.Request) string {
	if req == nil {
		return ""
	}
	ss, ok := req.GetSession().(*mcp.ServerSession)
	if !ok || ss == nil {
		return ""
	}
	ip := ss.InitializeParams()
	if ip == nil || ip.ClientInfo == nil {
		return ""
	}
	return ip.ClientInfo.Name
}

// coreTool is a discovery profile, never an authorization check. In particular,
// no tool can appear here unless its original registration guard passed.
func coreTool(name string) bool {
	switch name {
	case "search", "search_by_image", "read_messages", "get_message", "get_media",
		"list_chats", "find_contacts", "get_contact", "get_group_info", "get_status",
		"catch_up", "work_inbox", "unread_digest", "feed", "summarize_chat", "suggest_reply",
		"mark_read", "save_reply_draft", "list_reply_drafts", "link_chat",
		"react_to_message", "edit_message", "unsend_message", "send_message":
		return true
	}
	return false
}

// The discovery profile is independent of text-only answers. Never modify
// registered tool definitions shared by other client sessions.
func catalogMiddleware(setting string, compactTools bool) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			res, err := next(ctx, method, req)
			if err != nil {
				return res, err
			}
			textOnly := AnswerFormatFor(setting, sessionClientName(req)) == AnswerFormatText
			switch r := res.(type) {
			case *mcp.ListToolsResult:
				if !compactTools && !textOnly {
					return res, nil
				}
				tools := make([]*mcp.Tool, 0, len(r.Tools))
				for _, t := range r.Tools {
					if compactTools && !coreTool(t.Name) {
						continue
					}
					if textOnly {
						c := *t
						c.OutputSchema = nil
						t = &c
					}
					tools = append(tools, t)
				}
				out := *r
				out.Tools = tools
				return &out, nil
			case *mcp.CallToolResult:
				if textOnly && r.StructuredContent != nil && len(r.Content) > 0 {
					out := *r
					out.StructuredContent = nil
					return &out, nil
				}
			}
			return res, nil
		}
	}
}
