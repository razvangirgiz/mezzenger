package mcpserver

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

const (
	recallRerankWindow = 100
	contextCandidates  = 50
	contextShown       = 5
	contextTextChars   = 600
	laterScan          = 200
	laterShown         = 2
	chatSlotCap        = 3
	nearDupJaccard     = 0.8
	personBoostLimit   = 15
	maxPersonBoostChat = 5
	maxMultiChats      = 10
)

func (s *server) addUnifiedSearchTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:  "search",
		Title: "Search Messenger messages",
		Description: "Find messages by meaning and words in one call, including OCR text on photos, document text, and voice transcripts, with nearby source contexts and later updates on the same subject. " +
			"Accepts a single chat_id (or contact/group name) or an array of up to 10 chats. match=auto runs hybrid search for questions and exact words for quoted literals/codes. For matching photos, use match=image with an indexed message_id as query.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, s.searchWithImage)
}

type unifiedSearchInput struct {
	Query string `json:"query" jsonschema:"What to search for: a question, topic, phrase, quoted literal, or a message_id for match=image."`
	Match string `json:"match,omitempty" jsonschema:"auto (default: hybrid for questions, words for quoted literals/codes/cursors), hybrid (words + meaning), words (exact substring match), or image (query is an indexed photo message_id, never a path)."`
	imageSource
	ImageMode      string `json:"image_mode,omitempty" jsonschema:"For match=image only. auto (default), exact, or similar."`
	IncludeContext *bool  `json:"include_context,omitempty" jsonschema:"Include nearby conversation context and later updates on the same subject for the top 5 hits. Default true."`
	ChatID         any    `json:"chat_id,omitempty" jsonschema:"Chat id, contact/group name, or array of up to 10 chat ids/names."`
	From           string `json:"from,omitempty" jsonschema:"Only messages from this sender: 'me', a contact_id, or an unambiguous person name."`
	SenderID       string `json:"sender_id,omitempty" jsonschema:"Alias for from: contact_id from find_contacts."`
	Tag            string `json:"tag,omitempty" jsonschema:"Only conversations with a contact tag or chat label matching this tag."`
	Intent         string `json:"intent,omitempty" jsonschema:"Only messages with this intent: adoption_request, price_question, transport, scheduling, spam, or other."`
	timeFilters
	Before   string `json:"before,omitempty" jsonschema:"Pagination cursor from a previous words search, for older matches."`
	Cursor   string `json:"cursor,omitempty" jsonschema:"Alias for before."`
	Limit    int    `json:"limit,omitempty" jsonschema:"Text matches 1-50 (default 20). Image matches 1-30 (default 10)."`
	FullText bool   `json:"full_text,omitempty" jsonschema:"Return full uncut message, OCR, document, and transcript text instead of compact excerpts."`
}

type unifiedSearchHit struct {
	ChatID     string     `json:"chat_id"`
	ChatName   string     `json:"chat_name"`
	ChatKind   string     `json:"chat_kind"`
	Score      float64    `json:"score,omitempty"`
	Similarity float64    `json:"similarity,omitempty"`
	Matched    string     `json:"matched,omitempty"` // "both" | "words" | "meaning" | "context" | "exact" | "similar"
	Ordinal    *int       `json:"ordinal,omitempty"`
	Message    messageRef `json:"message"`
}

type searchContextWindow struct {
	AnchorID string       `json:"anchor_id"`
	ChatID   string       `json:"chat_id"`
	ChatName string       `json:"chat_name,omitempty"`
	Messages []messageRef `json:"messages"`
	Later    []messageRef `json:"later,omitempty"`
	Bounded  bool         `json:"bounded"`
}

type unifiedSearchOutput struct {
	PrivateAuthorsFiltered bool                  `json:"private_authors_filtered,omitempty"`
	Query                  string                `json:"query"`
	Mode                   string                `json:"mode"` // "hybrid" | "words" | "keyword_fallback" | "image"
	Model                  string                `json:"model,omitempty"`
	Indexed                int                   `json:"indexed,omitempty"`
	Pending                int                   `json:"pending,omitempty"`
	Count                  int                   `json:"count"`
	Matches                []unifiedSearchHit    `json:"matches"`
	Contexts               []searchContextWindow `json:"contexts,omitempty"`
	HasMore                bool                  `json:"has_more,omitempty"`
	NextCursor             string                `json:"next_cursor,omitempty"`
	ScanCapped             bool                  `json:"scan_capped,omitempty"`
	PrivateOmitted         int                   `json:"private_omitted,omitempty"`
	NoCatchupOmitted       int                   `json:"no_catchup_omitted,omitempty"`
	NoCatchupNames         []string              `json:"no_catchup_names,omitempty"`
	Notes                  []string              `json:"notes,omitempty"`
}

func (s *server) unifiedSearch(ctx context.Context, _ *mcp.CallToolRequest, in unifiedSearchInput) (*mcp.CallToolResult, unifiedSearchOutput, error) {
	query := strings.TrimSpace(in.Query)
	if query == "" {
		return nil, unifiedSearchOutput{}, errors.New("query is empty; pass a question, topic, or word")
	}
	if in.Before != "" && in.Cursor != "" && strings.TrimSpace(in.Before) != strings.TrimSpace(in.Cursor) {
		return nil, unifiedSearchOutput{}, errors.New("before and cursor name the same thing and differ; pass only one")
	}
	cursor := strings.TrimSpace(in.Before)
	if cursor == "" {
		cursor = strings.TrimSpace(in.Cursor)
	}
	if in.From != "" && in.SenderID != "" && strings.TrimSpace(in.From) != strings.TrimSpace(in.SenderID) {
		return nil, unifiedSearchOutput{}, errors.New("from and sender_id name the same thing and differ; pass only one")
	}
	rawSender := strings.TrimSpace(in.From)
	if rawSender == "" {
		rawSender = strings.TrimSpace(in.SenderID)
	}
	senderID, err := s.resolveSenderInput(ctx, rawSender)
	if err != nil {
		return nil, unifiedSearchOutput{}, err
	}
	chatIDs, err := s.resolveChatListInput(ctx, in.ChatID)
	if err != nil {
		return nil, unifiedSearchOutput{}, err
	}
	tag, err := optionalSearchTag(in.Tag)
	if err != nil {
		return nil, unifiedSearchOutput{}, err
	}
	label, err := normalizeIntent(in.Intent)
	if err != nil {
		return nil, unifiedSearchOutput{}, err
	}
	since, until, err := s.timeRange(in.timeFilters)
	if err != nil {
		return nil, unifiedSearchOutput{}, err
	}
	limit := clampInt(in.Limit, 20, 50)
	includeContext := true
	if in.IncludeContext != nil {
		includeContext = *in.IncludeContext
	}

	mode, cleanQuery, err := planUnifiedSearch(query, in.Match, cursor)
	if err != nil {
		return nil, unifiedSearchOutput{}, err
	}

	broad := len(chatIDs) == 0 && senderID == "" && tag == ""
	rules, private, excludeNoCatchup, err := s.searchVisibility(ctx, chatIDs, senderID, tag, cleanQuery)
	if err != nil {
		return nil, unifiedSearchOutput{}, err
	}
	scope := searchScope{broad: broad, sender: senderID, intent: label, privateChats: private, privateContacts: excludedAuthors(rules, chatIDs, senderID)}

	if mode == "words" {
		return s.unifiedWordsSearch(ctx, query, cleanQuery, chatIDs, senderID, tag, label, since, until, cursor, limit, includeContext, in.FullText, scope, excludeNoCatchup)
	}

	emb, disabled := s.activeEmbedder()
	// Thresholds calibrated for neural embeddings (bge-m3) vs offline local-hash.
	isHash := emb != nil && strings.HasPrefix(emb.Name(), "local-hash")
	minSim := store.NeuralMinSimilarity
	meaningOnlyMinSim := 0.38
	if isHash {
		minSim = 0.20
		meaningOnlyMinSim = 0.22
	}

	window := max(limit+5, recallRerankWindow)
	widen := len(scope.privateChats) > 0 || len(scope.privateContacts) > 0 || len(excludeNoCatchup) > 0
	fetchLimit := window
	if widen {
		fetchLimit = 2 * window
	}
	hq := store.HybridQuery{
		Text:               cleanQuery,
		ChatIDs:            chatIDs,
		SenderID:           senderID,
		ContactTag:         tag,
		Since:              since,
		Until:              until,
		Intent:             label,
		ExcludeChatIDs:     excludeNoCatchup,
		Limit:              fetchLimit,
		LexicalCandidates:  fetchLimit,
		SemanticCandidates: fetchLimit,
		MinSimilarity:      minSim,
		RecencyHalfLife:    store.DefaultRecencyHalfLife,
	}
	hideBeforeRanking := func() {
		hq.HideChatIDs = combinedSearchExclusions(scope.privateChats, excludeNoCatchup)
		hq.HideSenderIDs = scope.privateContacts
		hq.ExcludeChatIDs = nil
	}
	if s.archiveReader {
		// The restricted archive has no omission notices. Invisible messages
		// must not affect retrieval, ranking or truncation hints.
		hideBeforeRanking()
	}
	hRes, err := s.store.HybridSearch(ctx, emb, hq)
	if err != nil {
		return nil, unifiedSearchOutput{}, fmt.Errorf("search: %w", err)
	}

	// Keep the ordinary UI's omission counts. If the first window filled,
	// retrieve visible candidates directly so even a long run of hidden
	// messages cannot starve the result. The query vector is cached.
	var hiddenPriv []store.HybridHit
	if !s.archiveReader && widen && (hRes.LexicalCapped || len(hRes.Hits) >= fetchLimit) {
		for _, h := range hRes.Hits {
			if scope.private(h.Message) && (h.LexicalRank > 0 || h.HasSim && h.Similarity >= meaningOnlyMinSim) {
				hiddenPriv = append(hiddenPriv, h)
			}
		}
		hideBeforeRanking()
		visible, err := s.store.HybridSearch(ctx, emb, hq)
		if err != nil {
			return nil, unifiedSearchOutput{}, fmt.Errorf("search visible messages: %w", err)
		}
		visible.ExcludedLexical, visible.ExcludedChatIDs = hRes.ExcludedLexical, hRes.ExcludedChatIDs
		hRes = visible
	}

	// Meaning-only hits must clear the higher meaningOnlyMinSim floor.
	ranked := make([]store.HybridHit, 0, len(hRes.Hits))
	for _, hit := range hRes.Hits {
		if hit.LexicalRank > 0 || (hit.HasSim && hit.Similarity >= meaningOnlyMinSim) {
			ranked = append(ranked, hit)
		}
	}

	// Person-boost: if a broad query names a known contact with 1..5 direct
	// chats, run a name-stripped semantic search inside their chats and fuse via RRF.
	var personBoost *personBoostPlan
	if broad && hRes.Semantic {
		personBoost = s.extractPersonBoost(ctx, cleanQuery, excludeNoCatchup, scope.privateChats)
		if personBoost != nil {
			if strippedVec, verr := s.store.EmbedQueryCached(ctx, emb, personBoost.strippedQuery); verr == nil && len(strippedVec) > 0 {
				perChat, _ := s.store.VectorSearchScoped(ctx, emb.Name(), strippedVec, personBoost.chats, since, until, personBoostLimit, minSim, store.DefaultRecencyHalfLife)
				if len(perChat) > 0 {
					byKey := make(map[store.MessageKey]int, len(ranked))
					for i, h := range ranked {
						byKey[store.MessageKey{ChatID: h.Message.ChatID, MessageID: h.Message.ID}] = i
					}
					var newKeys []store.MessageKey
					for _, hit := range perChat {
						k := store.MessageKey{ChatID: hit.ChatID, MessageID: hit.ID}
						if _, ok := byKey[k]; !ok {
							newKeys = append(newKeys, k)
						}
					}
					newMT, _ := s.store.MediaTextForMessages(ctx, newKeys)
					for i, hit := range perChat {
						if i >= personBoostLimit {
							break
						}
						if label != "" && hit.Intent != label {
							continue
						}
						k := store.MessageKey{ChatID: hit.ChatID, MessageID: hit.ID}
						contrib := 1.0 / float64(store.RRFK+i+1)
						if idx, ok := byKey[k]; ok {
							ranked[idx].Score += contrib
							if !ranked[idx].HasSim || hit.Score > ranked[idx].Similarity {
								ranked[idx].Similarity = hit.Score
								ranked[idx].HasSim = true
							}
							if ranked[idx].SemanticRank == 0 {
								ranked[idx].SemanticRank = i + 1
							}
						} else {
							byKey[k] = len(ranked)
							ranked = append(ranked, store.HybridHit{
								Message:      hit.Message,
								MediaText:    newMT[k],
								Score:        contrib,
								SemanticRank: i + 1,
								Similarity:   hit.Score,
								HasSim:       true,
							})
						}
					}
					sort.Slice(ranked, func(i, j int) bool {
						if ranked[i].Score != ranked[j].Score {
							return ranked[i].Score > ranked[j].Score
						}
						return ranked[i].Message.TS > ranked[j].Message.TS
					})
				}
			}
		}
	}

	// Filter out #private and #no-catchup matches while counting omitted items.
	var shown []store.HybridHit
	var hiddenNC []store.HybridHit
	for _, h := range ranked {
		if scope.private(h.Message) {
			hiddenPriv = append(hiddenPriv, h)
			continue
		}
		if len(excludeNoCatchup) > 0 && excludeNoCatchup[h.Message.ChatID] {
			hiddenNC = append(hiddenNC, h)
			continue
		}
		shown = append(shown, h)
		if len(shown) >= window {
			break
		}
	}

	// Fetch surrounding context for top candidates to run name checks and ranking. include_context only controls rendering.
	candCount := len(shown)
	if candCount > max(limit, contextCandidates) {
		candCount = max(limit, contextCandidates)
	}
	cands := shown[:candCount]
	ctxRows := map[store.MessageKey][]store.Message{}
	ctxMT := map[store.MessageKey]store.MediaText{}
	chatNames := map[string]string{}
	senderNames := map[string]string{}

	if len(cands) > 0 {
		var allMsgs []store.Message
		var allKeys []store.MessageKey
		var cIDs []string
		for _, h := range cands {
			k := store.MessageKey{ChatID: h.Message.ChatID, MessageID: h.Message.ID}
			around, _ := s.store.MessagesAround(ctx, h.Message.ChatID, h.Message.ID, h.Message.TS, 2, 2, since, until)
			filtered := scope.filter(s.store, around)
			if len(filtered) == 0 {
				filtered = []store.Message{h.Message}
			}
			ctxRows[k] = filtered
			cIDs = append(cIDs, h.Message.ChatID)
			for _, m := range filtered {
				allMsgs = append(allMsgs, m)
				allKeys = append(allKeys, store.MessageKey{ChatID: m.ChatID, MessageID: m.ID})
			}
		}
		if chs, err := s.store.ChatsByID(ctx, cIDs); err == nil {
			for id, c := range chs {
				chatNames[id] = c.Name
			}
		}
		if sn, err := s.senderNames(ctx, allMsgs); err == nil {
			senderNames = sn
		}
		if mt, err := s.store.MediaTextForMessages(ctx, allKeys); err == nil {
			ctxMT = mt
		}

		var knownNames map[string]bool
		if personBoost != nil {
			knownNames = personBoost.names
		}
		cands = applyNamedEvidence(cands, cleanQuery, ctxRows, ctxMT, chatNames, senderNames, knownNames)
		store.RankHybridContext(cleanQuery, cands, ctxRows, ctxMT, hRes.Semantic && !isHash)
	}

	var boostChats map[string]bool
	boostCap := chatSlotCap
	if personBoost != nil {
		boostChats = make(map[string]bool, len(personBoost.chats))
		for _, id := range personBoost.chats {
			boostChats[id] = true
		}
		boostCap = max(chatSlotCap, int(math.Ceil(float64(limit)/2.0)))
	}
	kept := diversifyHits(cands, boostChats, boostCap)
	if len(kept) > limit {
		kept = kept[:limit]
	}

	// A question often matches the user's earlier question verbatim. Keep
	// that source and surface its direct answer as context, never as a literal.
	if includeContext && len(kept) > 0 && limit > 1 && senderID == "" && tag == "" && label == "" && strings.Contains(cleanQuery, "?") {
		first := kept[0].Message
		ref := store.MessageKey{ChatID: first.ChatID, MessageID: first.ID}
		if chat, err := s.store.Chat(ctx, first.ChatID); err == nil && chat.Kind == "individual" && strings.Contains(first.Text, "?") {
			for _, reply := range ctxRows[ref] {
				if reply.TS <= first.TS {
					continue
				}
				if reply.TS-first.TS > 5*60*1000 || reply.FromMe == first.FromMe || reply.Kind != "text" || strings.TrimSpace(reply.Text) == "" || strings.HasSuffix(strings.TrimSpace(reply.Text), "?") {
					break
				}
				key := store.MessageKey{ChatID: reply.ChatID, MessageID: reply.ID}
				next := []store.HybridHit{kept[0], {Message: reply, MediaText: ctxMT[key]}}
				for _, hit := range kept[1:] {
					if hit.Message.ChatID == reply.ChatID && hit.Message.ID == reply.ID {
						next[1] = hit
						continue
					}
					if len(next) < limit {
						next = append(next, hit)
					}
				}
				kept = next
				ctxRows[key] = ctxRows[ref]
				break
			}
		}
	}

	floor := math.Inf(-1)
	if len(kept) >= limit {
		for _, h := range kept {
			if floor == math.Inf(-1) || h.Score < floor {
				floor = h.Score
			}
		}
	}
	privOmitted := 0
	for _, h := range hiddenPriv {
		if h.Score >= floor {
			privOmitted++
		}
	}
	ncOmitted := hRes.ExcludedLexical
	ncScoreCount := 0
	ncChatSet := map[string]bool{}
	for _, cid := range hRes.ExcludedChatIDs {
		ncChatSet[cid] = true
	}
	for _, h := range hiddenNC {
		if h.Score >= floor {
			ncScoreCount++
			ncChatSet[h.Message.ChatID] = true
		}
	}
	if ncScoreCount > ncOmitted {
		ncOmitted = ncScoreCount
	}
	var ncNames []string
	if ncOmitted > 0 {
		for cid := range ncChatSet {
			if rules.PrivateChats[cid] {
				continue
			}
			if name := rules.NoCatchupChatNames[cid]; name != "" {
				ncNames = append(ncNames, name)
			}
		}
		sort.Strings(ncNames)
	}

	outMode := "hybrid"
	if !hRes.Semantic {
		outMode = "keyword_fallback"
	}
	return s.buildUnifiedSearchResult(ctx, query, cleanQuery, outMode, hRes.Model, hRes.Indexed, hRes.Pending, kept, ctxRows, ctxMT, since, until, includeContext, in.FullText, hRes.LexicalCapped, false, "", privOmitted, ncOmitted, ncNames, scope, disabled)
}

func (s *server) unifiedWordsSearch(
	ctx context.Context,
	origQuery, cleanQuery string,
	chatIDs []string,
	senderID, tag, label string,
	since, until int64,
	cursor string,
	limit int,
	includeContext, fullText bool,
	scope searchScope,
	excludeNoCatchup map[string]bool,
) (*mcp.CallToolResult, unifiedSearchOutput, error) {
	before := store.SearchCursor{}
	if cursor != "" {
		base, chat, hasChat := strings.Cut(cursor, ".")
		ts, id, err := decodeCursor(base)
		if err != nil {
			return nil, unifiedSearchOutput{}, err
		}
		before.MessageCursor = store.MessageCursor{TS: ts, ID: id}
		if hasChat {
			decoded, err := base64.RawURLEncoding.DecodeString(chat)
			if err != nil || len(decoded) == 0 {
				return nil, unifiedSearchOutput{}, cursorError(cursor)
			}
			before.ChatID = string(decoded)
		}
	}
	msgs, err := s.store.Search(ctx, store.SearchQuery{
		Text:             cleanQuery,
		ChatIDs:          chatIDs,
		SenderID:         senderID,
		ContactTag:       tag,
		ExcludeChatIDs:   combinedSearchExclusions(scope.privateChats, excludeNoCatchup),
		ExcludeSenderIDs: scope.privateContacts,
		ExactPhrase:      origQuery != cleanQuery,
		Since:            since,
		Until:            until,
		Before:           before,
		Intent:           label,
		Limit:            limit + 1,
	})
	if err != nil {
		return nil, unifiedSearchOutput{}, fmt.Errorf("search messages: %w", err)
	}
	hasMore := len(msgs) > limit
	nextCursor := ""
	if hasMore {
		msgs = msgs[:limit]
		oldest := msgs[len(msgs)-1]
		nextCursor = encodeCursor(oldest.TS, oldest.ID)
		if len(chatIDs) != 1 {
			nextCursor += "." + base64.RawURLEncoding.EncodeToString([]byte(oldest.ChatID))
		}
	}
	keys := make([]store.MessageKey, len(msgs))
	for i, m := range msgs {
		keys[i] = store.MessageKey{ChatID: m.ChatID, MessageID: m.ID}
	}
	mtMap, _ := s.store.MediaTextForMessages(ctx, keys)
	hits := make([]store.HybridHit, len(msgs))
	for i, m := range msgs {
		hits[i] = store.HybridHit{
			Message:     m,
			MediaText:   mtMap[keys[i]],
			LexicalRank: i + 1,
		}
	}
	ctxRows := map[store.MessageKey][]store.Message{}
	ctxMT := map[store.MessageKey]store.MediaText{}
	if includeContext && len(hits) > 0 {
		topN := min(contextShown, len(hits))
		var allKeys []store.MessageKey
		for _, h := range hits[:topN] {
			k := store.MessageKey{ChatID: h.Message.ChatID, MessageID: h.Message.ID}
			around, _ := s.store.MessagesAround(ctx, h.Message.ChatID, h.Message.ID, h.Message.TS, 2, 2, since, until)
			filtered := scope.filter(s.store, around)
			if len(filtered) == 0 {
				filtered = []store.Message{h.Message}
			}
			ctxRows[k] = filtered
			for _, m := range filtered {
				allKeys = append(allKeys, store.MessageKey{ChatID: m.ChatID, MessageID: m.ID})
			}
		}
		if mt, err := s.store.MediaTextForMessages(ctx, allKeys); err == nil {
			ctxMT = mt
		}
	}
	return s.buildUnifiedSearchResult(ctx, origQuery, cleanQuery, "words", "", 0, 0, hits, ctxRows, ctxMT, since, until, includeContext, fullText, false, hasMore, nextCursor, 0, 0, nil, scope, "")
}

func (s *server) buildUnifiedSearchResult(
	ctx context.Context,
	origQuery, cleanQuery, mode, model string,
	indexed, pending int,
	hits []store.HybridHit,
	ctxRows map[store.MessageKey][]store.Message,
	ctxMT map[store.MessageKey]store.MediaText,
	since, until int64,
	includeContext, fullText, scanCapped, hasMore bool,
	nextCursor string,
	privOmitted, ncOmitted int,
	ncNames []string,
	scope searchScope,
	fallbackReason string,
) (*mcp.CallToolResult, unifiedSearchOutput, error) {
	msgs := make([]store.Message, len(hits))
	chatIDs := make([]string, 0, len(hits))
	for i, h := range hits {
		msgs[i] = h.Message
		chatIDs = append(chatIDs, h.Message.ChatID)
	}
	chats, err := s.store.ChatsByID(ctx, chatIDs)
	if err != nil {
		return nil, unifiedSearchOutput{}, fmt.Errorf("read chats: %w", err)
	}
	names, err := s.senderNames(ctx, msgs)
	if err != nil {
		return nil, unifiedSearchOutput{}, fmt.Errorf("read sender names: %w", err)
	}
	maxRunes := searchRunes
	if fullText {
		maxRunes = 0
	}
	views := make([]messageRef, len(hits))
	for i, h := range hits {
		if fullText {
			views[i] = s.fullView(h.Message, names, 0)
		} else {
			views[i] = s.snippetView(h.Message, names, maxRunes)
		}
		applyMediaTextToView(&views[i], h.MediaText, fullText)
	}
	if !s.archiveReader {
		// Shared memory uses existing media text only. Keep local attachment
		// paths and the full server's download instructions out of its results.
		_ = s.attachMedia(ctx, views)
	}

	out := unifiedSearchOutput{
		Query:                  origQuery,
		Mode:                   mode,
		Model:                  model,
		Indexed:                indexed,
		Pending:                pending,
		Count:                  len(hits),
		Matches:                make([]unifiedSearchHit, 0, len(hits)),
		HasMore:                hasMore,
		NextCursor:             nextCursor,
		ScanCapped:             scanCapped,
		PrivateOmitted:         privOmitted,
		PrivateAuthorsFiltered: scope.broad,
		NoCatchupOmitted:       ncOmitted,
		NoCatchupNames:         ncNames,
	}
	for i, h := range hits {
		chat := chats[h.Message.ChatID]
		matched := "words"
		if h.LexicalRank == 0 && h.SemanticRank == 0 {
			matched = "context"
		} else if h.LexicalRank > 0 && h.SemanticRank > 0 {
			matched = "both"
		} else if h.SemanticRank > 0 {
			matched = "meaning"
		}
		item := unifiedSearchHit{
			ChatID:   h.Message.ChatID,
			ChatName: chat.Name,
			ChatKind: chat.Kind,
			Matched:  matched,
			Message:  views[i],
		}
		if h.Score > 0 {
			item.Score = math.Round(max(h.Score, h.ContextScore)*10000) / 10000
		}
		if h.HasSim && h.Similarity > 0 {
			item.Similarity = math.Round(h.Similarity*10000) / 10000
		}
		out.Matches = append(out.Matches, item)
	}

	if includeContext && len(hits) > 0 {
		topN := min(contextShown, len(hits))
		laterMap := s.laterMessagesForHits(ctx, hits[:topN], ctxRows, since, until, scope)
		// Collect all senders & media text needed for context rendering in one batch.
		var extraMsgs []store.Message
		var extraKeys []store.MessageKey
		for _, h := range hits[:topN] {
			k := store.MessageKey{ChatID: h.Message.ChatID, MessageID: h.Message.ID}
			for _, m := range ctxRows[k] {
				extraMsgs = append(extraMsgs, m)
				extraKeys = append(extraKeys, store.MessageKey{ChatID: m.ChatID, MessageID: m.ID})
			}
			for _, m := range laterMap[k] {
				extraMsgs = append(extraMsgs, m)
				extraKeys = append(extraKeys, store.MessageKey{ChatID: m.ChatID, MessageID: m.ID})
			}
		}
		ctxNames, _ := s.senderNames(ctx, extraMsgs)
		if mt, err := s.store.MediaTextForMessages(ctx, extraKeys); err == nil {
			for k, v := range mt {
				ctxMT[k] = v
			}
		}
		for _, h := range hits[:topN] {
			k := store.MessageKey{ChatID: h.Message.ChatID, MessageID: h.Message.ID}
			windowMsgs := ctxRows[k]
			if len(windowMsgs) == 0 {
				continue
			}
			win := searchContextWindow{
				AnchorID: h.Message.ID,
				ChatID:   h.Message.ChatID,
				ChatName: chats[h.Message.ChatID].Name,
				Messages: s.renderContextViews(windowMsgs, ctxNames, ctxMT, cleanQuery, fullText),
				Bounded:  true,
			}
			if later := laterMap[k]; len(later) > 0 {
				win.Later = s.renderContextViews(later, ctxNames, ctxMT, cleanQuery, fullText)
			}
			out.Contexts = append(out.Contexts, win)
		}
	}

	if fallbackReason != "" {
		out.Notes = append(out.Notes, fmt.Sprintf("Embeddings unavailable (%s); ranked by local keywords.", fallbackReason))
	}
	if scanCapped {
		out.Notes = append(out.Notes, `More messages hold these words than were ranked, so older matches may be missing: narrow with chat_id or since/until, or pass match="words".`)
	}
	if privOmitted > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("%s from #private chats left out: pass chat_id or from to search them.", count(privOmitted, "match", "matches")))
	}
	if ncOmitted > 0 {
		who := ""
		if len(ncNames) > 0 {
			who = " (" + strings.Join(ncNames, ", ") + ")"
		}
		out.Notes = append(out.Notes, fmt.Sprintf("%s from #no-catchup chats%s left out: pass chat_id to search them.", count(ncOmitted, "match", "matches"), who))
	}
	if mode == "hybrid" && pending > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("Semantic index: %d indexed, %d pending (indexing in background).", indexed, pending))
	}
	if mode == "hybrid" && strings.HasPrefix(model, "local-hash") {
		out.Notes = append(out.Notes, "Using offline hash embedder (word overlap, not neural embeddings). Configure MEZZENGER_EMBED_URL for full semantic recall.")
	}

	return textResult(renderUnifiedSearch(out)), out, nil
}

func (s *server) renderContextViews(msgs []store.Message, names map[string]string, mtMap map[store.MessageKey]store.MediaText, query string, fullText bool) []messageRef {
	out := make([]messageRef, 0, len(msgs))
	for _, m := range msgs {
		v := s.fullView(m, names, 0)
		k := store.MessageKey{ChatID: m.ChatID, MessageID: m.ID}
		mt := mtMap[k]
		applyMediaTextToView(&v, mt, fullText)
		if !fullText && utf8.RuneCountInString(v.Text) > contextTextChars {
			v.Text = contextExcerpt(v.Text, query, contextTextChars)
			v.Truncated = true
			v.FullLength = utf8.RuneCountInString(m.Text)
		}
		out = append(out, v)
	}
	return out
}

func renderUnifiedSearch(out unifiedSearchOutput) string {
	var b strings.Builder
	if len(out.Matches) == 0 {
		fmt.Fprintf(&b, "No matches for %q (%s).", out.Query, out.Mode)
	} else {
		order := "ranked by relevance"
		if out.Mode == "words" {
			order = "newest first"
		}
		fmt.Fprintf(&b, "%s for %q (%s, %s).", count(len(out.Matches), "match", "matches"), out.Query, out.Mode, order)
		if out.Model != "" {
			fmt.Fprintf(&b, " model=%s", out.Model)
		}
		for _, h := range out.Matches {
			fmt.Fprintf(&b, "\n\n- %s  %s [%s]", h.Message.Time, displayName(h.ChatName), h.ChatID)
			if out.Mode == "hybrid" && h.Matched != "" {
				fmt.Fprintf(&b, "  [%s]", h.Matched)
			}
			if h.ChatKind == "group" || h.Message.FromMe {
				fmt.Fprintf(&b, "  %s:", senderLabel(h.Message))
			}
			fmt.Fprintf(&b, " %s%s%s  (id %s)", displaySnippet(h.Message), intentNote(h.Message.Intent), truncationNote(h.Message), h.Message.ID)
		}
	}
	if len(out.Contexts) > 0 {
		b.WriteString("\n\n## Nearby context")
		for _, w := range out.Contexts {
			fmt.Fprintf(&b, "\n\n### %s [%s] around %s", displayName(w.ChatName), w.ChatID, w.AnchorID)
			for _, m := range w.Messages {
				marker := " "
				if m.ID == w.AnchorID {
					marker = ">"
				}
				fmt.Fprintf(&b, "\n%s %s  %s: %s  (id %s)", marker, m.Time, senderLabel(m), displaySnippet(m), m.ID)
			}
			if len(w.Later) > 0 {
				b.WriteString("\n  Later in this chat, same subject:")
				for _, m := range w.Later {
					fmt.Fprintf(&b, "\n  + %s  %s: %s  (id %s)", m.Time, senderLabel(m), displaySnippet(m), m.ID)
				}
			}
		}
	}
	if out.HasMore && out.NextCursor != "" {
		fmt.Fprintf(&b, "\n\nOlder matches: before=%s", out.NextCursor)
	}
	for _, note := range out.Notes {
		fmt.Fprintf(&b, "\nNote: %s", note)
	}
	return b.String()
}

func planUnifiedSearch(query, rawMatch, cursor string) (mode, cleanQuery string, err error) {
	m := strings.ToLower(strings.TrimSpace(rawMatch))
	if m == "" {
		m = "auto"
	}
	switch m {
	case "auto", "hybrid", "words":
	default:
		return "", "", fmt.Errorf("match %q: use auto, hybrid, or words", rawMatch)
	}
	// Strip surrounding quotes for literal searches.
	q := strings.TrimSpace(query)
	first, n := utf8.DecodeRuneInString(q)
	last, mlen := utf8.DecodeLastRuneInString(q)
	quoted := len(q) >= n+mlen && (first == last && (first == '"' || first == '\'') ||
		first == '«' && last == '»' || (first == '“' || first == '„') && last == '”' ||
		first == '‘' && last == '’')
	if quoted {
		q = strings.TrimSpace(q[n : len(q)-mlen])
		if q == "" {
			return "", "", errors.New("query is empty inside quotes")
		}
	}
	if cursor != "" || m == "words" || quoted || looksLikeExactCode(q) {
		return "words", q, nil
	}
	return "hybrid", q, nil
}

// looksLikeExactCode detects phone numbers, invoice/microchip/reference codes,
// or URLs where exact substring matching is better than semantic similarity.
func looksLikeExactCode(q string) bool {
	fields := strings.Fields(q)
	if len(fields) != 1 {
		return false
	}
	tok := fields[0]
	if strings.Contains(tok, "://") || strings.Contains(tok, "@") {
		return true
	}
	digits, letters := 0, 0
	for _, r := range tok {
		if unicode.IsDigit(r) {
			digits++
		} else if unicode.IsLetter(r) {
			letters++
		}
	}
	return digits >= 4 || (digits >= 2 && letters >= 1 && len(tok) >= 5)
}

func activeNoCatchupExclusions(rules store.ChatTagRules, query string) map[string]bool {
	qWords := map[string]bool{}
	for _, w := range store.NameWords(query) {
		for _, f := range store.InflectionForms(w) {
			qWords[f] = true
		}
	}
	out := map[string]bool{}
	for cid := range rules.NoCatchupChats {
		named := false
		if name := rules.NoCatchupChatNames[cid]; name != "" {
			for _, nw := range store.NameWords(name) {
				if utf8.RuneCountInString(nw) >= 3 && qWords[nw] {
					named = true
					break
				}
			}
		}
		if !named {
			out[cid] = true
		}
	}
	return out
}

type personBoostPlan struct {
	chats         []string
	strippedQuery string
	names         map[string]bool
}

func (s *server) extractPersonBoost(ctx context.Context, query string, excludeNoCatchup, privateChats map[string]bool) *personBoostPlan {
	words := splitRawWords(query)
	if len(words) < 2 {
		return nil
	}
	// Title Case queries (>50% title-cased words) are formatting, not person names.
	titleCased := 0
	for _, w := range words {
		if isTitleCaseWord(w) {
			titleCased++
		}
	}
	if titleCased*2 > len(words) {
		return nil
	}
	type cand struct {
		idx    int
		folded string
	}
	var cands []cand
	for i, w := range words {
		if !isTitleCaseWord(w) || utf8.RuneCountInString(w) < 3 {
			continue
		}
		f := store.Fold(w)
		if store.IsTemporalName(f) || store.IsQueryStopword(f) {
			continue
		}
		cands = append(cands, cand{idx: i, folded: f})
	}
	if len(cands) == 0 {
		return nil
	}
	directChats, err := s.store.DirectChatsWithNames(ctx)
	if err != nil || len(directChats) == 0 {
		return nil
	}
	type chatWords struct {
		chatID string
		words  map[string]bool
	}
	var pool []chatWords
	for _, c := range directChats {
		if excludeNoCatchup[c.ChatID] || privateChats[c.ChatID] {
			continue
		}
		ws := map[string]bool{}
		for _, n := range c.Names {
			for _, w := range store.NameWords(n) {
				ws[w] = true
			}
		}
		if len(ws) > 0 {
			pool = append(pool, chatWords{chatID: c.ChatID, words: ws})
		}
	}
	matchedChats := map[string]bool{}
	matchedIdx := map[int]bool{}
	matchedNames := map[string]bool{}
	for _, c := range cands {
		wanted := map[string]bool{}
		for _, f := range store.InflectionForms(c.folded) {
			wanted[f] = true
			for _, d := range store.DiminutivesOf(f) {
				wanted[d] = true
			}
		}
		var hits []string
		for _, cw := range pool {
			for w := range wanted {
				if cw.words[w] {
					hits = append(hits, cw.chatID)
					break
				}
			}
		}
		if len(hits) >= 1 && len(hits) <= maxPersonBoostChat {
			for _, id := range hits {
				matchedChats[id] = true
			}
			matchedIdx[c.idx] = true
			matchedNames[c.folded] = true
		}
	}
	if len(matchedChats) == 0 || len(matchedChats) > maxPersonBoostChat {
		return nil
	}
	drop := map[int]bool{}
	for idx := range matchedIdx {
		drop[idx] = true
		if idx > 0 && store.Fold(words[idx-1]) == "lui" {
			drop[idx-1] = true
		}
	}
	var kept []string
	for i, w := range words {
		if !drop[i] {
			kept = append(kept, w)
		}
	}
	stripped := strings.Join(kept, " ")
	if len(store.ContentTokens(stripped)) < 1 {
		return nil
	}
	chats := make([]string, 0, len(matchedChats))
	for id := range matchedChats {
		chats = append(chats, id)
	}
	sort.Strings(chats)
	return &personBoostPlan{chats: chats, strippedQuery: stripped, names: matchedNames}
}

func applyNamedEvidence(
	hits []store.HybridHit,
	query string,
	ctxRows map[store.MessageKey][]store.Message,
	ctxMT map[store.MessageKey]store.MediaText,
	chatNames, senderNames map[string]string,
	knownNames map[string]bool,
) []store.HybridHit {
	words := splitRawWords(query)
	titleCased := 0
	for _, w := range words {
		if isTitleCaseWord(w) {
			titleCased++
		}
	}
	if titleCased*2 > len(words) {
		return hits
	}
	var names []string
	for i := 1; i < len(words); i++ {
		w := words[i]
		if !isTitleCaseWord(w) || utf8.RuneCountInString(w) < 3 {
			continue
		}
		f := store.Fold(w)
		if store.IsTemporalName(f) {
			continue
		}
		okName := knownNames[f] || store.IsNamePreposition(store.Fold(words[i-1]))
		if !okName {
			for _, form := range store.InflectionForms(f) {
				if store.IsFirstName(form) {
					okName = true
					break
				}
			}
		}
		if okName {
			names = append(names, f)
		}
	}
	if len(names) == 0 {
		return hits
	}
	out := make([]store.HybridHit, 0, len(hits))
	for _, h := range hits {
		k := store.MessageKey{ChatID: h.Message.ChatID, MessageID: h.Message.ID}
		contextMsgs := ctxRows[k]
		if len(contextMsgs) == 0 {
			contextMsgs = []store.Message{h.Message}
		}
		tokens := map[string]bool{}
		addWords := func(s string) {
			for _, w := range store.NameWords(s) {
				for _, f := range store.InflectionForms(w) {
					tokens[f] = true
				}
			}
		}
		addWords(chatNames[h.Message.ChatID])
		for _, m := range contextMsgs {
			mk := store.MessageKey{ChatID: m.ChatID, MessageID: m.ID}
			mt := ctxMT[mk]
			addWords(m.Text + "\n" + mt.Transcript + "\n" + mt.OCR + "\n" + mt.Doc)
			if !m.FromMe {
				addWords(senderNames[m.SenderID])
			}
		}
		allPresent := true
		for _, n := range names {
			found := false
			for _, f := range store.InflectionForms(n) {
				if tokens[f] {
					found = true
					break
				}
			}
			if !found {
				allPresent = false
				break
			}
		}
		if allPresent {
			out = append(out, h)
		}
	}
	return out
}

func diversifyHits(ranked []store.HybridHit, boostChats map[string]bool, boostCap int) []store.HybridHit {
	type profile struct {
		norm  string
		words map[string]bool
	}
	makeProfile := func(text string) profile {
		folded := store.Fold(text)
		ws := map[string]bool{}
		for _, w := range store.NameWords(folded) {
			ws[w] = true
		}
		return profile{norm: strings.Join(strings.Fields(folded), " "), words: ws}
	}
	nearDup := func(a, b map[string]bool) bool {
		if len(a) == 0 || len(b) == 0 {
			return false
		}
		shared := 0
		for w := range a {
			if b[w] {
				shared++
			}
		}
		return float64(shared)/float64(len(a)+len(b)-shared) >= nearDupJaccard
	}

	var picked, overflow, duplicates []store.HybridHit
	perChat := map[string]int{}
	var chosen []profile
	said := map[string]bool{}
	for _, hit := range ranked {
		full := strings.TrimSpace(hit.Message.Text + " " + hit.MediaText.Transcript + " " + hit.MediaText.OCR + " " + hit.MediaText.Doc)
		exact := strings.Join(strings.Fields(full), " ")
		if exact != "" {
			if said[exact] {
				continue
			}
			said[exact] = true
		}
		cur := makeProfile(full)
		isDup := false
		if cur.norm != "" {
			for _, p := range chosen {
				if p.norm == cur.norm || nearDup(p.words, cur.words) {
					isDup = true
					break
				}
			}
		}
		if isDup {
			duplicates = append(duplicates, hit)
			continue
		}
		capForChat := chatSlotCap
		if boostChats[hit.Message.ChatID] {
			capForChat = boostCap
		}
		if perChat[hit.Message.ChatID] >= capForChat {
			overflow = append(overflow, hit)
			continue
		}
		perChat[hit.Message.ChatID]++
		picked = append(picked, hit)
		chosen = append(chosen, cur)
	}
	out := make([]store.HybridHit, 0, len(picked)+len(overflow)+len(duplicates))
	out = append(out, picked...)
	out = append(out, overflow...)
	out = append(out, duplicates...)
	return out
}

func subjectStems(m store.Message, mt store.MediaText) map[string]bool {
	stems := map[string]bool{}
	for _, w := range store.NameWords(m.Text + "\n" + mt.Transcript + "\n" + mt.OCR + "\n" + mt.Doc) {
		if utf8.RuneCountInString(w) < 4 || store.IsQueryStopword(w) || store.IsChatFiller(w) {
			continue
		}
		r := []rune(w)
		if len(r) > 5 {
			r = r[:5]
		}
		stems[string(r)] = true
	}
	return stems
}

func (s *server) laterMessagesForHits(
	ctx context.Context,
	hits []store.HybridHit,
	ctxRows map[store.MessageKey][]store.Message,
	since, until int64,
	scope searchScope,
) map[store.MessageKey][]store.Message {
	out := map[store.MessageKey][]store.Message{}
	// Group hits by chat so multiple top hits in the same chat share one SQL query.
	byChat := map[string][]store.HybridHit{}
	for _, h := range hits {
		stems := subjectStems(h.Message, h.MediaText)
		if len(stems) < 2 {
			continue
		}
		byChat[h.Message.ChatID] = append(byChat[h.Message.ChatID], h)
	}
	for chatID, group := range byChat {
		sort.Slice(group, func(i, j int) bool {
			if group[i].Message.TS != group[j].Message.TS {
				return group[i].Message.TS < group[j].Message.TS
			}
			return group[i].Message.ID < group[j].Message.ID
		})
		earliest := group[0].Message
		cands, err := s.store.MessagesLater(ctx, chatID, earliest.TS, earliest.ID, laterScan, since, until)
		if err != nil || len(cands) == 0 {
			continue
		}
		cands = scope.filter(s.store, cands)
		keys := make([]store.MessageKey, len(cands))
		for i, c := range cands {
			keys[i] = store.MessageKey{ChatID: c.ChatID, MessageID: c.ID}
		}
		candMT, _ := s.store.MediaTextForMessages(ctx, keys)
		candStems := make(map[store.MessageKey]map[string]bool, len(cands))
		for i, c := range cands {
			candStems[keys[i]] = subjectStems(c, candMT[keys[i]])
		}
		for _, h := range group {
			k := store.MessageKey{ChatID: h.Message.ChatID, MessageID: h.Message.ID}
			anchorStems := subjectStems(h.Message, h.MediaText)
			shownSet := map[string]bool{h.Message.ID: true}
			for _, m := range ctxRows[k] {
				shownSet[m.ID] = true
			}
			var matched []store.Message
			for _, c := range cands {
				if c.TS < h.Message.TS || (c.TS == h.Message.TS && c.ID <= h.Message.ID) {
					continue
				}
				if shownSet[c.ID] {
					continue
				}
				ck := store.MessageKey{ChatID: c.ChatID, MessageID: c.ID}
				shared := 0
				for st := range candStems[ck] {
					if anchorStems[st] {
						shared++
						if shared >= 2 {
							break
						}
					}
				}
				if shared >= 2 {
					matched = append(matched, c)
					if len(matched) >= laterShown {
						break
					}
				}
			}
			// Reverse to chronological order.
			for i, j := 0, len(matched)-1; i < j; i, j = i+1, j-1 {
				matched[i], matched[j] = matched[j], matched[i]
			}
			if len(matched) > 0 {
				out[k] = matched
			}
		}
	}
	return out
}

// A context window already inherits its anchor's chat, tag and time bounds.
// Apply the remaining filters before loading media or using neighbors as evidence.
type searchScope struct {
	broad                         bool
	privateChats, privateContacts map[string]bool
	sender, intent                string
}

func (q searchScope) private(m store.Message) bool {
	return q.privateChats[m.ChatID] || (!m.FromMe && q.privateContacts[m.SenderID])
}

func (q searchScope) filter(st *store.Store, msgs []store.Message) []store.Message {
	out := msgs[:0]
	for _, m := range msgs {
		if m.Kind == "unsent" || q.private(m) || q.intent != "" && q.intent != m.Intent {
			continue
		}
		if q.sender == "me" {
			if !m.FromMe {
				continue
			}
		} else if q.sender != "" && st.CanonicalContactID(m.SenderID) != q.sender {
			continue
		}
		out = append(out, m)
	}
	return out
}

func filterPrivateContext(msgs []store.Message, excludePrivateChats, privateContacts map[string]bool, senderID string) []store.Message {
	if len(excludePrivateChats) == 0 && len(privateContacts) == 0 {
		return msgs
	}
	out := make([]store.Message, 0, len(msgs))
	for _, m := range msgs {
		if len(excludePrivateChats) > 0 && excludePrivateChats[m.ChatID] {
			continue
		}
		if !m.FromMe && privateContacts[m.SenderID] && m.SenderID != senderID {
			continue
		}
		out = append(out, m)
	}
	return out
}

func contextExcerpt(text, query string, maxRunes int) string {
	runes := []rune(text)
	if len(runes) <= maxRunes {
		return text
	}
	tokens := store.ContentTokens(query)
	if len(tokens) == 0 {
		return string(runes[:maxRunes]) + "..."
	}
	folded := store.Fold(text)
	bestByte := 0
	bestScore := 0
	// Scan candidate byte offsets where query tokens occur.
	for _, tok := range tokens {
		if idx := strings.Index(folded, tok); idx >= 0 {
			start := max(0, idx-150)
			end := min(len(folded), start+maxRunes*2)
			win := folded[start:end]
			score := 0
			for _, t2 := range tokens {
				if strings.Contains(win, t2) {
					score++
				}
			}
			if score > bestScore {
				bestScore = score
				bestByte = start
			}
		}
	}
	startRune := utf8.RuneCountInString(text[:min(bestByte, len(text))])
	if startRune+maxRunes > len(runes) {
		startRune = max(0, len(runes)-maxRunes)
	}
	endRune := min(len(runes), startRune+maxRunes)
	prefix := ""
	if startRune > 0 {
		prefix = "..."
	}
	suffix := ""
	if endRune < len(runes) {
		suffix = "..."
	}
	return prefix + string(runes[startRune:endRune]) + suffix
}

func splitRawWords(s string) []string {
	var out []string
	var cur strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func isTitleCaseWord(w string) bool {
	runes := []rune(w)
	if len(runes) < 2 {
		return false
	}
	return unicode.IsUpper(runes[0]) && unicode.IsLower(runes[1])
}

// resolveChatInput accepts a chat_id, a live group JID, or an unambiguous
// person/group name (matching wazap's chat_id name resolution).
func (s *server) resolveChatInput(ctx context.Context, raw string) (*store.Chat, error) {
	id := strings.TrimSpace(raw)
	if id == "" {
		return nil, errors.New("chat_id is required; pass a chat_id or name from list_chats or find_contacts")
	}
	if chat, err := s.store.Chat(ctx, id); err == nil {
		return chat, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("read chat: %w", err)
	}
	if chat, err := s.store.ChatByLiveJID(ctx, id); err == nil {
		return chat, nil
	}
	matches, err := s.store.FindContacts(ctx, id, 100)
	if err != nil {
		return nil, fmt.Errorf("chat_id %q not found; use find_contacts or list_chats for a valid id", id)
	}
	var withChat []store.Contact
	seen := map[string]bool{}
	for _, c := range matches {
		if c.ChatID != "" && !seen[c.ChatID] {
			seen[c.ChatID] = true
			withChat = append(withChat, c)
		}
	}
	if len(withChat) == 1 {
		return s.store.Chat(ctx, withChat[0].ChatID)
	}
	if len(withChat) > 1 {
		var parts []string
		for _, c := range withChat[:min(len(withChat), 6)] {
			parts = append(parts, fmt.Sprintf("%s (chat_id=%s)", displayName(c.Name), c.ChatID))
		}
		return nil, fmt.Errorf("chat_id %q is ambiguous (%d chats match: %s); pass an explicit chat_id or an array of chat_ids in search", id, len(withChat), strings.Join(parts, ", "))
	}
	return nil, fmt.Errorf("chat_id %q not found; use find_contacts or list_chats to get a valid one", id)
}

// resolveChatListInput parses chat_id as either a single string or an array of
// up to 10 strings (each a chat_id or unambiguous contact/group name).
func (s *server) resolveChatListInput(ctx context.Context, raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	var inputs []string
	switch v := raw.(type) {
	case string:
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			inputs = []string{trimmed}
		}
	case []string:
		for _, item := range v {
			if trimmed := strings.TrimSpace(item); trimmed != "" {
				inputs = append(inputs, trimmed)
			}
		}
	case []any:
		for _, item := range v {
			str, ok := item.(string)
			if !ok {
				return nil, errors.New("chat_id array entries must be strings")
			}
			if trimmed := strings.TrimSpace(str); trimmed != "" {
				inputs = append(inputs, trimmed)
			}
		}
	default:
		return nil, errors.New("chat_id must be a string or an array of up to 10 chat ids")
	}
	if len(inputs) == 0 {
		return nil, nil
	}
	if len(inputs) > maxMultiChats {
		return nil, fmt.Errorf("chat_id accepts at most %d chats at once", maxMultiChats)
	}
	seen := map[string]bool{}
	var out []string
	for _, entry := range inputs {
		chat, err := s.resolveChatInput(ctx, entry)
		if err != nil {
			return nil, err
		}
		if !seen[chat.ID] {
			seen[chat.ID] = true
			out = append(out, chat.ID)
		}
	}
	// Only multi-chat reads follow confirmed local links. Single-chat reads
	// and all recipient selection retain their exact chat.
	return s.store.ExpandSearchChats(ctx, out)
}

// resolveSenderInput resolves "me", a contact_id, or an unambiguous person name.
func (s *server) resolveSenderInput(ctx context.Context, raw string) (string, error) {
	val := strings.TrimSpace(raw)
	if val == "" {
		return "", nil
	}
	if strings.EqualFold(val, "me") || strings.EqualFold(val, "you") {
		return "me", nil
	}
	if _, err := s.store.GetContact(ctx, val); err == nil {
		return s.store.CanonicalContactID(val), nil
	}
	matches, err := s.store.FindContacts(ctx, val, 100)
	if err != nil || len(matches) == 0 {
		// Pass through as literal sender_id (might be a raw export/legacy id).
		return val, nil
	}
	var people []store.Contact
	for _, c := range matches {
		if c.Kind != "group" {
			people = append(people, c)
		}
	}
	if len(people) == 1 {
		return people[0].ID, nil
	}
	if len(people) > 1 {
		var parts []string
		for _, p := range people[:min(len(people), 6)] {
			parts = append(parts, fmt.Sprintf("%s (contact_id=%s)", displayName(p.Name), p.ID))
		}
		return "", fmt.Errorf("from %q is ambiguous (%s); pass contact_id", val, strings.Join(parts, ", "))
	}
	return val, nil
}

func optionalSearchTag(raw string) (string, error) {
	cleaned := strings.TrimPrefix(strings.TrimSpace(raw), "#")
	if cleaned == "" {
		return "", nil
	}
	tag, err := store.ParseContactTag(cleaned)
	if err != nil {
		return "", err
	}
	return tag.String(), nil
}

func (s *server) searchVisibility(ctx context.Context, chats []string, sender, tag, query string) (store.ChatTagRules, map[string]bool, map[string]bool, error) {
	if s.archiveReader {
		// Exclude every hidden chat before ranking. A name in a broad query
		// must never opt a muted person into the shared search.
		rules, err := s.store.ArchiveVisibility(ctx)
		return rules, rules.PrivateChats, rules.PrivateChats, err
	}
	rules, err := s.store.TagChatRules(ctx)
	if err != nil {
		return rules, nil, nil, fmt.Errorf("read search visibility: %w", err)
	}
	var private, muted map[string]bool
	if len(chats) == 0 && !rules.PrivateContacts[sender] {
		private = rules.PrivateChats
	}
	if len(chats) == 0 && sender == "" && tag == "" {
		muted = activeNoCatchupExclusions(rules, query)
	}
	return rules, private, muted, nil
}
func excludedAuthors(rules store.ChatTagRules, chats []string, sender string) map[string]bool {
	if len(chats) > 0 || rules.PrivateContacts[sender] {
		return nil
	}
	return rules.PrivateContacts
}
func combinedSearchExclusions(private, muted map[string]bool) map[string]bool {
	if len(muted) == 0 {
		return private
	}
	out := map[string]bool{}
	for id := range private {
		out[id] = true
	}
	for id := range muted {
		out[id] = true
	}
	return out
}
