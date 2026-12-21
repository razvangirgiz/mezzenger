package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/embed"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

const semanticLimit = 50

func (s *server) addSemanticTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:  "semantic_search",
		Title: "Search messages by meaning",
		Description: "Find messages close in meaning to a query across message text, photo OCR, documents, and voice transcripts. Uses a local embedder and a vector stored per message. " +
			"Accepts a single chat_id (or contact/group name) or an array of up to 10 chats. For combined words + meaning + nearby contexts, prefer search.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, s.semanticSearch)
}

type semanticInput struct {
	Query    string `json:"query" jsonschema:"What the message means. This is not a keyword query."`
	ChatID   any    `json:"chat_id,omitempty" jsonschema:"Chat id, unambiguous contact/group name, or array of up to 10 chat ids/names."`
	SenderID string `json:"sender_id,omitempty" jsonschema:"Only messages from this contact id, as returned by find_contacts."`
	From     string `json:"from,omitempty" jsonschema:"Alias for sender_id: 'me', a contact_id, or an unambiguous person name."`
	Tag      string `json:"tag,omitempty" jsonschema:"Only conversations involving a person with this contact tag."`
	timeFilters
	Limit    int     `json:"limit,omitempty" jsonschema:"How many matches to return, 1-50. Default 20."`
	MinScore float64 `json:"min_score,omitempty" jsonschema:"Drop matches below this cosine similarity. Default 0.2. Pass a negative number to keep every positive score."`
	FullText bool    `json:"full_text,omitempty" jsonschema:"Return uncut message, OCR, document, and transcript text."`
}

type semanticHit struct {
	ChatID   string     `json:"chat_id"`
	ChatName string     `json:"chat_name"`
	ChatKind string     `json:"chat_kind"`
	Score    float64    `json:"score,omitempty"`
	Message  messageRef `json:"message"`
}

type semanticOutput struct {
	Query    string        `json:"query"`
	Backend  string        `json:"backend"`
	Model    string        `json:"model,omitempty"`
	Fallback string        `json:"fallback,omitempty"`
	Indexed  int           `json:"indexed"`
	Pending  int           `json:"pending"`
	MinScore float64       `json:"min_score,omitempty"`
	Matches  []semanticHit `json:"matches"`
	HasMore  bool          `json:"has_more"`
}

func (s *server) semanticSearch(ctx context.Context, _ *mcp.CallToolRequest, in semanticInput) (*mcp.CallToolResult, semanticOutput, error) {
	query := strings.TrimSpace(in.Query)
	if query == "" {
		return nil, semanticOutput{}, errors.New("query is empty; describe what you are looking for")
	}
	chatIDs, err := s.resolveChatListInput(ctx, in.ChatID)
	if err != nil {
		return nil, semanticOutput{}, err
	}
	if in.From != "" && in.SenderID != "" && strings.TrimSpace(in.From) != strings.TrimSpace(in.SenderID) {
		return nil, semanticOutput{}, errors.New("from and sender_id name the same thing and differ; pass only one")
	}
	rawSender := strings.TrimSpace(in.From)
	if rawSender == "" {
		rawSender = strings.TrimSpace(in.SenderID)
	}
	senderID, err := s.resolveSenderInput(ctx, rawSender)
	if err != nil {
		return nil, semanticOutput{}, err
	}
	tag, err := optionalSearchTag(in.Tag)
	if err != nil {
		return nil, semanticOutput{}, err
	}
	since, until, err := s.timeRange(in.timeFilters)
	if err != nil {
		return nil, semanticOutput{}, err
	}
	limit := clampInt(in.Limit, 20, semanticLimit)
	minScore := 0.2
	if in.MinScore < 0 {
		minScore = 0
	} else if in.MinScore > 0 {
		minScore = in.MinScore
	}

	rules, private, muted, err := s.searchVisibility(ctx, chatIDs, senderID, tag, query)
	if err != nil {
		return nil, semanticOutput{}, err
	}
	hiddenChats, hiddenAuthors := combinedSearchExclusions(private, muted), excludedAuthors(rules, chatIDs, senderID)
	emb, disabled := s.activeEmbedder()
	if emb == nil {
		return s.lexicalSearch(ctx, hiddenChats, hiddenAuthors, query, chatIDs, senderID, tag, since, until, limit, in.FullText, disabled)
	}
	result, err := s.store.SemanticSearch(ctx, emb, store.SemanticQuery{
		Text:             query,
		ExcludeChatIDs:   hiddenChats,
		ExcludeSenderIDs: hiddenAuthors,
		ChatIDs:          chatIDs,
		SenderID:         senderID,
		ContactTag:       tag,
		Since:            since,
		Until:            until,
		Limit:            limit + 1,
		MinScore:         minScore,
		IndexBatch:       256,
	})
	if errors.Is(err, store.ErrEmbeddingsUnavailable) {
		return s.lexicalSearch(ctx, hiddenChats, hiddenAuthors, query, chatIDs, senderID, tag, since, until, limit, in.FullText, err.Error())
	}
	if err != nil {
		return nil, semanticOutput{}, fmt.Errorf("semantic search: %w", err)
	}
	hasMore := len(result.Matches) > limit
	matches := result.Matches
	if hasMore {
		matches = matches[:limit]
	}
	hits, err := s.semanticHits(ctx, matches, true, in.FullText)
	if err != nil {
		return nil, semanticOutput{}, err
	}
	out := semanticOutput{
		Query:    query,
		Backend:  "embeddings",
		Model:    result.Model,
		Indexed:  result.Indexed,
		Pending:  result.Pending,
		MinScore: minScore,
		Matches:  hits,
		HasMore:  hasMore,
	}
	return textResult(renderSemantic(out)), out, nil
}

func (s *server) activeEmbedder() (embed.Embedder, string) {
	if s.opts.EmbeddingsDisabled {
		return nil, "embeddings are disabled"
	}
	if s.opts.Embedder != nil {
		return s.opts.Embedder, ""
	}
	return embed.Hash(), ""
}

func (s *server) lexicalSearch(ctx context.Context, hiddenChats, hiddenAuthors map[string]bool, query string, chatIDs []string, senderID, tag string, since, until int64, limit int, fullText bool, reason string) (*mcp.CallToolResult, semanticOutput, error) {
	msgs, err := s.store.Search(ctx, store.SearchQuery{
		Text:             query,
		ExcludeChatIDs:   hiddenChats,
		ExcludeSenderIDs: hiddenAuthors,
		ChatIDs:          chatIDs,
		SenderID:         senderID,
		ContactTag:       tag,
		Since:            since,
		Until:            until,
		Limit:            limit + 1,
	})
	if err != nil {
		return nil, semanticOutput{}, fmt.Errorf("lexical search: %w", err)
	}
	hasMore := len(msgs) > limit
	if hasMore {
		msgs = msgs[:limit]
	}
	scored := make([]store.ScoredMessage, len(msgs))
	for i, m := range msgs {
		scored[i] = store.ScoredMessage{Message: m}
	}
	hits, err := s.semanticHits(ctx, scored, false, fullText)
	if err != nil {
		return nil, semanticOutput{}, err
	}
	backend := "folded"
	if s.store.UsesFTS() {
		backend = "fts5"
	}
	out := semanticOutput{
		Query:    query,
		Backend:  backend,
		Fallback: reason,
		Matches:  hits,
		HasMore:  hasMore,
	}
	return textResult(renderSemantic(out)), out, nil
}

func (s *server) semanticHits(ctx context.Context, matches []store.ScoredMessage, withScore, fullText bool) ([]semanticHit, error) {
	msgs := make([]store.Message, len(matches))
	chatIDs := make([]string, 0, len(matches))
	for i, m := range matches {
		msgs[i] = m.Message
		chatIDs = append(chatIDs, m.ChatID)
	}
	chats, err := s.store.ChatsByID(ctx, chatIDs)
	if err != nil {
		return nil, fmt.Errorf("read chats: %w", err)
	}
	names, err := s.senderNames(ctx, msgs)
	if err != nil {
		return nil, fmt.Errorf("read sender names: %w", err)
	}
	views := make([]messageRef, len(matches))
	for i, m := range matches {
		if fullText {
			views[i] = s.fullView(m.Message, names, 0)
		} else {
			views[i] = s.snippetView(m.Message, names, searchRunes)
		}
	}
	_ = s.attachMedia(ctx, views)
	_ = s.attachMediaText(ctx, views, fullText)

	out := make([]semanticHit, 0, len(matches))
	for i, m := range matches {
		chat := chats[m.ChatID]
		hit := semanticHit{
			ChatID:   m.ChatID,
			ChatName: chat.Name,
			ChatKind: chat.Kind,
			Message:  views[i],
		}
		if withScore {
			hit.Score = math.Round(m.Score*10000) / 10000
		}
		out = append(out, hit)
	}
	return out, nil
}

func renderSemantic(out semanticOutput) string {
	var b strings.Builder
	if out.Fallback != "" {
		fmt.Fprintf(&b, "Embeddings unavailable (%s). ", out.Fallback)
	}
	if len(out.Matches) == 0 {
		fmt.Fprintf(&b, "No matches for %q.", out.Query)
	} else if out.Backend == "embeddings" {
		fmt.Fprintf(&b, "%s for %q, closest first.", count(len(out.Matches), "semantic match", "semantic matches"), out.Query)
	} else {
		fmt.Fprintf(&b, "%s for %q, newest first.", count(len(out.Matches), "lexical match", "lexical matches"), out.Query)
	}
	if out.Backend == "embeddings" {
		fmt.Fprintf(&b, " model %s.", out.Model)
		if strings.HasPrefix(out.Model, "local-hash") {
			b.WriteString(" Word overlap, not a language model.")
		}
		if out.Pending > 0 {
			fmt.Fprintf(&b, " %d messages are not indexed yet. Call again to continue.", out.Pending)
		}
	}
	for _, h := range out.Matches {
		fmt.Fprintf(&b, "\n\n- ")
		if h.Score > 0 {
			fmt.Fprintf(&b, "%.4f  ", h.Score)
		}
		fmt.Fprintf(&b, "%s  %s [%s]", h.Message.Time, displayName(h.ChatName), h.ChatID)
		if h.ChatKind == "group" || h.Message.FromMe {
			fmt.Fprintf(&b, "  %s:", senderLabel(h.Message))
		}
		fmt.Fprintf(&b, " %s%s%s  (id %s)", displaySnippet(h.Message), intentNote(h.Message.Intent), truncationNote(h.Message), h.Message.ID)
	}
	if out.HasMore {
		if len(out.Matches) >= semanticLimit {
			b.WriteString("\n\nMore matches exist. Narrow the query with chat_id, sender_id, since, or until. semantic_search does not page.")
		} else {
			b.WriteString("\n\nMore matches exist. Raise limit or narrow the query.")
		}
	}
	return b.String()
}
