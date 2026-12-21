package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

// Summarizer turns the structured extract into prose. The server has no model
// of its own. When Summarizer is nil, summarize_chat returns the extract.
type Summarizer interface {
	Summarize(ctx context.Context, extract []byte) (string, error)
}

func (s *server) addSummaryTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:  "summarize_chat",
		Title: "Summarize a conversation",
		Description: "Structured extract of one conversation: participants, message counts, date range, and the " +
			"most recent messages. Prose is included only when a local summarize hook is configured.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, s.summarizeChat)
}

type summarizeInput struct {
	ChatID   string `json:"chat_id" jsonschema:"Conversation id from catch_up, list_chats, find_contacts or feed."`
	Days     int    `json:"days,omitempty" jsonschema:"Only the last N days. Omit for the whole conversation. At most 3650. Ignored when since is later."`
	Since    string `json:"since,omitempty" jsonschema:"Only messages at or after this time, e.g. 2026-10-01 or 2026-10-01 14:30."`
	Timezone string `json:"timezone,omitempty" jsonschema:"IANA time zone for dates and local times, e.g. Europe/Berlin. Defaults to server local. RFC3339 offsets take precedence."`
	Limit    int    `json:"limit,omitempty" jsonschema:"How many of the newest messages to include, 1-100. Default 20."`
}

type summaryParticipant struct {
	ID       string `json:"id"`
	Name     string `json:"name,omitempty"`
	FromMe   bool   `json:"from_me,omitempty"`
	Messages int    `json:"messages"`
}

type summaryIntent struct {
	Intent   string `json:"intent"`
	Messages int    `json:"messages"`
}

type summarizeOutput struct {
	ChatID       string               `json:"chat_id"`
	Name         string               `json:"name"`
	Kind         string               `json:"kind"`
	MessageCount int                  `json:"message_count"`
	FromMe       int                  `json:"from_me"`
	FromOthers   int                  `json:"from_others"`
	Oldest       string               `json:"oldest,omitempty"`
	OldestMS     int64                `json:"oldest_ms,omitempty"`
	Newest       string               `json:"newest,omitempty"`
	NewestMS     int64                `json:"newest_ms,omitempty"`
	NewestAge    string               `json:"newest_age,omitempty"`
	Since        string               `json:"since,omitempty"`
	SinceMS      int64                `json:"since_ms,omitempty"`
	Unread       int                  `json:"unread"`
	Labels       []string             `json:"labels,omitempty"`
	Intents      []summaryIntent      `json:"intents,omitempty"`
	Participants []summaryParticipant `json:"participants"`
	Messages     []messageRef         `json:"messages"`
	Mode         string               `json:"mode"`
	Summary      string               `json:"summary,omitempty"`
	SummaryError string               `json:"summary_error,omitempty"`
}

func (s *server) summarizeChat(ctx context.Context, _ *mcp.CallToolRequest, in summarizeInput) (*mcp.CallToolResult, summarizeOutput, error) {
	chatID := strings.TrimSpace(in.ChatID)
	if chatID == "" {
		return nil, summarizeOutput{}, errors.New("chat_id is required; get one from catch_up, list_chats or find_contacts")
	}
	if in.Days < 0 {
		return nil, summarizeOutput{}, errors.New("days must be zero or positive")
	}
	loc, err := s.filterLocation(in.Timezone)
	if err != nil {
		return nil, summarizeOutput{}, err
	}
	since := int64(0)
	if in.Days > 3650 {
		return nil, summarizeOutput{}, errors.New("days must be at most 3650")
	}
	if in.Days > 0 {
		since = time.Now().In(loc).AddDate(0, 0, -in.Days).UnixMilli()
	}
	if in.Since != "" {
		ts, err := parseFilterTime(in.Since, loc, false)
		if err != nil {
			return nil, summarizeOutput{}, fmt.Errorf("since: %w", err)
		}
		if ts > since {
			since = ts
		}
	}
	limit := clampInt(in.Limit, 20, 100)
	summary, err := s.store.SummarizeChat(ctx, store.SummaryQuery{ChatID: chatID, Since: since, Limit: limit})
	if errors.Is(err, store.ErrNotFound) {
		return nil, summarizeOutput{}, fmt.Errorf("chat_id %q not found; use find_contacts or list_chats to get a valid one", chatID)
	}
	if err != nil {
		return nil, summarizeOutput{}, fmt.Errorf("summarize chat: %w", err)
	}
	names, err := s.senderNames(ctx, summary.Recent)
	if err != nil {
		return nil, summarizeOutput{}, fmt.Errorf("read sender names: %w", err)
	}
	out := summarizeOutput{
		ChatID:       summary.Chat.ID,
		Name:         summary.Chat.Name,
		Kind:         summary.Chat.Kind,
		MessageCount: summary.MessageCount,
		FromMe:       summary.FromMe,
		FromOthers:   summary.FromOthers,
		Oldest:       s.when(summary.OldestTS),
		OldestMS:     summary.OldestTS,
		Newest:       s.when(summary.NewestTS),
		NewestMS:     summary.NewestTS,
		NewestAge:    messageAge(time.Now(), summary.NewestTS),
		Since:        s.when(since),
		SinceMS:      since,
		Unread:       summary.Chat.UnreadMessages,
		Labels:       summary.Labels,
		Intents:      summaryIntents(summary.Intents),
		Participants: make([]summaryParticipant, 0, len(summary.Participants)),
		Messages:     make([]messageRef, 0, len(summary.Recent)),
		Mode:         "extract",
	}
	for _, p := range summary.Participants {
		out.Participants = append(out.Participants, summaryParticipant{
			ID:       p.ID,
			Name:     p.Name,
			FromMe:   p.FromMe,
			Messages: p.Messages,
		})
	}
	for _, m := range summary.Recent {
		out.Messages = append(out.Messages, s.fullView(m, names, messageRunes))
	}
	if err = s.attachMedia(ctx, out.Messages); err != nil {
		return nil, summarizeOutput{}, fmt.Errorf("read media: %w", err)
	}
	if s.opts.Summarizer != nil {
		payload, err := json.Marshal(out)
		if err != nil {
			return nil, summarizeOutput{}, fmt.Errorf("encode summary extract: %w", err)
		}
		prose, err := s.opts.Summarizer.Summarize(ctx, payload)
		if err != nil {
			out.SummaryError = err.Error()
		} else if strings.TrimSpace(prose) != "" {
			out.Summary = strings.TrimSpace(prose)
			out.Mode = "summary"
		}
	}
	return textResult(renderSummary(out)), out, nil
}

func renderSummary(out summarizeOutput) string {
	var b strings.Builder
	if out.Summary != "" {
		b.WriteString(out.Summary)
		b.WriteString("\n\n")
	}
	fmt.Fprintf(&b, "Chat %s  %s  %s\n", out.ChatID, displayName(out.Name), out.Kind)
	fmt.Fprintf(&b, "messages: %d (%d from others, %d from you)\nunread: %d\n", out.MessageCount, out.FromOthers, out.FromMe, out.Unread)
	if len(out.Labels) > 0 {
		fmt.Fprintf(&b, "labels: %s\n", strings.Join(out.Labels, ", "))
	}
	if len(out.Intents) > 0 {
		b.WriteString("intents:")
		for i, item := range out.Intents {
			if i > 0 {
				b.WriteString(",")
			}
			fmt.Fprintf(&b, " %s %d", item.Intent, item.Messages)
		}
		b.WriteString("\n")
	}
	if out.Oldest != "" {
		fmt.Fprintf(&b, "range: %s to %s\n", out.Oldest, out.Newest)
		if out.NewestAge != "" {
			fmt.Fprintf(&b, "last message: %s\n", out.NewestAge)
		}
	} else {
		b.WriteString("range: no messages\n")
	}
	if out.Since != "" {
		fmt.Fprintf(&b, "window start: %s\n", out.Since)
	}
	b.WriteString("participants:")
	if len(out.Participants) == 0 {
		b.WriteString(" none")
	}
	for _, p := range out.Participants {
		name := displayName(p.Name)
		if p.FromMe {
			name = "You"
		}
		fmt.Fprintf(&b, "\n- %s (%s): %s", name, p.ID, count(p.Messages, "message", "messages"))
	}
	b.WriteString("\n\nrecent:")
	if len(out.Messages) == 0 {
		b.WriteString(" none")
	}
	for _, m := range out.Messages {
		fmt.Fprintf(&b, "\n%s  %s: %s", m.Time, senderLabel(m), displayBody(m))
	}
	if out.Mode == "extract" && out.SummaryError == "" {
		b.WriteString("\n\nNo summarize hook is configured. This is the structured extract.")
	}
	if out.SummaryError != "" {
		fmt.Fprintf(&b, "\n\nSummarize hook failed (%s). This is the structured extract.", out.SummaryError)
	}
	return b.String()
}

// SummarizerFromEnv returns the hook named by MEZZENGER_SUMMARIZE_CMD.
// An empty variable means no hook, and summarize_chat stays on the extract.
func SummarizerFromEnv() Summarizer {
	command := strings.TrimSpace(os.Getenv("MEZZENGER_SUMMARIZE_CMD"))
	if command == "" {
		return nil
	}
	return commandSummarizer{command: command}
}

type commandSummarizer struct {
	command string
}

func (c commandSummarizer) Summarize(ctx context.Context, extract []byte) (string, error) {
	fields := strings.Fields(c.command)
	if len(fields) == 0 {
		return "", errors.New("summarize hook: empty command")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, fields[0], fields[1:]...)
	cmd.Stdin = bytes.NewReader(extract)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return "", fmt.Errorf("summarize hook: %s", msg)
	}
	return strings.TrimSpace(stdout.String()), nil
}

func summaryIntents(counts []store.IntentCount) []summaryIntent {
	if len(counts) == 0 {
		return nil
	}
	out := make([]summaryIntent, len(counts))
	for i, item := range counts {
		out[i] = summaryIntent{Intent: item.Intent, Messages: item.Messages}
	}
	return out
}
