package store

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/razvangirgiz/mezzenger/internal/embed"
)

const (
	// RRFK is Reciprocal Rank Fusion's damping constant (matching wazap).
	RRFK = 60
	// RecencyMinWeight is the floor for age weighting of semantic hits.
	RecencyMinWeight = 0.7
	// DefaultRecencyHalfLife is 30 days (matching wazap).
	DefaultRecencyHalfLife = 30 * 24 * time.Hour

	hybridMinTokenChars = 3
	hybridMaxTokens     = 12
	lexicalPairFrom     = 3
	lexicalMinMatches   = 2
	looseFloorShare     = 0.7
	defaultHybridCands  = 100
)

// HybridQuery configures a fused lexical + semantic search across messages,
// OCR text, document text, and voice transcripts.
type HybridQuery struct {
	Text       string
	ChatIDs    []string
	SenderID   string
	ContactTag string
	Since      int64
	Until      int64
	Intent     string
	// Hide these rows before lexical or vector candidate limits. They never
	// contribute to the UI's count of omitted chats.
	HideChatIDs, HideSenderIDs map[string]bool
	ExcludeChatIDs             map[string]bool // muted chats counted for the ordinary UI
	Limit                      int
	LexicalCandidates          int
	SemanticCandidates         int
	MinSimilarity              float64
	RecencyHalfLife            time.Duration
	// QueryVector is optional; when nil and emb != nil, HybridSearch embeds Text.
	QueryVector []float32
}

// HybridHit is one ranked search match carrying lexical and semantic ranks.
type HybridHit struct {
	Message      Message
	MediaText    MediaText
	Score        float64
	LexicalRank  int
	SemanticRank int
	Similarity   float64
	HasSim       bool
	ContextScore float64
}

// HybridResult is the fused output of HybridSearch.
type HybridResult struct {
	Hits            []HybridHit
	Semantic        bool
	Model           string
	Indexed         int
	Pending         int
	LexicalCapped   bool
	ExcludedLexical int
	ExcludedChatIDs []string
}

type queryToken struct {
	folded      string
	length      int
	significant bool
}

// HybridWords splits a query into trigram-indexed tokens and short significant
// tokens (digits, acronyms like "UK", "42"), mirroring wazap's hybridWords.
func HybridWords(query string) (trigram, short []string) {
	seen := map[string]bool{}
	var words []queryToken
	var prev string
	var cur strings.Builder
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		orig := cur.String()
		cur.Reset()
		if strings.EqualFold(orig, "cât") || strings.EqualFold(orig, "câte") || strings.EqualFold(orig, "câți") {
			return
		}
		folded := Fold(orig)
		// Romanian "mai" is usually an adverb, but in a date it is May.
		// Check before deduplication: both uses can occur in one query.
		month := folded == "mai" && (prev == "in" || prev == "din" || prev == "lui" ||
			prev == "luna" || (prev != "" && prev[0] >= '0' && prev[0] <= '9'))
		prev = folded
		if folded == "" || seen[folded] || (!month && searchFiller(folded)) {
			return
		}
		seen[folded] = true
		hasDigit := false
		allUpper := true
		runeCount := 0
		for _, r := range orig {
			runeCount++
			if unicode.IsDigit(r) {
				hasDigit = true
				allUpper = false
			} else if !unicode.IsUpper(r) {
				allUpper = false
			}
		}
		sig := hasDigit || (allUpper && runeCount >= 2)
		words = append(words, queryToken{
			folded:      folded,
			length:      utf8.RuneCountInString(folded),
			significant: sig,
		})
	}
	for _, r := range query {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()

	for _, w := range words {
		if w.length >= hybridMinTokenChars {
			trigram = append(trigram, w.folded)
		} else if w.significant {
			short = append(short, w.folded)
		}
	}
	if len(trigram) > hybridMaxTokens {
		trigram = trigram[:hybridMaxTokens]
	}
	rem := max(0, hybridMaxTokens-len(trigram))
	if len(short) > rem {
		short = short[:rem]
	}
	return trigram, short
}

// ContentTokens returns the non-stopword folded tokens of a query.
func ContentTokens(query string) []string {
	tri, sh := HybridWords(query)
	all := append(tri, sh...)
	out := make([]string, 0, len(all))
	for _, tok := range all {
		if !IsQueryStopword(tok) {
			out = append(out, tok)
		}
	}
	return out
}

func recencyWeight(tsMS int64, nowMS int64, halfLife time.Duration) float64 {
	if halfLife <= 0 || tsMS <= 0 {
		return 1
	}
	age := float64(max(int64(0), nowMS-tsMS))
	return RecencyMinWeight + (1-RecencyMinWeight)*math.Pow(0.5, age/float64(halfLife.Milliseconds()))
}

func ftsQuote(word string) string {
	return `"` + strings.ReplaceAll(word, `"`, `""`) + `"`
}

// HybridSearch combines IDF-weighted lexical retrieval (with Romanian inflected
// forms, chat/sender name matching, OCR/doc/transcript search, and capped
// high-frequency term penalty) with recency-weighted vector search via RRF.
func (s *Store) HybridSearch(ctx context.Context, emb embed.Embedder, q HybridQuery) (HybridResult, error) {
	query := strings.TrimSpace(q.Text)
	if query == "" {
		return HybridResult{}, ErrEmptyQuery
	}
	limit := clampLimit(q.Limit)
	lexWant := q.LexicalCandidates
	if lexWant <= 0 {
		lexWant = defaultHybridCands
	}
	semWant := q.SemanticCandidates
	if semWant <= 0 {
		semWant = defaultHybridCands
	}

	var res HybridResult
	plan := rewriteHybrid(query)
	if local, _ := emb.(embed.Local); len(q.QueryVector) == 0 && local != nil && local.IsLocal() {
		// Indexing of the backlog happens in the background worker, or here
		// as a fast bounded catch-up for the local hash.
		_, _, _ = s.IndexEmbeddingsBatch(ctx, emb, maxIndexBatch)
	}

	// The word search and the index counts do not need the query vector, so
	// they run while the model computes it. An archive snapshot or an
	// in-memory database has one connection, and stays sequential.
	var lex lexResult
	var lexErr error
	var indexed, pending int
	var side sync.WaitGroup
	run := func(f func()) { f() }
	if s.db.r != nil && s.db.snapshot == nil {
		run = side.Go
	}
	run(func() { lex, lexErr = s.lexicalCandidates(ctx, query, plan, q, lexWant) })
	if emb != nil {
		run(func() {
			if idx, pend, err := s.EmbeddingCounts(ctx, emb.Name()); err == nil {
				indexed, pending = idx, pend
			}
		})
	}

	var queryVec []float32
	if len(q.QueryVector) > 0 {
		queryVec = embed.Normalize(q.QueryVector)
		res.Semantic = true
		if emb != nil {
			res.Model = emb.Name()
		}
	} else if emb != nil {
		vec, err := s.EmbedQueryCached(ctx, emb, query)
		if err == nil && len(vec) > 0 && embed.Dot(vec, vec) > 0 {
			queryVec = vec
			res.Semantic = true
			res.Model = emb.Name()
		}
	}

	if emb != nil {
		res.Model = emb.Name()
	}
	side.Wait()
	if lexErr != nil {
		return HybridResult{}, lexErr
	}
	res.Indexed, res.Pending = indexed, pending
	res.LexicalCapped = lex.capped
	res.ExcludedLexical = lex.excluded
	res.ExcludedChatIDs = lex.excludedChatIDs

	var semHits, voiceHits []ScoredMessage
	voiceSearch := plan.voiceRequest && emb != nil && !strings.HasPrefix(emb.Name(), "local-hash")
	if len(queryVec) > 0 && emb != nil {
		var err error
		semHits, err = s.semanticCandidates(ctx, emb.Name(), queryVec, q, semWant, false)
		if err != nil {
			// Semantic failure degrades gracefully to lexical-only results.
			res.Semantic = false
			queryVec = nil
		} else if voiceSearch {
			// A translated voice note can fall outside the ordinary vector
			// window. Reuse the same query vector, filters and similarity
			// threshold. The ordinary candidates survive an unavailable index.
			voiceHits, _ = s.semanticCandidates(ctx, emb.Name(), queryVec, q, min(semWant, 12), true)
		}
	}

	type fusedEntry struct {
		key          MessageKey
		score        float64
		lexicalRank  int
		semanticRank int
		similarity   float64
		hasSim       bool
		ts           int64
	}
	fused := map[MessageKey]*fusedEntry{}
	for i, cand := range lex.ranked {
		fused[cand.key] = &fusedEntry{
			key:         cand.key,
			score:       1.0 / float64(RRFK+i+1),
			lexicalRank: i + 1,
			ts:          cand.ts,
		}
	}
	for _, candidates := range [][]ScoredMessage{voiceHits, semHits} {
		for i, hit := range candidates {
			k := MessageKey{ChatID: hit.ChatID, MessageID: hit.ID}
			if e := fused[k]; e != nil && e.semanticRank > 0 {
				continue // The same vector may be found in both searches.
			}
			contrib := 1.0 / float64(RRFK+i+1)
			if e, ok := fused[k]; ok {
				e.score += contrib
				e.semanticRank = i + 1
				e.similarity = hit.Score
				e.hasSim = true
				if hit.TS > e.ts {
					e.ts = hit.TS
				}
			} else {
				fused[k] = &fusedEntry{
					key:          k,
					score:        contrib,
					semanticRank: i + 1,
					similarity:   hit.Score,
					hasSim:       true,
					ts:           hit.TS,
				}
			}
		}
	}

	// Weak and loose lexical candidates must prove relevance via cosine similarity.
	if len(lex.weak) > 0 || (len(lex.loose) > 0 && len(queryVec) > 0) {
		var needSim []MessageKey
		for k := range lex.weak {
			if e := fused[k]; e != nil && e.semanticRank == 0 {
				needSim = append(needSim, k)
			}
		}
		if len(queryVec) > 0 {
			for k := range lex.loose {
				if e := fused[k]; e != nil && e.semanticRank == 0 && !lex.weak[k] {
					needSim = append(needSim, k)
				}
			}
		}
		var cosines map[MessageKey]float64
		if len(needSim) > 0 && len(queryVec) > 0 && emb != nil {
			cosines = s.cachedSimilarities(ctx, emb.Name(), queryVec, needSim)
		}
		for k := range lex.weak {
			e := fused[k]
			if e == nil || e.semanticRank > 0 {
				continue
			}
			sim := cosines[k]
			if sim <= 0 || sim < q.MinSimilarity {
				delete(fused, k)
			} else {
				e.similarity = sim
				e.hasSim = true
			}
		}
		if len(queryVec) > 0 {
			looseFloor := q.MinSimilarity * looseFloorShare
			for k := range lex.loose {
				e := fused[k]
				if e == nil || e.semanticRank > 0 {
					continue
				}
				if sim, ok := cosines[k]; ok && sim < looseFloor {
					delete(fused, k)
				}
			}
		}
	}

	// Rerank the bounded union before truncating, including semantic-only
	// hits outside the lexical window.
	keys := make([]MessageKey, 0, len(fused))
	for k := range fused {
		keys = append(keys, k)
	}
	msgs, err := s.messagesByKeysPlain(ctx, keys)
	if err != nil {
		return HybridResult{}, err
	}
	mediaTexts, err := s.MediaTextForMessages(ctx, keys)
	if err != nil {
		return HybridResult{}, err
	}

	res.Hits = make([]HybridHit, 0, len(fused))
	for _, e := range fused {
		m, ok := msgs[e.key]
		if !ok || m.Kind == "unsent" || q.HideChatIDs[m.ChatID] || (!m.FromMe && q.HideSenderIDs[m.SenderID]) {
			continue
		}
		mt := mediaTexts[e.key]
		mediaScore := plan.mediaBonus(mt)
		if voiceSearch && e.semanticRank > 0 {
			mediaScore = max(mediaScore, plan.voiceBonus(m, mt, e.similarity))
		}
		res.Hits = append(res.Hits, HybridHit{
			Message:      m,
			MediaText:    mt,
			Score:        e.score + plan.bonus(plan.evidence(NameWords(EmbeddableText(m.Text, mt)))) + mediaScore,
			LexicalRank:  e.lexicalRank,
			SemanticRank: e.semanticRank,
			Similarity:   e.similarity,
			HasSim:       e.hasSim,
		})
	}
	sort.Slice(res.Hits, func(i, j int) bool {
		a, b := res.Hits[i], res.Hits[j]
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		if a.Message.TS != b.Message.TS {
			return a.Message.TS > b.Message.TS
		}
		if a.Message.ChatID != b.Message.ChatID {
			return a.Message.ChatID < b.Message.ChatID
		}
		return a.Message.ID > b.Message.ID
	})
	if len(res.Hits) > limit {
		res.Hits = res.Hits[:limit]
	}
	return res, nil
}

// VectorSearchScoped searches stored vectors restricted to chatIDs using an
// already-normalized query vector (used for person-boost in broad queries).
func (s *Store) VectorSearchScoped(ctx context.Context, model string, queryVec []float32, chatIDs []string, since, until int64, limit int, minSim float64, halfLife time.Duration) ([]ScoredMessage, error) {
	if len(queryVec) == 0 || model == "" || len(chatIDs) == 0 {
		return nil, nil
	}
	return s.semanticCandidates(ctx, model, queryVec, HybridQuery{
		ChatIDs:         chatIDs,
		Since:           since,
		Until:           until,
		MinSimilarity:   minSim,
		RecencyHalfLife: halfLife,
	}, limit, false)
}

func (s *Store) semanticCandidates(ctx context.Context, model string, queryVec []float32, q HybridQuery, limit int, transcriptsOnly bool) ([]ScoredMessage, error) {
	vecs, err := s.vectorIndex(ctx, model)
	if err != nil {
		return nil, err
	}
	if len(vecs.entries) == 0 {
		return nil, nil
	}
	var allowed map[int64]vectorLocation
	if transcriptsOnly || len(q.HideChatIDs) > 0 || len(q.HideSenderIDs) > 0 || len(q.ExcludeChatIDs) > 0 || len(q.ChatIDs) > 0 || q.SenderID != "" || q.ContactTag != "" || q.Since > 0 || q.Until > 0 || q.Intent != "" {
		allowed, err = s.filteredVectorsHybrid(ctx, q, transcriptsOnly)
		if err != nil {
			return nil, err
		}
		if len(allowed) == 0 {
			return nil, nil
		}
	}
	// Admit by raw cosine similarity >= minSim (so old close matches are never
	// crowded out), then weigh by recency for ranking order (matching wazap).
	cands, _ := rankVectorHits(vecs, allowed, queryVec, q.MinSimilarity, limit+vectorHitSlack, nil)
	if len(cands) == 0 {
		return nil, nil
	}
	sq := SemanticQuery{
		ExcludeChatIDs: q.HideChatIDs, ExcludeSenderIDs: q.HideSenderIDs,
		SenderID: q.SenderID,
		Since:    q.Since,
		Until:    q.Until,
	}
	hits, err := s.readVectorHits(ctx, sq, model, cands, nil, limit+vectorHitSlack)
	if err != nil {
		return nil, err
	}
	nowMS := time.Now().UnixMilli()
	type weighed struct {
		hit      ScoredMessage
		weighted float64
	}
	ranked := make([]weighed, 0, len(hits))
	for _, h := range hits {
		if q.Intent != "" && h.Intent != q.Intent {
			continue
		}
		if len(q.ExcludeChatIDs) > 0 && q.ExcludeChatIDs[h.ChatID] {
			continue
		}
		w := h.Score * recencyWeight(h.TS, nowMS, q.RecencyHalfLife)
		ranked = append(ranked, weighed{hit: h, weighted: w})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].weighted != ranked[j].weighted {
			return ranked[i].weighted > ranked[j].weighted
		}
		return scoredLess(ranked[j].hit, ranked[i].hit)
	})
	if len(ranked) > limit {
		ranked = ranked[:limit]
	}
	out := make([]ScoredMessage, len(ranked))
	for i, r := range ranked {
		out[i] = r.hit
	}
	return out, nil
}

func (s *Store) filteredVectorsHybrid(ctx context.Context, q HybridQuery, transcriptsOnly bool) (map[int64]vectorLocation, error) {
	where, args := s.hybridFilterSQL(q)
	where, args = excludeSearchRows(where, args, q.ExcludeChatIDs, nil)
	query := `SELECT m.rowid, m.chat_id, m.id, m.ts FROM messages m`
	if transcriptsOnly {
		query += ` JOIN message_media_text t ON t.chat_id=m.chat_id AND t.message_id=m.id
			AND t.kind='transcript' AND t.text<>'' AND m.text=''
			AND NOT EXISTS (SELECT 1 FROM message_media_text other
				WHERE other.chat_id=m.chat_id AND other.message_id=m.id AND other.kind<>'transcript' AND other.text<>'')`
	}
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, " AND ")
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]vectorLocation{}
	var rowID int64
	var loc vectorLocation
	for rows.Next() {
		if err = rows.Scan(&rowID, &loc.key.ChatID, &loc.key.MessageID, &loc.ts); err != nil {
			return nil, err
		}
		out[rowID] = loc
	}
	return out, rows.Err()
}

func (s *Store) cachedSimilarities(ctx context.Context, model string, queryVec []float32, keys []MessageKey) map[MessageKey]float64 {
	out := map[MessageKey]float64{}
	vecs, err := s.vectorIndex(ctx, model)
	if err != nil || vecs == nil {
		return out
	}
	want := make(map[MessageKey]bool, len(keys))
	for _, k := range keys {
		want[k] = true
	}
	for i := range vecs.entries {
		e := &vecs.entries[i]
		if want[e.key] {
			out[e.key] = embed.Dot(queryVec, e.vec)
		}
	}
	return out
}

type lexCandidate struct {
	key   MessageKey
	ts    int64
	score float64
}

type lexResult struct {
	ranked          []lexCandidate
	weak            map[MessageKey]bool
	loose           map[MessageKey]bool
	capped          bool
	excluded        int
	excludedChatIDs []string
}

func (s *Store) lexicalCandidates(ctx context.Context, query string, plan hybridPlan, q HybridQuery, want int) (lexResult, error) {
	trigram, short, tokenForms := plan.trigram, plan.short, plan.forms
	tokens := append(append([]string{}, trigram...), short...)
	if len(tokens) == 0 {
		return lexResult{}, nil
	}

	cands := map[MessageKey]int64{}
	weights := make(map[string]float64, len(tokens))
	excludedMsgs := map[MessageKey]bool{}
	excludedChats := map[string]bool{}
	capped := false

	take := func(found []lexRow, rawCount int) int {
		if rawCount > want {
			capped = true
		}
		taken := 0
		for _, r := range found {
			if len(q.ExcludeChatIDs) > 0 && q.ExcludeChatIDs[r.key.ChatID] {
				excludedMsgs[r.key] = true
				excludedChats[r.key.ChatID] = true
				continue
			}
			if taken >= want {
				capped = true
				break
			}
			cands[r.key] = r.ts
			taken++
		}
		return taken
	}

	// Fetch a little extra when ExcludeChatIDs is active so excluded bot chats
	// don't consume the caller's lexical candidate budget.
	fetchCap := want + 1
	if len(q.ExcludeChatIDs) > 0 {
		fetchCap = want*2 + 20
	}

	for _, tok := range trigram {
		forms := tokenForms[tok]
		var ftsForms []string
		for _, f := range forms {
			if utf8.RuneCountInString(f) >= 3 {
				ftsForms = append(ftsForms, f)
			}
		}
		if len(ftsForms) == 0 {
			ftsForms = []string{tok}
		}
		found, err := s.lookupTokenCandidates(ctx, ftsForms, q, fetchCap)
		if err != nil {
			return lexResult{}, err
		}
		matched := take(found, len(found))
		eff := matched
		if len(found) >= fetchCap || matched >= want {
			eff = want * 20
		}
		weights[tok] = 1.0 / math.Log2(2+float64(eff))
	}
	for _, tok := range short {
		found, err := s.scanShortCandidates(ctx, tok, q, fetchCap)
		if err != nil {
			return lexResult{}, err
		}
		matched := take(found, len(found))
		eff := matched
		if len(found) >= fetchCap || matched >= want {
			eff = want * 20
		}
		weights[tok] = 1.0 / math.Log2(2+float64(eff))
	}
	if len(trigram) > 1 {
		// Retrieval must not require every qualifier (e.g. a region) to
		// occur in the same turn as the action and its object.
		core := trigram
		if plan.verb != "" && plan.noun != "" {
			core = []string{plan.verb, plan.noun}
		}
		var groups [][]string
		for _, tok := range core {
			var group []string
			for _, form := range tokenForms[tok] {
				if utf8.RuneCountInString(form) >= 3 {
					group = append(group, form)
				}
			}
			groups = append(groups, group)
		}
		found, err := s.lookupAllTokenCandidates(ctx, groups, q, fetchCap)
		if err != nil {
			return lexResult{}, err
		}
		take(found, len(found))
	}

	exclChatList := make([]string, 0, len(excludedChats))
	for cid := range excludedChats {
		exclChatList = append(exclChatList, cid)
	}
	sort.Strings(exclChatList)

	if len(cands) == 0 {
		return lexResult{capped: capped, excluded: len(excludedMsgs), excludedChatIDs: exclChatList}, nil
	}

	keys := make([]MessageKey, 0, len(cands))
	for k := range cands {
		keys = append(keys, k)
	}
	msgs, err := s.messagesByKeysPlain(ctx, keys)
	if err != nil {
		return lexResult{}, err
	}
	mediaTexts, err := s.MediaTextForMessages(ctx, keys)
	if err != nil {
		return lexResult{}, err
	}
	chatIDs := make([]string, 0, len(msgs))
	senderIDs := make([]string, 0, len(msgs))
	for _, m := range msgs {
		chatIDs = append(chatIDs, m.ChatID)
		if !m.FromMe && m.SenderID != "" {
			senderIDs = append(senderIDs, m.SenderID)
		}
	}
	chats, err := s.ChatsByID(ctx, chatIDs)
	if err != nil {
		return lexResult{}, err
	}
	senderNames, err := s.ContactNames(ctx, senderIDs)
	if err != nil {
		return lexResult{}, err
	}

	phrase := strings.Join(strings.Fields(Fold(query)), " ")
	contentCount := 0
	for _, tok := range tokens {
		if !IsQueryStopword(tok) {
			contentCount++
		}
	}
	required := 0
	if contentCount == 0 {
		required = 1
	} else if contentCount >= lexicalPairFrom {
		required = lexicalMinMatches
	}

	ranked := make([]lexCandidate, 0, len(msgs))
	weak := map[MessageKey]bool{}
	loose := map[MessageKey]bool{}

	for k, m := range msgs {
		if m.Kind == "unsent" {
			continue
		}
		mt := mediaTexts[k]
		haystack := Fold(m.Text + "\n" + mt.Transcript + "\n" + mt.OCR + "\n" + mt.Doc)
		evidence := plan.evidence(NameWords(haystack))

		nameSet := map[string]bool{}
		addName := func(raw string) {
			if !IsRealName(raw) {
				return
			}
			for _, w := range NameWords(raw) {
				nameSet[w] = true
			}
		}
		if chat, ok := chats[m.ChatID]; ok {
			addName(chat.Name)
		}
		if !m.FromMe {
			addName(senderNames[m.SenderID])
		}

		score := 0.0
		matched := 0
		textMatched := 0
		for _, tok := range tokens {
			forms := tokenForms[tok]
			inText := evidence.matched[tok]
			if plan.roles[tok] == topic && len(forms) == 1 && len(tok) >= 4 {
				inText = inText || strings.Contains(haystack, tok)
			}
			inName := false
			if !inText && len(nameSet) > 0 {
				for _, form := range forms {
					if nameSet[form] {
						inName = true
						break
					}
					for _, rel := range DiminutivesOf(form) {
						if nameSet[rel] {
							inName = true
							break
						}
					}
					if inName {
						break
					}
				}
			}
			if !inText && !inName {
				continue
			}
			mult := 1.0
			if !inText {
				mult = 0.9
			}
			score += weights[tok] * mult
			if !IsQueryStopword(tok) {
				matched++
				if inText {
					textMatched++
				}
			}
		}
		effectiveMatched := 0
		if textMatched > 0 {
			effectiveMatched = matched
		}
		verbatim := len(tokens) > 1 && phrase != "" && strings.Contains(strings.Join(strings.Fields(haystack), " "), phrase)
		if verbatim {
			score += 1.0
		}
		if score == 0 {
			continue
		}
		score += plan.bonus(evidence) / topRank
		ranked = append(ranked, lexCandidate{key: k, ts: m.TS, score: score})
		if effectiveMatched < required && !verbatim && !evidence.namedAnswer {
			weak[k] = true
		} else if contentCount > 1 && contentCount < lexicalPairFrom && effectiveMatched < contentCount && !verbatim {
			loose[k] = true
		}
	}

	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		if ranked[i].ts != ranked[j].ts {
			return ranked[i].ts > ranked[j].ts
		}
		return ranked[i].key.MessageID > ranked[j].key.MessageID
	})
	if len(ranked) > want {
		ranked = ranked[:want]
	}

	return lexResult{
		ranked:          ranked,
		weak:            weak,
		loose:           loose,
		capped:          capped,
		excluded:        len(excludedMsgs),
		excludedChatIDs: exclChatList,
	}, nil
}

type lexRow struct {
	key MessageKey
	ts  int64
}

func (s *Store) hybridFilterSQL(q HybridQuery) (where []string, args []any) {
	where = append(where, "m.kind != 'unsent'")
	if len(q.ChatIDs) == 1 {
		where = append(where, "m.chat_id = ?")
		args = append(args, q.ChatIDs[0])
	} else if len(q.ChatIDs) > 1 {
		where = append(where, "m.chat_id IN ("+placeholders(len(q.ChatIDs))+")")
		for _, id := range q.ChatIDs {
			args = append(args, id)
		}
	}
	if q.SenderID != "" {
		if q.SenderID == "me" {
			where = append(where, "m.from_me = 1")
		} else {
			ids := s.contactIDsFor(q.SenderID)
			where = append(where, "m.sender_id IN ("+placeholders(len(ids))+")")
			for _, id := range ids {
				args = append(args, id)
			}
		}
	}
	if q.ContactTag != "" {
		where = append(where, `EXISTS (
			SELECT 1 FROM chats c WHERE c.id = m.chat_id AND (
				`+chatHasTaggedContact+`
				OR EXISTS (SELECT 1 FROM chat_labels l WHERE l.chat_id = c.id AND l.label = ?)
			)
		)`)
		args = append(args, q.ContactTag, q.ContactTag)
	}
	if q.Since > 0 {
		where = append(where, "m.ts >= ?")
		args = append(args, q.Since)
	}
	if q.Until > 0 {
		where = append(where, "m.ts < ?")
		args = append(args, q.Until)
	}
	if q.Intent != "" {
		where = append(where, "m.intent = ?")
		args = append(args, q.Intent)
	}
	return excludeSearchRows(where, args, q.HideChatIDs, q.HideSenderIDs)
}

func (s *Store) lookupTokenCandidates(ctx context.Context, forms []string, q HybridQuery, limit int) ([]lexRow, error) {
	baseWhere, baseArgs := s.hybridFilterSQL(q)
	if s.fts {
		quoted := make([]string, len(forms))
		for i, f := range forms {
			quoted[i] = ftsQuote(f)
		}
		expr := strings.Join(quoted, " OR ")

		w1 := append(append([]string{}, baseWhere...), "messages_fts MATCH ?")
		a1 := append(append([]any{}, baseArgs...), expr, limit)
		r1, err := s.queryLexRows(ctx, `
			SELECT m.chat_id, m.id, m.ts
			FROM messages_fts f JOIN messages m ON m.rowid = f.rowid
			WHERE `+strings.Join(w1, " AND ")+`
			ORDER BY m.ts DESC, m.id DESC LIMIT ?`, a1...)
		if err != nil {
			return nil, err
		}

		w2 := append(append([]string{}, baseWhere...), "media_text_fts MATCH ?")
		a2 := append(append([]any{}, baseArgs...), expr, limit)
		r2, err := s.queryLexRows(ctx, `
			SELECT m.chat_id, m.id, m.ts
			FROM media_text_fts mf
			JOIN message_media_text mt ON mt.rowid = mf.rowid
			JOIN messages m ON m.chat_id = mt.chat_id AND m.id = mt.message_id
			WHERE `+strings.Join(w2, " AND ")+`
			ORDER BY m.ts DESC, m.id DESC LIMIT ?`, a2...)
		if err != nil {
			return nil, err
		}
		return mergeLexRows(r1, r2, limit), nil
	}

	// Non-FTS fallback: instr over messages.text_folded OR message_media_text.text_folded.
	var msgOr, mtOr []string
	var formArgs []any
	for _, f := range forms {
		msgOr = append(msgOr, "instr(m.text_folded, ?) > 0")
		formArgs = append(formArgs, f)
	}
	for _, f := range forms {
		mtOr = append(mtOr, "instr(mt.text_folded, ?) > 0")
		formArgs = append(formArgs, f)
	}
	cond := fmt.Sprintf("((%s) OR EXISTS (SELECT 1 FROM message_media_text mt WHERE mt.chat_id = m.chat_id AND mt.message_id = m.id AND (%s)))",
		strings.Join(msgOr, " OR "), strings.Join(mtOr, " OR "))
	w := append(append([]string{}, baseWhere...), cond)
	a := append(append(append([]any{}, baseArgs...), formArgs...), limit)
	return s.queryLexRows(ctx, `
		SELECT m.chat_id, m.id, m.ts FROM messages m
		WHERE `+strings.Join(w, " AND ")+`
		ORDER BY m.ts DESC, m.id DESC LIMIT ?`, a...)
}

func (s *Store) lookupAllTokenCandidates(ctx context.Context, groups [][]string, q HybridQuery, limit int) ([]lexRow, error) {
	baseWhere, baseArgs := s.hybridFilterSQL(q)
	if s.fts {
		parts := make([]string, len(groups))
		for i, forms := range groups {
			if len(forms) == 1 {
				parts[i] = ftsQuote(forms[0])
			} else {
				qs := make([]string, len(forms))
				for j, f := range forms {
					qs[j] = ftsQuote(f)
				}
				parts[i] = "(" + strings.Join(qs, " OR ") + ")"
			}
		}
		expr := strings.Join(parts, " AND ")
		w1 := append(append([]string{}, baseWhere...), "messages_fts MATCH ?")
		a1 := append(append([]any{}, baseArgs...), expr, limit)
		r1, err := s.queryLexRows(ctx, `
			SELECT m.chat_id, m.id, m.ts
			FROM messages_fts f JOIN messages m ON m.rowid = f.rowid
			WHERE `+strings.Join(w1, " AND ")+`
			ORDER BY m.ts DESC, m.id DESC LIMIT ?`, a1...)
		if err != nil {
			return nil, err
		}
		w2 := append(append([]string{}, baseWhere...), "media_text_fts MATCH ?")
		a2 := append(append([]any{}, baseArgs...), expr, limit)
		r2, err := s.queryLexRows(ctx, `
			SELECT m.chat_id, m.id, m.ts
			FROM media_text_fts mf
			JOIN message_media_text mt ON mt.rowid = mf.rowid
			JOIN messages m ON m.chat_id = mt.chat_id AND m.id = mt.message_id
			WHERE `+strings.Join(w2, " AND ")+`
			ORDER BY m.ts DESC, m.id DESC LIMIT ?`, a2...)
		if err != nil {
			return nil, err
		}
		return mergeLexRows(r1, r2, limit), nil
	}

	w := append([]string{}, baseWhere...)
	a := append([]any{}, baseArgs...)
	for _, forms := range groups {
		var msgOr, mtOr []string
		for _, f := range forms {
			msgOr = append(msgOr, "instr(m.text_folded, ?) > 0")
			a = append(a, f)
		}
		for _, f := range forms {
			mtOr = append(mtOr, "instr(mt.text_folded, ?) > 0")
			a = append(a, f)
		}
		w = append(w, fmt.Sprintf("((%s) OR EXISTS (SELECT 1 FROM message_media_text mt WHERE mt.chat_id = m.chat_id AND mt.message_id = m.id AND (%s)))",
			strings.Join(msgOr, " OR "), strings.Join(mtOr, " OR ")))
	}
	a = append(a, limit)
	return s.queryLexRows(ctx, `
		SELECT m.chat_id, m.id, m.ts FROM messages m
		WHERE `+strings.Join(w, " AND ")+`
		ORDER BY m.ts DESC, m.id DESC LIMIT ?`, a...)
}

func (s *Store) scanShortCandidates(ctx context.Context, tok string, q HybridQuery, limit int) ([]lexRow, error) {
	baseWhere, baseArgs := s.hybridFilterSQL(q)
	w := append(append([]string{}, baseWhere...),
		`(instr(m.text_folded, ?) > 0 OR EXISTS (SELECT 1 FROM message_media_text mt WHERE mt.chat_id = m.chat_id AND mt.message_id = m.id AND instr(mt.text_folded, ?) > 0))`)
	a := append(append([]any{}, baseArgs...), tok, tok, limit)
	return s.queryLexRows(ctx, `
		SELECT m.chat_id, m.id, m.ts FROM messages m
		WHERE `+strings.Join(w, " AND ")+`
		ORDER BY m.ts DESC, m.id DESC LIMIT ?`, a...)
}

func (s *Store) queryLexRows(ctx context.Context, query string, args ...any) ([]lexRow, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []lexRow
	for rows.Next() {
		var r lexRow
		if err = rows.Scan(&r.key.ChatID, &r.key.MessageID, &r.ts); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func mergeLexRows(a, b []lexRow, limit int) []lexRow {
	if len(b) == 0 {
		return a
	}
	seen := make(map[MessageKey]bool, len(a)+len(b))
	out := make([]lexRow, 0, len(a)+len(b))
	for _, r := range a {
		if !seen[r.key] {
			seen[r.key] = true
			out = append(out, r)
		}
	}
	for _, r := range b {
		if !seen[r.key] {
			seen[r.key] = true
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ts != out[j].ts {
			return out[i].ts > out[j].ts
		}
		return out[i].key.MessageID > out[j].key.MessageID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func (s *Store) messagesByKeysPlain(ctx context.Context, keys []MessageKey) (map[MessageKey]Message, error) {
	out := make(map[MessageKey]Message, len(keys))
	byChat := map[string][]string{}
	seen := map[MessageKey]bool{}
	for _, k := range keys {
		if k.ChatID == "" || k.MessageID == "" || seen[k] {
			continue
		}
		seen[k] = true
		byChat[k.ChatID] = append(byChat[k.ChatID], k.MessageID)
	}
	for chatID, ids := range byChat {
		for start := 0; start < len(ids); start += 400 {
			end := min(start+400, len(ids))
			part := ids[start:end]
			args := make([]any, 0, len(part)+1)
			args = append(args, chatID)
			for _, id := range part {
				args = append(args, id)
			}
			rows, err := s.db.QueryContext(ctx, `
				SELECT `+messageColumns+` FROM messages
				WHERE chat_id = ? AND id IN (`+placeholders(len(part))+`)`, args...)
			if err != nil {
				return nil, err
			}
			msgs, err := scanMessages(rows)
			if err != nil {
				return nil, err
			}
			for _, m := range msgs {
				out[MessageKey{ChatID: m.ChatID, MessageID: m.ID}] = m
			}
		}
	}
	return out, nil
}
