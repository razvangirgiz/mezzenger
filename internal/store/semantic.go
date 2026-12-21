package store

import (
	"container/heap"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/razvangirgiz/mezzenger/internal/embed"
)

// ErrEmbeddingsUnavailable is returned when the embedder cannot produce a
// vector. Callers should fall back to lexical search.
var ErrEmbeddingsUnavailable = errors.New("store: embeddings unavailable")

// SemanticQuery is a meaning search over stored message vectors.
// IndexBatch is how many missing messages to embed on this call. Zero means 256.
// MinScore drops weaker hits. Zero keeps every positive score.
type SemanticQuery struct {
	Text                             string
	ChatID                           string
	ChatIDs                          []string
	ExcludeChatIDs, ExcludeSenderIDs map[string]bool
	SenderID                         string
	ContactTag                       string
	Since                            int64
	Until                            int64
	Limit                            int
	MinScore                         float64
	IndexBatch                       int
}

// ScoredMessage is a message and its cosine similarity to the query.
type ScoredMessage struct {
	Message
	Score float64
}

// SemanticResult is one page of a semantic search, plus how the incremental
// index moved on this call.
type SemanticResult struct {
	Matches []ScoredMessage
	Indexed int
	Pending int
	Model   string
}

const (
	defaultIndexBatch = 256
	maxIndexBatch     = 1000
	embedChunk        = 32
	vectorHitSlack    = 8
)

func textHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// SemanticSearch embeds messages that do not yet have a vector for this
// embedder, then returns the closest stored messages. The scan is linear.
// Newest unindexed messages are embedded first, so a poller covers recent
// traffic before the rest of the archive.
func (s *Store) SemanticSearch(ctx context.Context, emb embed.Embedder, q SemanticQuery) (SemanticResult, error) {
	if emb == nil {
		return SemanticResult{}, ErrEmbeddingsUnavailable
	}
	// When neither the messages nor the vectors changed since the archive
	// was last found fully indexed, skip the scan for unindexed messages: it
	// probes every message and is most of the cost of a search.
	before, err := s.indexState(ctx, emb.Name())
	if err != nil {
		return SemanticResult{}, err
	}
	s.vecMu.Lock()
	known := s.indexedAt == before
	s.vecMu.Unlock()
	var indexed int
	caughtUp := known
	if !known {
		if indexed, caughtUp, err = s.indexEmbeddings(ctx, emb, q.IndexBatch); err != nil {
			return SemanticResult{}, err
		}
	}
	// The offline embedder costs microseconds per message: index the whole
	// backlog now instead of a batch per call, so the first searches after
	// an import or a burst of live messages see the whole archive.
	for local, _ := emb.(embed.Local); local != nil && local.IsLocal() && !caughtUp; {
		var n int
		if n, caughtUp, err = s.indexEmbeddings(ctx, emb, maxIndexBatch); err != nil {
			return SemanticResult{}, err
		}
		indexed += n
		if n == 0 {
			break
		}
	}
	if caughtUp && !known {
		// The fingerprint and "nothing pending" are read in one snapshot, so
		// a message that arrives meanwhile is not recorded as indexed.
		if after, none, err := s.indexedSnapshot(ctx, emb.Name()); err == nil && none {
			s.vecMu.Lock()
			s.indexedAt = after
			s.vecMu.Unlock()
		}
	}
	// A batch that did not fill is the end of the unindexed messages. Skip the
	// full-table pending count on the common call, when the archive is already indexed.
	pending := 0
	if !caughtUp {
		pending, err = s.pendingEmbeddings(ctx, emb.Name())
		if err != nil {
			return SemanticResult{}, err
		}
	}
	out := SemanticResult{Indexed: indexed, Pending: pending, Model: emb.Name()}

	query, err := s.EmbedQueryCached(ctx, emb, q.Text)
	if err != nil {
		return out, err
	}

	vecs, err := s.vectorIndex(ctx, emb.Name())
	if err != nil {
		return out, err
	}
	limit := clampLimit(q.Limit)
	// Phase one scores the cached vectors; phase two reads only the best
	// candidates and checks each against the archive as it is now, so a
	// message that moved, changed or disappeared since the cache was built
	// is skipped rather than shown.
	// With a chat, sender or time filter, the matching messages are read
	// from the archive as it is now, so a merge by another process (which
	// moves messages without changing the vectors) cannot hide them.
	var allowed map[int64]vectorLocation
	if len(q.ExcludeChatIDs) > 0 || len(q.ExcludeSenderIDs) > 0 || q.ChatID != "" || len(q.ChatIDs) > 0 || q.SenderID != "" || q.ContactTag != "" || q.Since > 0 || q.Until > 0 {
		if allowed, err = s.filteredVectors(ctx, q); err != nil {
			return out, err
		}
	}
	cands, more := rankVectorHits(vecs, allowed, query, q.MinScore, limit+vectorHitSlack, nil)
	hits, err := s.readVectorHits(ctx, q, emb.Name(), cands, nil, limit)
	if err != nil {
		return out, err
	}
	if more && len(hits) < limit {
		// Stale candidates exhausted the first batch. Rank the remainder
		// once, rather than repeatedly scanning the vectors to backfill it.
		below := cands[len(cands)-1]
		cands, _ = rankVectorHits(vecs, allowed, query, q.MinScore, 0, &below)
		hits, err = s.readVectorHits(ctx, q, emb.Name(), cands, hits, limit)
		if err != nil {
			return out, err
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		return scoredLess(hits[j], hits[i])
	})
	out.Matches = hits
	return out, nil
}

const maxQueryVecCache = 32

// EmbedQueryCached embeds query via emb and keeps the last 32 normalized query
// vectors in memory, so repeated searches and person-boost re-runs skip the model.
func (s *Store) EmbedQueryCached(ctx context.Context, emb embed.Embedder, text string) ([]float32, error) {
	if emb == nil {
		return nil, ErrEmbeddingsUnavailable
	}
	model := emb.Name()
	s.qvecMu.Lock()
	if s.qvecModel == model && s.qvecMap != nil {
		if vec, ok := s.qvecMap[text]; ok {
			s.qvecMu.Unlock()
			return vec, nil
		}
	}
	s.qvecMu.Unlock()

	vectors, err := emb.Embed(ctx, []string{text})
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrEmbeddingsUnavailable, err.Error())
	}
	if len(vectors) != 1 {
		return nil, fmt.Errorf("%w: embedder returned %d vectors", ErrEmbeddingsUnavailable, len(vectors))
	}
	vec := embed.Normalize(vectors[0])
	if embed.Dot(vec, vec) == 0 {
		return nil, fmt.Errorf("%w: query has no embeddable text", ErrEmbeddingsUnavailable)
	}

	s.qvecMu.Lock()
	if s.qvecModel != model || s.qvecMap == nil {
		s.qvecModel = model
		s.qvecMap = make(map[string][]float32, maxQueryVecCache)
		s.qvecOrder = nil
	}
	if _, exists := s.qvecMap[text]; !exists {
		if len(s.qvecOrder) >= maxQueryVecCache {
			evict := s.qvecOrder[0]
			s.qvecOrder = s.qvecOrder[1:]
			delete(s.qvecMap, evict)
		}
		s.qvecOrder = append(s.qvecOrder, text)
	}
	s.qvecMap[text] = vec
	s.qvecMu.Unlock()
	return vec, nil
}

// IndexEmbeddingsBatch embeds up to batch pending messages (including those
// with OCR, document, or transcript text) and updates the caught-up snapshot.
func (s *Store) IndexEmbeddingsBatch(ctx context.Context, emb embed.Embedder, batch int) (indexed int, caughtUp bool, err error) {
	if emb == nil {
		return 0, true, nil
	}
	before, err := s.indexState(ctx, emb.Name())
	if err != nil {
		return 0, false, err
	}
	s.vecMu.Lock()
	known := s.indexedAt == before
	s.vecMu.Unlock()
	if known {
		return 0, true, nil
	}
	indexed, caughtUp, err = s.indexEmbeddings(ctx, emb, batch)
	if err != nil {
		return indexed, false, err
	}
	if caughtUp {
		if after, none, err := s.indexedSnapshot(ctx, emb.Name()); err == nil && none {
			s.vecMu.Lock()
			s.indexedAt = after
			s.vecMu.Unlock()
		}
	}
	return indexed, caughtUp, nil
}

// EmbeddingCounts reports how many vectors exist for model and how many
// embeddable messages still lack one.
func (s *Store) EmbeddingCounts(ctx context.Context, model string) (indexed, pending int, err error) {
	before, err := s.indexState(ctx, model)
	if err != nil {
		return 0, 0, err
	}
	indexed = int(before.vectors)
	s.vecMu.Lock()
	caughtUp, counted, pending := s.indexedAt == before, s.pendingAt == before, s.pending
	s.vecMu.Unlock()
	switch {
	case caughtUp:
		return indexed, 0, nil
	case counted:
		return indexed, pending, nil
	}
	// Counting probes every message, so do it once per archive state.
	if pending, err = s.pendingEmbeddings(ctx, model); err != nil {
		return indexed, 0, err
	}
	if after, err := s.indexState(ctx, model); err == nil && after == before {
		s.vecMu.Lock()
		s.pendingAt, s.pending = before, pending
		s.vecMu.Unlock()
	}
	return indexed, pending, nil
}

func (s *Store) readVectorHits(ctx context.Context, q SemanticQuery, model string, cands []vecHit, hits []ScoredMessage, limit int) ([]ScoredMessage, error) {
	for start := 0; start < len(cands) && len(hits) < limit; {
		end := min(len(cands), start+limit-len(hits)+vectorHitSlack)
		msgs, err := s.messagesByKey(ctx, model, cands[start:end])
		if err != nil {
			return nil, err
		}
		keys := make([]MessageKey, 0, len(msgs))
		for k := range msgs {
			keys = append(keys, k)
		}
		mediaTexts, err := s.MediaTextForMessages(ctx, keys)
		if err != nil {
			return nil, err
		}
		for _, c := range cands[start:end] {
			m, ok := msgs[c.key]
			if !ok || m.Kind == "unsent" || textHash(EmbeddableText(m.Text, mediaTexts[c.key])) != c.entry.textHash {
				// Moved by a merge, deleted or edited since its vector was
				// cached (possibly by another process): drop the cache; the
				// next search re-reads it.
				s.dropVectorCache()
				continue
			}
			if q.ExcludeChatIDs[m.ChatID] || (!m.FromMe && q.ExcludeSenderIDs[m.SenderID]) {
				continue
			}
			if q.SenderID != "" {
				if q.SenderID == "me" {
					if !m.FromMe {
						continue
					}
				} else if m.SenderID != q.SenderID && s.CanonicalContactID(m.SenderID) != s.CanonicalContactID(q.SenderID) {
					continue
				}
			}
			if q.Since > 0 && m.TS < q.Since || q.Until > 0 && m.TS >= q.Until {
				continue
			}
			if len(hits) < limit {
				hits = append(hits, ScoredMessage{Message: m, Score: c.score})
			}
		}
		start = end
	}
	return hits, nil
}

type vectorLocation struct {
	key MessageKey
	ts  int64
}

type vecEntry struct {
	vectorLocation
	rowID    int64
	textHash string
	vec      []float32
}

type vecHit struct {
	vectorLocation
	entry *vecEntry
	score float64
}

// vecHitLess orders like scoredLess: score, then newer, then ids.
func vecHitLess(a, b vecHit) bool {
	if a.score != b.score {
		return a.score < b.score
	}
	if a.ts != b.ts {
		return a.ts < b.ts
	}
	if a.key.ChatID != b.key.ChatID {
		return a.key.ChatID > b.key.ChatID
	}
	return a.key.MessageID > b.key.MessageID
}

const (
	// Below this many vector values one goroutine is as fast as several.
	parallelRankValues = 1 << 20
	maxRankWorkers     = 4
)

// rankVectorHits keeps only the best n hits unless n is zero, best first. It
// also reports whether more than n qualified. A large archive is split between
// a few goroutines: vecHitLess is a total order, so the split cannot change
// the result.
func rankVectorHits(vecs *vectorSet, allowed map[int64]vectorLocation, query []float32, floor float64, n int, below *vecHit) ([]vecHit, bool) {
	workers := 1
	if len(vecs.entries)*len(query) >= parallelRankValues {
		workers = min(runtime.GOMAXPROCS(0), maxRankWorkers)
	}
	return rankVectorHitsWith(workers, vecs, allowed, query, floor, n, below)
}

func rankVectorHitsWith(workers int, vecs *vectorSet, allowed map[int64]vectorLocation, query []float32, floor float64, n int, below *vecHit) ([]vecHit, bool) {
	total := len(vecs.entries)
	parts := make([][]vecHit, workers)
	mores := make([]bool, workers)
	var wg sync.WaitGroup
	for w := 1; w < workers; w++ {
		wg.Go(func() {
			parts[w], mores[w] = rankVectorPart(vecs.entries[total*w/workers:total*(w+1)/workers], allowed, query, floor, n, below)
		})
	}
	parts[0], mores[0] = rankVectorPart(vecs.entries[:total/workers], allowed, query, floor, n, below)
	wg.Wait()
	hits := slices.Concat(parts...)
	more := slices.Contains(mores, true)
	sort.Slice(hits, func(i, j int) bool { return vecHitLess(hits[j], hits[i]) })
	if n > 0 && len(hits) > n {
		hits, more = hits[:n], true
	}
	return hits, more
}

// rankVectorPart returns the best n hits of entries in no particular order.
// The heap keeps the weakest retained hit at the root for each admission check.
func rankVectorPart(entries []vecEntry, allowed map[int64]vectorLocation, query []float32, floor float64, n int, below *vecHit) ([]vecHit, bool) {
	var hits vecHitHeap
	if n > 0 {
		hits = make(vecHitHeap, 0, min(n, len(entries)))
	}
	more := false
	for i := range entries {
		e := &entries[i]
		loc := e.vectorLocation
		if allowed != nil {
			var ok bool
			loc, ok = allowed[e.rowID]
			if !ok {
				continue
			}
		}
		score := embed.Dot(query, e.vec)
		if !(score > 0) || floor > 0 && score < floor {
			continue
		}
		hit := vecHit{entry: e, vectorLocation: loc, score: score}
		if below != nil && !vecHitLess(hit, *below) {
			continue
		}
		if n == 0 || len(hits) < n {
			hits = append(hits, hit)
			if len(hits) == n {
				heap.Init(&hits)
			}
		} else {
			more = true
			if vecHitLess(hits[0], hit) {
				hits[0] = hit
				heap.Fix(&hits, 0)
			}
		}
	}
	return hits, more
}

type vecHitHeap []vecHit

func (h vecHitHeap) Len() int           { return len(h) }
func (h vecHitHeap) Less(i, j int) bool { return vecHitLess(h[i], h[j]) }
func (h vecHitHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *vecHitHeap) Push(x any)        { *h = append(*h, x.(vecHit)) }
func (h *vecHitHeap) Pop() any {
	last := len(*h) - 1
	x := (*h)[last]
	(*h)[last] = vecHit{}
	*h = (*h)[:last]
	return x
}

// vectorSet is the decoded, normalized vectors of one model, with the
// location and time of each message. When the stored vectors change, in this
// process or another one writing the same archive, it is extended with the new
// ones or rebuilt.
type vectorSet struct {
	model   string
	mark    vectorMark
	entries []vecEntry
}

// vectorMark fingerprints the stored vectors of one model. SQLite can give the
// rowid of a deleted newest vector to the next one, so the count and the
// newest rowid are not enough: tail also says which text that row holds.
type vectorMark struct {
	count  int64
	maxRow int64
	tail   string
}

const sqlVectorTail = `COALESCE((SELECT t.text_hash || ' ' || t.chat_id || ' ' || t.message_id
	FROM message_embeddings t WHERE t.rowid = %s AND t.model = ?1), '')`

var (
	sqlVectorMark = `SELECT n, top, ` + fmt.Sprintf(sqlVectorTail, "top") + `
		FROM (SELECT COUNT(*) AS n, COALESCE(MAX(rowid), 0) AS top FROM message_embeddings WHERE model = ?1)`
	sqlVectorsSince = `SELECT COUNT(*), ` + fmt.Sprintf(sqlVectorTail, "?2") + `
		FROM message_embeddings WHERE model = ?1 AND rowid > ?2 AND rowid <= ?3`
)

func (s *Store) vectorIndex(ctx context.Context, model string) (*vectorSet, error) {
	s.vecMu.Lock()
	defer s.vecMu.Unlock()
	var mark vectorMark
	if err := s.db.QueryRowContext(ctx, sqlVectorMark, model).Scan(&mark.count, &mark.maxRow, &mark.tail); err != nil {
		return nil, err
	}
	var after int64
	var entries []vecEntry
	if old := s.vecs; old != nil && old.model == model {
		if old.mark == mark {
			return old, nil
		}
		grew, err := s.onlyAddedVectors(ctx, old, mark)
		if err != nil {
			return nil, err
		}
		if grew {
			// Searches still using old see only its own length, and only the
			// newest set is ever extended, so sharing the array is safe.
			after, entries = old.mark.maxRow, old.entries
		}
	}
	if entries == nil {
		entries = make([]vecEntry, 0, mark.count)
	}
	// Rows above maxRow arrived after the mark. The next call adds them.
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.rowid, m.chat_id, m.id, m.ts, e.text_hash, e.vector
		FROM message_embeddings e
		JOIN messages m ON m.chat_id = e.chat_id AND m.id = e.message_id
		WHERE e.model = ? AND e.rowid > ? AND e.rowid <= ?`, model, after, mark.maxRow)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var e vecEntry
		var blob []byte
		if err := rows.Scan(&e.rowID, &e.key.ChatID, &e.key.MessageID, &e.ts, &e.textHash, &blob); err != nil {
			return nil, err
		}
		e.vec = embed.Normalize(embed.Decode(blob))
		if len(e.vec) == 0 || embed.Dot(e.vec, e.vec) == 0 {
			continue
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.vecs = &vectorSet{model: model, mark: mark, entries: entries}
	return s.vecs, nil
}

// onlyAddedVectors reports whether the stored vectors are the ones in old plus
// newer rows, with nothing deleted or replaced.
func (s *Store) onlyAddedVectors(ctx context.Context, old *vectorSet, now vectorMark) (bool, error) {
	if now.count <= old.mark.count || now.maxRow <= old.mark.maxRow {
		return false, nil
	}
	var added int64
	var tail string
	err := s.db.QueryRowContext(ctx, sqlVectorsSince, old.model, old.mark.maxRow, now.maxRow).Scan(&added, &tail)
	return err == nil && tail == old.mark.tail && added == now.count-old.mark.count, err
}

func (s *Store) dropVectorCache() {
	s.vecMu.Lock()
	s.vecs = nil
	s.indexedAt, s.pendingAt = indexState{}, indexState{}
	s.vecMu.Unlock()
}

// indexState fingerprints the messages, extracted media texts, and vectors of
// one model. A new, deleted, OCR'd, or re-embedded message changes it.
type indexState struct {
	model                      string
	messages, maxMessage       int64
	vectors, maxVectorRowID    int64
	mediaTexts, maxMediaTextMS int64
}

const sqlMessageHasEmbeddableText = `(m.kind != 'unsent' AND (m.text != '' OR EXISTS (SELECT 1 FROM message_media_text mt WHERE mt.chat_id = m.chat_id AND mt.message_id = m.id AND mt.text != '')))`

// indexedSnapshot reads the fingerprint and whether any message still lacks
// a vector, in one read transaction.
func (s *Store) indexedSnapshot(ctx context.Context, model string) (indexState, bool, error) {
	db := s.db.r
	if db == nil {
		db = s.db.w
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return indexState{}, false, err
	}
	defer tx.Rollback()
	st, err := readIndexState(ctx, tx, model)
	if err != nil {
		return st, false, err
	}
	var pending bool
	err = tx.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM messages m WHERE `+sqlMessageHasEmbeddableText+`
			AND NOT EXISTS (SELECT 1 FROM message_embeddings e
				WHERE e.chat_id = m.chat_id AND e.message_id = m.id AND e.model = ?))`, model).Scan(&pending)
	return st, !pending, err
}

func (s *Store) indexState(ctx context.Context, model string) (indexState, error) {
	return readIndexState(ctx, s.db, model)
}

func readIndexState(ctx context.Context, db interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, model string) (indexState, error) {
	st := indexState{model: model}
	err := db.QueryRowContext(ctx, `
		SELECT (SELECT COUNT(*) FROM messages), (SELECT COALESCE(MAX(rowid), 0) FROM messages),
			(SELECT COUNT(*) FROM message_embeddings WHERE model = ?1),
			(SELECT COALESCE(MAX(rowid), 0) FROM message_embeddings WHERE model = ?1),
			(SELECT COUNT(*) FROM message_media_text WHERE text != ''),
			(SELECT COALESCE(MAX(updated_ms), 0) FROM message_media_text)`, model).
		Scan(&st.messages, &st.maxMessage, &st.vectors, &st.maxVectorRowID, &st.mediaTexts, &st.maxMediaTextMS)
	return st, err
}

// The message's rowid identifies the cached vector even when a chat merge
// moves the message to a different chat. Hydration checks it is still indexed.
func (s *Store) filteredVectors(ctx context.Context, q SemanticQuery) (map[int64]vectorLocation, error) {
	var where []string
	var args []any
	where, args = excludeSearchRows(where, args, q.ExcludeChatIDs, q.ExcludeSenderIDs)
	chatIDs := q.ChatIDs
	if len(chatIDs) == 0 && q.ChatID != "" {
		chatIDs = []string{q.ChatID}
	}
	if len(chatIDs) == 1 {
		where = append(where, "m.chat_id = ?")
		args = append(args, chatIDs[0])
	} else if len(chatIDs) > 1 {
		where = append(where, "m.chat_id IN ("+placeholders(len(chatIDs))+")")
		for _, id := range chatIDs {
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
	rows, err := s.db.QueryContext(ctx, `SELECT m.rowid, m.chat_id, m.id, m.ts FROM messages m WHERE `+strings.Join(where, " AND "), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]vectorLocation{}
	var rowID int64
	var loc vectorLocation
	for rows.Next() {
		if err := rows.Scan(&rowID, &loc.key.ChatID, &loc.key.MessageID, &loc.ts); err != nil {
			return nil, err
		}
		out[rowID] = loc
	}
	return out, rows.Err()
}

// contactIDsFor is id, its canonical id and every alias merged into it.
func (s *Store) contactIDsFor(id string) []string {
	canonical := s.CanonicalContactID(id)
	seen := map[string]bool{id: true, canonical: true}
	out := []string{id}
	if canonical != id {
		out = append(out, canonical)
	}
	s.aliasMu.RLock()
	for alias, target := range s.aliases {
		if (target == canonical || target == id) && !seen[alias] {
			seen[alias] = true
			out = append(out, alias)
		}
	}
	s.aliasMu.RUnlock()
	return out
}

// messagesByKey reads the messages of the candidates in one query.
func (s *Store) messagesByKey(ctx context.Context, model string, cands []vecHit) (map[MessageKey]Message, error) {
	out := make(map[MessageKey]Message, len(cands))
	if len(cands) == 0 {
		return out, nil
	}
	conds := make([]string, len(cands))
	args := make([]any, 0, 2*len(cands)+1)
	for i, c := range cands {
		conds[i] = "(chat_id = ? AND id = ?)"
		args = append(args, c.key.ChatID, c.key.MessageID)
	}
	args = append(args, model)
	rows, err := s.db.QueryContext(ctx, `SELECT `+messageColumns+` FROM messages m
		WHERE (`+strings.Join(conds, " OR ")+`) AND EXISTS (
			SELECT 1 FROM message_embeddings e
			WHERE e.chat_id = m.chat_id AND e.message_id = m.id AND e.model = ?
		)`, args...)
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
	return out, nil
}

// scoredLess reports whether a should sort after b. Higher score wins, then
// newer timestamp, then chat id, then message id.
func scoredLess(a, b ScoredMessage) bool {
	if a.Score != b.Score {
		return a.Score < b.Score
	}
	if a.TS != b.TS {
		return a.TS < b.TS
	}
	if a.ChatID != b.ChatID {
		return a.ChatID > b.ChatID
	}
	return a.ID > b.ID
}

func (s *Store) indexEmbeddings(ctx context.Context, emb embed.Embedder, batch int) (indexed int, caughtUp bool, err error) {
	switch {
	case batch <= 0:
		batch = defaultIndexBatch
	case batch > maxIndexBatch:
		batch = maxIndexBatch
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.chat_id, m.id, m.text
		FROM messages m
		WHERE `+sqlMessageHasEmbeddableText+`
		AND NOT EXISTS (
			SELECT 1 FROM message_embeddings e
			WHERE e.chat_id = m.chat_id AND e.message_id = m.id AND e.model = ?
		)
		ORDER BY m.ts DESC, m.chat_id ASC, m.id ASC
		LIMIT ?`, emb.Name(), batch)
	if err != nil {
		return 0, false, err
	}
	type pending struct {
		chatID  string
		id      string
		msgText string
		text    string
	}
	var todo []pending
	var keys []MessageKey
	for rows.Next() {
		var row pending
		if err = rows.Scan(&row.chatID, &row.id, &row.msgText); err != nil {
			rows.Close()
			return 0, false, err
		}
		todo = append(todo, row)
		keys = append(keys, MessageKey{ChatID: row.chatID, MessageID: row.id})
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return 0, false, err
	}
	rows.Close()
	if len(todo) == 0 {
		return 0, true, nil
	}
	mtMap, err := s.MediaTextForMessages(ctx, keys)
	if err != nil {
		return 0, false, err
	}
	for i := range todo {
		k := MessageKey{ChatID: todo[i].chatID, MessageID: todo[i].id}
		todo[i].text = EmbeddableText(todo[i].msgText, mtMap[k])
	}

	for start := 0; start < len(todo); start += embedChunk {
		end := start + embedChunk
		if end > len(todo) {
			end = len(todo)
		}
		chunk := todo[start:end]
		texts := make([]string, len(chunk))
		for i, row := range chunk {
			texts[i] = row.text
		}
		vectors, err := emb.Embed(ctx, texts)
		if err != nil {
			return indexed, false, fmt.Errorf("%w: %s", ErrEmbeddingsUnavailable, err.Error())
		}
		if len(vectors) != len(chunk) {
			return indexed, false, fmt.Errorf("%w: embedder returned %d vectors for %d texts", ErrEmbeddingsUnavailable, len(vectors), len(chunk))
		}
		vrows := make([]vectorRow, len(chunk))
		for i, row := range chunk {
			vrows[i] = vectorRow{chatID: row.chatID, id: row.id, msgText: row.msgText, text: row.text, vector: vectors[i],
				media: mtMap[MessageKey{ChatID: row.chatID, MessageID: row.id}]}
		}
		if err = s.storeVectors(ctx, emb.Name(), vrows); err != nil {
			return indexed, false, err
		}
		indexed += len(chunk)
	}
	return indexed, len(todo) < batch, nil
}

type vectorRow struct {
	media   MediaText
	chatID  string
	id      string
	msgText string
	text    string
	vector  []float32
}

func (s *Store) storeVectors(ctx context.Context, model string, rows []vectorRow) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Embedding happens outside this transaction. Compare all inputs to avoid
	// reinstalling stale vectors after an edit, media rescan or unsend.
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO message_embeddings (chat_id, message_id, model, dims, vector, text_hash)
		SELECT ?, ?, ?, ?, ?, ?
		WHERE EXISTS (
			SELECT 1 FROM messages m
			WHERE m.chat_id = ? AND m.id = ? AND m.kind != 'unsent' AND m.text = ?
			  AND COALESCE((SELECT text FROM message_media_text WHERE chat_id=m.chat_id AND message_id=m.id AND kind='ocr'), '') = ?
			  AND COALESCE((SELECT text FROM message_media_text WHERE chat_id=m.chat_id AND message_id=m.id AND kind='doc'), '') = ?
			  AND COALESCE((SELECT text FROM message_media_text WHERE chat_id=m.chat_id AND message_id=m.id AND kind='transcript'), '') = ?
		)
		ON CONFLICT(chat_id, message_id) DO UPDATE SET
			model = excluded.model,
			dims = excluded.dims,
			vector = excluded.vector,
			text_hash = excluded.text_hash`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, row := range rows {
		vec := embed.Normalize(row.vector)
		if _, err = stmt.ExecContext(ctx, row.chatID, row.id, model, len(vec), embed.Encode(vec), textHash(row.text),
			row.chatID, row.id, row.msgText, row.media.OCR, row.media.Doc, row.media.Transcript); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	// The decoded vectors stay: vectorIndex adds the new rows to them.
	s.vecMu.Lock()
	s.indexedAt, s.pendingAt = indexState{}, indexState{}
	s.vecMu.Unlock()
	return nil
}

func (s *Store) pendingEmbeddings(ctx context.Context, model string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM messages m
		WHERE `+sqlMessageHasEmbeddableText+`
		AND NOT EXISTS (
			SELECT 1 FROM message_embeddings e
			WHERE e.chat_id = m.chat_id AND e.message_id = m.id AND e.model = ?
		)`, model).Scan(&n)
	return n, err
}
