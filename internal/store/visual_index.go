package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Visual search thresholds calibrated empirically on real Messenger and WhatsApp archives.
const (
	VisualExactMaxHamming      = 6
	VisualExactMinFullCos      = 0.60
	VisualExactFullCos         = 0.95
	VisualExactWideHamming     = 8
	VisualExactWideMinFullCos  = 0.65
	VisualAutoMinSimilarity    = 0.78
	VisualSimilarMinSimilarity = 0.72
	VisualFullWeight           = 0.40
	VisualAnimalWeight         = 0.60
	VisualMissingAnimalPenalty = 0.95
)

// VisualFeature holds one attachment's extracted visual fingerprint and embeddings.
// Dims == 0 marks an attachment that could not be decoded so backlog scans do not retry forever.
type VisualFeature struct {
	ChatID     string
	MessageID  string
	Ordinal    int
	Model      string
	DHash      string
	Dims       int
	FullVec    []byte // signed int8 bytes (len == Dims)
	AnimalVec  []byte // optional signed int8 bytes (len == Dims)
	SourceHash string
	UpdatedMS  int64
}

// PendingVisualItem is an image attachment that has not yet been visually indexed
// for the active model (or whose attachment metadata changed).
type PendingVisualItem struct {
	ChatID     string
	MessageID  string
	Ordinal    int
	TS         int64
	Attachment Attachment
	SourceHash string
}

// VisualIndexStats summarizes visual index coverage for archive_overview / get_status.
type VisualIndexStats struct {
	Model       string
	Indexed     int
	Skipped     int
	Pending     int
	TotalImages int
}

// VisualQuery holds extracted query features and search filters for SearchVisual.
type VisualQuery struct {
	Model      string
	Mode       string // "auto" | "exact" | "similar"
	DHash      string
	DHashRot   []string
	FullVec    []byte
	AnimalVec  []byte
	ChatIDs    []string
	SenderID   string
	ContactTag string
	Since      int64
	Until      int64
	Limit      int
	// Apply visibility and source exclusion before the result limit.
	Exclude MessageKey
	Accept  func(Message) bool
	// Skip attachment files, including dimension probes for older images.
	WithoutFiles bool
}

// VisualHit is one ranked image match returned by SearchVisual.
type VisualHit struct {
	Message      Message
	Attachment   Attachment
	Ordinal      int
	MatchKind    string // "exact" | "similar"
	Score        float64
	FullSim      float64
	AnimalSim    float64
	HasAnimalSim bool
	Hamming      int
	rankScore    float64
}

type visualCacheEntry struct {
	chatID     string
	messageID  string
	ordinal    int
	ts         int64
	dhash      uint64
	hasDHash   bool
	fullVec    []int8
	fullNorm   float64
	animalVec  []int8
	animalNorm float64
}

type visualCacheSet struct {
	dataVersion int64
	model       string
	entries     []visualCacheEntry
}

const visualIndexSchema = `
CREATE TABLE IF NOT EXISTS media_visual_index (
	chat_id     TEXT NOT NULL,
	message_id  TEXT NOT NULL,
	ordinal     INTEGER NOT NULL DEFAULT 0,
	model       TEXT NOT NULL,
	dhash       TEXT NOT NULL DEFAULT '',
	dims        INTEGER NOT NULL DEFAULT 0,
	full_vec    BLOB NOT NULL,
	animal_vec  BLOB,
	source_hash TEXT NOT NULL DEFAULT '',
	updated_ms  INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (chat_id, message_id, ordinal)
);
CREATE INDEX IF NOT EXISTS media_visual_index_model ON media_visual_index(model, updated_ms);
`

// initVisualIndexSchema adds the additive media_visual_index table without
// bumping PRAGMA user_version so older binaries ignore it cleanly.
func initVisualIndexSchema(db *sql.DB) error {
	if _, err := db.Exec(visualIndexSchema); err != nil {
		return fmt.Errorf("init visual index schema: %w", err)
	}
	return nil
}

// SingleAttachmentSourceHash fingerprints one attachment so re-indexing triggers
// only if its path, size, or MIME changes.
func SingleAttachmentSourceHash(a Attachment) string {
	h := sha256.New()
	fmt.Fprintf(h, "%d|%s|%d|%s", a.Ordinal, a.Path, a.Size, a.Mime)
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func (s *Store) dropVisualCache() {
	s.visualMu.Lock()
	s.visualCache = nil
	s.visualGen++
	s.visualMu.Unlock()
}

// SetVisualIndex upserts one attachment's visual feature row.
func (s *Store) SetVisualIndex(ctx context.Context, f VisualFeature) error {
	return s.SetVisualIndexBatch(ctx, []VisualFeature{f})
}

// SetVisualIndexBatch upserts a batch of visual feature rows in one transaction.
func (s *Store) SetVisualIndexBatch(ctx context.Context, feats []VisualFeature) error {
	if len(feats) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	now := time.Now().UnixMilli()
	checkStmt, err := tx.PrepareContext(ctx, `
		SELECT m.kind, a.path, a.size, a.mime FROM messages m
		JOIN attachments a ON a.chat_id = m.chat_id AND a.message_id = m.id
		WHERE m.chat_id = ? AND m.id = ? AND a.ordinal = ? AND a.path != ''`)
	if err != nil {
		return err
	}
	defer checkStmt.Close()

	upsertStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO media_visual_index (chat_id, message_id, ordinal, model, dhash, dims, full_vec, animal_vec, source_hash, updated_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(chat_id, message_id, ordinal) DO UPDATE SET
			model = excluded.model,
			dhash = excluded.dhash,
			dims = excluded.dims,
			full_vec = excluded.full_vec,
			animal_vec = excluded.animal_vec,
			source_hash = excluded.source_hash,
			updated_ms = excluded.updated_ms`)
	if err != nil {
		return err
	}
	defer upsertStmt.Close()

	wrote := false
	for _, f := range feats {
		if f.ChatID == "" || f.MessageID == "" || f.Model == "" {
			continue
		}
		var kind string
		a := Attachment{Ordinal: f.Ordinal}
		err = checkStmt.QueryRowContext(ctx, f.ChatID, f.MessageID, f.Ordinal).Scan(&kind, &a.Path, &a.Size, &a.Mime)
		if errors.Is(err, sql.ErrNoRows) || kind == "unsent" {
			continue
		}
		if err != nil {
			return err
		}
		// Do not let a delayed worker overwrite the replacement file's vector.
		if f.SourceHash != "" && f.SourceHash != SingleAttachmentSourceHash(a) {
			continue
		}
		fullVec := f.FullVec
		if fullVec == nil {
			fullVec = []byte{}
		}
		var animal any
		if len(f.AnimalVec) > 0 {
			animal = f.AnimalVec
		}
		updated := f.UpdatedMS
		if updated <= 0 {
			updated = now
		}
		if _, err = upsertStmt.ExecContext(ctx, f.ChatID, f.MessageID, f.Ordinal, f.Model, f.DHash, f.Dims, fullVec, animal, f.SourceHash, updated); err != nil {
			return err
		}
		wrote = true
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if wrote {
		s.dropVisualCache()
	}
	return nil
}

// PendingMediaForVisualIndex returns newest image attachments without a visual
// index row for model (or whose attachment source_hash changed).
func (s *Store) PendingMediaForVisualIndex(ctx context.Context, model string, limit int, beforeTS int64) ([]PendingVisualItem, error) {
	if limit <= 0 {
		limit = 32
	}
	args := []any{model}
	whereTS := ""
	if beforeTS > 0 {
		whereTS = " AND m.ts < ?"
		args = append(args, beforeTS)
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, `
		SELECT a.chat_id, a.message_id, a.ordinal, m.ts, a.path, a.mime, a.filename, a.size, a.kind, a.width, a.height
		FROM attachments a
		JOIN messages m ON m.chat_id = a.chat_id AND m.id = a.message_id
		LEFT JOIN media_visual_index v
		       ON v.chat_id = a.chat_id AND v.message_id = a.message_id AND v.ordinal = a.ordinal AND v.model = ?
		WHERE m.kind != 'unsent'`+whereTS+`
		  AND a.path != '' AND `+sqlIsImageAttachment+`
		  AND v.chat_id IS NULL
		ORDER BY m.ts DESC, a.chat_id ASC, a.message_id ASC, a.ordinal ASC
		LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []PendingVisualItem
	for rows.Next() {
		var it PendingVisualItem
		var att Attachment
		if err = rows.Scan(
			&it.ChatID, &it.MessageID, &it.Ordinal, &it.TS,
			&att.Path, &att.Mime, &att.Filename, &att.Size, &att.Kind, &att.Width, &att.Height,
		); err != nil {
			return nil, err
		}
		att.ChatID = it.ChatID
		att.MessageID = it.MessageID
		att.Ordinal = it.Ordinal
		it.Attachment = att
		it.SourceHash = SingleAttachmentSourceHash(att)
		items = append(items, it)
	}
	return items, rows.Err()
}

// IndexedImage returns a stored query vector without opening an attachment.
// The default is the first photo in album order, even if indexing is pending.
// Do not use a stale vector after an attachment was replaced or unsent.
func (s *Store) IndexedImage(ctx context.Context, key MessageKey, ordinal *int) (VisualFeature, error) {
	var f VisualFeature
	var a Attachment
	err := s.db.QueryRowContext(ctx, `
		SELECT a.ordinal, a.path, a.size, a.mime,
		       COALESCE(v.model,''), COALESCE(v.dhash,''), COALESCE(v.dims,0),
		       v.full_vec, v.animal_vec, COALESCE(v.source_hash,'')
		FROM attachments a
		JOIN messages m ON m.chat_id = a.chat_id AND m.id = a.message_id
		LEFT JOIN media_visual_index v
		       ON v.chat_id = a.chat_id AND v.message_id = a.message_id AND v.ordinal = a.ordinal
		WHERE a.chat_id = ? AND a.message_id = ? AND m.kind != 'unsent' AND a.path != ''
		  AND `+sqlIsImageAttachment+` AND (? IS NULL OR a.ordinal = ?)
		ORDER BY a.ordinal LIMIT 1`, key.ChatID, key.MessageID, ordinal, ordinal).
		Scan(&a.Ordinal, &a.Path, &a.Size, &a.Mime, &f.Model, &f.DHash, &f.Dims, &f.FullVec, &f.AnimalVec, &f.SourceHash)
	if err != nil {
		return VisualFeature{}, err
	}
	if f.Dims <= 0 || len(f.FullVec) != f.Dims || f.Model == "" || (f.SourceHash != "" && f.SourceHash != SingleAttachmentSourceHash(a)) {
		return VisualFeature{}, ErrNotFound
	}
	f.ChatID, f.MessageID, f.Ordinal = key.ChatID, key.MessageID, a.Ordinal
	return f, nil
}

// VisualIndexCounts reports total local image attachments, indexed rows, skipped
// (undecodable) rows, and remaining pending attachments for model. If model is
// empty, counts rows for the most recently updated model in the table.
func (s *Store) VisualIndexCounts(ctx context.Context, model string) (VisualIndexStats, error) {
	st := VisualIndexStats{Model: model}
	if st.Model == "" {
		_ = s.db.QueryRowContext(ctx, `SELECT model FROM media_visual_index WHERE dims > 0 ORDER BY updated_ms DESC LIMIT 1`).Scan(&st.Model)
	}
	err := s.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM attachments a JOIN messages m ON m.chat_id = a.chat_id AND m.id = a.message_id
		  WHERE m.kind != 'unsent' AND a.path != '' AND `+sqlIsImageAttachment+`),
		(SELECT COUNT(*) FROM media_visual_index v JOIN messages m ON m.chat_id = v.chat_id AND m.id = v.message_id
		  WHERE m.kind != 'unsent' AND v.dims > 0 AND (? = '' OR v.model = ?)),
		(SELECT COUNT(*) FROM media_visual_index v JOIN messages m ON m.chat_id = v.chat_id AND m.id = v.message_id
		  WHERE m.kind != 'unsent' AND v.dims = 0 AND (? = '' OR v.model = ?)),
		(SELECT COUNT(*) FROM attachments a
		  JOIN messages m ON m.chat_id = a.chat_id AND m.id = a.message_id
		  LEFT JOIN media_visual_index v ON v.chat_id = a.chat_id AND v.message_id = a.message_id AND v.ordinal = a.ordinal AND (? = '' OR v.model = ?)
		  WHERE m.kind != 'unsent' AND a.path != '' AND `+sqlIsImageAttachment+` AND v.chat_id IS NULL)`,
		st.Model, st.Model, st.Model, st.Model, st.Model, st.Model).
		Scan(&st.TotalImages, &st.Indexed, &st.Skipped, &st.Pending)
	return st, err
}

func (s *Store) loadVisualCache(ctx context.Context, model string) (*visualCacheSet, error) {
	// SQLite changes data_version on commits from other connections. The
	// router sends PRAGMA to the one writer, so successive values are comparable
	// even if the SELECTs use different readers. Local commits use visualGen.
	var version int64
	if err := s.db.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&version); err != nil {
		return nil, err
	}

	s.visualMu.Lock()
	cached := s.visualCache
	gen := s.visualGen
	s.visualMu.Unlock()
	if cached != nil && cached.model == model && cached.dataVersion == version {
		return cached, nil
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT v.chat_id, v.message_id, v.ordinal, m.ts, v.dhash, v.full_vec, v.animal_vec
		FROM media_visual_index v
		JOIN messages m ON m.chat_id = v.chat_id AND m.id = v.message_id
		WHERE v.model = ? AND v.dims > 0 AND m.kind != 'unsent'`, model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var entries []visualCacheEntry
	for rows.Next() {
		var e visualCacheEntry
		var dhashHex string
		var fullBytes, animalBytes []byte
		if err = rows.Scan(&e.chatID, &e.messageID, &e.ordinal, &e.ts, &dhashHex, &fullBytes, &animalBytes); err != nil {
			return nil, err
		}
		if len(fullBytes) == 0 {
			continue
		}
		if h, ok := parseHexUint64(dhashHex); ok {
			e.dhash = h
			e.hasDHash = true
		}
		e.fullVec, e.fullNorm = bytesToInt8Norm(fullBytes)
		if len(animalBytes) == len(fullBytes) {
			e.animalVec, e.animalNorm = bytesToInt8Norm(animalBytes)
		}
		entries = append(entries, e)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}

	set := &visualCacheSet{model: model, entries: entries, dataVersion: version}
	s.visualMu.Lock()
	if s.visualGen == gen {
		s.visualCache = set
	}
	s.visualMu.Unlock()
	return set, nil
}

// SearchVisual scores all indexed images for q.Model against the query image's
// perceptual hashes and Apple Vision embeddings, applying optional chat, sender,
// tag, and time filters. Deduplicates multiple attachments per message by keeping
// the best-scoring image per (chat_id, message_id).
func (s *Store) SearchVisual(ctx context.Context, q VisualQuery) ([]VisualHit, error) {
	if q.Model == "" || len(q.FullVec) == 0 {
		return nil, nil
	}
	mode := strings.ToLower(strings.TrimSpace(q.Mode))
	if mode == "" {
		mode = "auto"
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > 60 {
		limit = 60
	}

	cache, err := s.loadVisualCache(ctx, q.Model)
	if err != nil {
		return nil, err
	}
	if len(cache.entries) == 0 {
		return nil, nil
	}

	var allowed map[MessageKey]bool
	if len(q.ChatIDs) > 0 || q.SenderID != "" || q.ContactTag != "" || q.Since > 0 || q.Until > 0 {
		allowed, err = s.filteredVisualMessages(ctx, q)
		if err != nil {
			return nil, err
		}
		if len(allowed) == 0 {
			return nil, nil
		}
	}

	qHashes := parseQueryDHashes(q.DHash, q.DHashRot)
	qFull, qFullNorm := bytesToInt8Norm(q.FullVec)
	var qAnimal []int8
	var qAnimalNorm float64
	hasQAnimal := len(q.AnimalVec) == len(q.FullVec)
	if hasQAnimal {
		qAnimal, qAnimalNorm = bytesToInt8Norm(q.AnimalVec)
	}

	type scoredEntry struct {
		entry        visualCacheEntry
		matchKind    string
		score        float64
		fullSim      float64
		animalSim    float64
		hasAnimalSim bool
		hamming      int
		rankScore    float64
	}

	// Keep the best-scoring attachment per message so multi-photo messages do not duplicate hits.
	bestByMsg := make(map[MessageKey]scoredEntry)
	for _, e := range cache.entries {
		if len(e.fullVec) != len(qFull) {
			continue
		}
		if q.Since > 0 && e.ts < q.Since {
			continue
		}
		if q.Until > 0 && e.ts >= q.Until {
			continue
		}
		mk := MessageKey{ChatID: e.chatID, MessageID: e.messageID}
		if mk == q.Exclude || (allowed != nil && !allowed[mk]) {
			continue
		}

		minHam := 64
		if e.hasDHash && len(qHashes) > 0 {
			for _, qh := range qHashes {
				if d := bits.OnesCount64(e.dhash ^ qh); d < minHam {
					minHam = d
				}
			}
		}

		fullSim := cosineInt8(qFull, qFullNorm, e.fullVec, e.fullNorm)
		var animalSim float64
		hasAnimal := false
		if hasQAnimal && len(e.animalVec) == len(qAnimal) && e.animalNorm > 0 {
			animalSim = cosineInt8(qAnimal, qAnimalNorm, e.animalVec, e.animalNorm)
			hasAnimal = true
		}

		matchKind, visualScore, rankScore, keep := scoreVisualCandidate(mode, minHam, fullSim, animalSim, hasAnimal, hasQAnimal)
		if !keep {
			continue
		}

		cand := scoredEntry{
			entry:        e,
			matchKind:    matchKind,
			score:        visualScore,
			fullSim:      fullSim,
			animalSim:    animalSim,
			hasAnimalSim: hasAnimal,
			hamming:      minHam,
			rankScore:    rankScore,
		}
		if prev, ok := bestByMsg[mk]; !ok || cand.rankScore > prev.rankScore {
			bestByMsg[mk] = cand
		}
	}

	if len(bestByMsg) == 0 {
		return nil, nil
	}

	ranked := make([]scoredEntry, 0, len(bestByMsg))
	for _, c := range bestByMsg {
		ranked = append(ranked, c)
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].rankScore != ranked[j].rankScore {
			return ranked[i].rankScore > ranked[j].rankScore
		}
		if ranked[i].entry.ts != ranked[j].entry.ts {
			return ranked[i].entry.ts > ranked[j].entry.ts
		}
		return ranked[i].entry.messageID < ranked[j].entry.messageID
	})
	// Validate live non-unsent messages before slicing to limit so stale/unsent rows
	// never steal top-K slots from real matches.
	type liveRanked struct {
		cand scoredEntry
		msg  Message
	}
	live := make([]liveRanked, 0, min(limit, len(ranked)))
	staleCache := false
	for _, c := range ranked {
		msg, merr := s.Message(ctx, c.entry.chatID, c.entry.messageID)
		if merr != nil {
			if !errors.Is(merr, ErrNotFound) {
				return nil, merr
			}
			staleCache = true
			continue
		}
		if msg == nil || msg.Kind == "unsent" {
			staleCache = true
			continue
		}
		if q.Accept != nil && !q.Accept(*msg) {
			continue
		}
		live = append(live, liveRanked{cand: c, msg: *msg})
		if len(live) >= limit {
			break
		}
	}
	if staleCache {
		s.dropVisualCache()
	}
	if len(live) == 0 {
		return nil, nil
	}

	var attsByMsg map[MessageKey][]Attachment
	if !q.WithoutFiles {
		keys := make([]MessageKey, len(live))
		for i, lr := range live {
			keys[i] = MessageKey{ChatID: lr.cand.entry.chatID, MessageID: lr.cand.entry.messageID}
		}
		attsByMsg, err = s.AttachmentsForMessages(ctx, keys)
		if err != nil {
			return nil, err
		}
	}
	hits := make([]VisualHit, 0, len(live))
	for _, lr := range live {
		c := lr.cand
		var att Attachment
		for _, a := range attsByMsg[MessageKey{ChatID: c.entry.chatID, MessageID: c.entry.messageID}] {
			if a.Ordinal == c.entry.ordinal {
				att = a
				break
			}
		}
		hits = append(hits, VisualHit{
			Message:      lr.msg,
			Attachment:   att,
			Ordinal:      c.entry.ordinal,
			MatchKind:    c.matchKind,
			Score:        round4(c.score),
			FullSim:      round4(c.fullSim),
			AnimalSim:    round4(c.animalSim),
			HasAnimalSim: c.hasAnimalSim,
			Hamming:      c.hamming,
			rankScore:    c.rankScore,
		})
	}
	return hits, nil
}

func (s *Store) filteredVisualMessages(ctx context.Context, q VisualQuery) (map[MessageKey]bool, error) {
	where := []string{"v.model = ?", "v.dims > 0", "m.kind != 'unsent'"}
	args := []any{q.Model}

	if len(q.ChatIDs) > 0 {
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

	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT v.chat_id, v.message_id
		FROM media_visual_index v
		JOIN messages m ON m.chat_id = v.chat_id AND m.id = v.message_id
		WHERE `+strings.Join(where, " AND "), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	allowed := map[MessageKey]bool{}
	for rows.Next() {
		var cid, mid string
		if err = rows.Scan(&cid, &mid); err != nil {
			return nil, err
		}
		allowed[MessageKey{ChatID: cid, MessageID: mid}] = true
	}
	return allowed, rows.Err()
}

// scoreVisualCandidate applies the shared calibrated scoring contract across
// perceptual hash (dhash64) and Apple Vision FeaturePrint embeddings.
func scoreVisualCandidate(mode string, minHamming int, fullSim, animalSim float64, hasBothAnimals, queryHasAnimal bool) (matchKind string, visualScore, rankScore float64, keep bool) {
	if hasBothAnimals {
		visualScore = VisualFullWeight*fullSim + VisualAnimalWeight*animalSim
	} else if queryHasAnimal {
		visualScore = VisualMissingAnimalPenalty * fullSim
	} else {
		visualScore = fullSim
	}

	isExact := (minHamming <= VisualExactMaxHamming && fullSim >= VisualExactMinFullCos) ||
		fullSim >= VisualExactFullCos ||
		(minHamming <= VisualExactWideHamming && fullSim >= VisualExactWideMinFullCos)

	if isExact {
		matchKind = "exact"
		// Exact matches always rank ahead of similar matches (+1.0 tier offset).
		hamScore := 1.0 - float64(minHamming)/64.0
		if hamScore < 0 {
			hamScore = 0
		}
		exactScore := 0.35*hamScore + 0.65*fullSim
		if visualScore < exactScore {
			visualScore = exactScore
		}
		return matchKind, clamp01(visualScore), 1.0 + exactScore, true
	}

	switch mode {
	case "exact":
		return "", 0, 0, false
	case "similar":
		if visualScore < VisualSimilarMinSimilarity {
			return "", 0, 0, false
		}
	default: // "auto"
		if visualScore < VisualAutoMinSimilarity {
			return "", 0, 0, false
		}
	}
	return "similar", clamp01(visualScore), visualScore, true
}

func parseHexUint64(s string) (uint64, bool) {
	s = strings.TrimSpace(s)
	if len(s) == 0 || len(s) > 16 {
		return 0, false
	}
	v, err := strconv.ParseUint(s, 16, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func parseQueryDHashes(primary string, rot []string) []uint64 {
	seen := map[uint64]bool{}
	var out []uint64
	add := func(s string) {
		if v, ok := parseHexUint64(s); ok && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	add(primary)
	for _, h := range rot {
		add(h)
	}
	return out
}

func bytesToInt8Norm(b []byte) ([]int8, float64) {
	v := make([]int8, len(b))
	var sum int64
	for i, x := range b {
		iv := int8(x)
		v[i] = iv
		sum += int64(iv) * int64(iv)
	}
	return v, math.Sqrt(float64(sum))
}

func cosineInt8(a []int8, na float64, b []int8, nb float64) float64 {
	if na == 0 || nb == 0 || len(a) != len(b) {
		return 0
	}
	var dot int64
	for i := range a {
		dot += int64(a[i]) * int64(b[i])
	}
	return float64(dot) / (na * nb)
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}
