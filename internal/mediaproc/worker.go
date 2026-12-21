package mediaproc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/razvangirgiz/mezzenger/internal/embed"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

// IndexerConfig controls opt-in local background indexing on serve.
// OCR, document indexing, voice transcription, and visual indexing are all off by default.
type IndexerConfig struct {
	DataDir      string
	OCROn        bool
	DocIndexOn   bool
	TranscribeOn bool
	VisualOn     bool
	WhisperModel string
	Embedder     embed.Embedder
	Pace         time.Duration
	Log          func(format string, args ...any)
}

// ConfigFromEnv builds an IndexerConfig from MEZZENGER_OCR,
// MEZZENGER_INDEX_DOCUMENTS, MEZZENGER_TRANSCRIBE, MEZZENGER_VISUAL_INDEX,
// and MEZZENGER_WHISPER_MODEL.
func ConfigFromEnv(dataDir string, emb embed.Embedder) IndexerConfig {
	isLocal := func(key string) bool {
		v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
		return v == "local" || v == "1" || v == "true" || v == "on"
	}
	return IndexerConfig{
		DataDir:      dataDir,
		OCROn:        isLocal("MEZZENGER_OCR"),
		DocIndexOn:   isLocal("MEZZENGER_INDEX_DOCUMENTS"),
		TranscribeOn: isLocal("MEZZENGER_TRANSCRIBE"),
		VisualOn:     isLocal("MEZZENGER_VISUAL_INDEX"),
		WhisperModel: strings.TrimSpace(os.Getenv("MEZZENGER_WHISPER_MODEL")),
		Embedder:     emb,
		Pace:         50 * time.Millisecond,
	}
}

// IndexerStatus summarizes background indexing health for get_status / archive_overview.
type IndexerStatus struct {
	OCREnabled        bool
	OCRBackend        string
	DocIndexEnabled   bool
	TranscribeEnabled bool
	TranscribeReady   bool
	VisualEnabled     bool
	VisualReady       bool
	VisualModel       string
	VisualStats       store.VisualIndexStats
	EmbedModel        string
	EmbedIndexed      int
	EmbedPending      int
	Stats             store.MediaTextStats
}

// Indexer runs opt-in background OCR, document text extraction, voice
// transcription, visual feature indexing, and embedding draining for one store.
type Indexer struct {
	store *store.Store
	cfg   IndexerConfig

	mu          sync.Mutex
	ctx         context.Context
	cancel      context.CancelFunc
	wg          sync.WaitGroup
	started     bool
	ocrQueue    []store.MessageKey
	docQueue    []store.MessageKey
	trQueue     []store.MessageKey
	visualQueue []store.MessageKey
	ocrKick     chan struct{}
	docKick     chan struct{}
	trKick      chan struct{}
	visualKick  chan struct{}
	embedKick   chan struct{}
	failures    map[string]int
}

// NewIndexer constructs an Indexer (call Start to launch background loops).
func NewIndexer(st *store.Store, cfg IndexerConfig) *Indexer {
	if cfg.Pace <= 0 {
		cfg.Pace = 50 * time.Millisecond
	}
	return &Indexer{
		store:      st,
		cfg:        cfg,
		ocrKick:    make(chan struct{}, 1),
		docKick:    make(chan struct{}, 1),
		trKick:     make(chan struct{}, 1),
		visualKick: make(chan struct{}, 1),
		embedKick:  make(chan struct{}, 1),
		failures:   map[string]int{},
	}
}

// Start launches background workers for enabled indexers and embedding draining.
func (idx *Indexer) Start(parent context.Context) {
	if idx == nil || idx.store == nil {
		return
	}
	idx.mu.Lock()
	if idx.started {
		idx.mu.Unlock()
		return
	}
	idx.started = true
	idx.ctx, idx.cancel = context.WithCancel(parent)
	idx.mu.Unlock()

	if idx.cfg.OCROn && OCRAvailable(idx.cfg.DataDir) {
		idx.wg.Add(1)
		go idx.runLoop(store.MediaTextOCR, idx.ocrKick)
	}
	if idx.cfg.DocIndexOn {
		idx.wg.Add(1)
		go idx.runLoop(store.MediaTextDoc, idx.docKick)
	}
	if idx.cfg.TranscribeOn && TranscribeAvailable(idx.cfg.DataDir, idx.cfg.WhisperModel) {
		idx.wg.Add(1)
		go idx.runLoop(store.MediaTextTranscript, idx.trKick)
	}
	if idx.cfg.VisualOn && VisualAvailable(idx.cfg.DataDir) {
		idx.wg.Add(1)
		go idx.runVisualLoop()
	}
	if idx.cfg.Embedder != nil {
		idx.wg.Add(1)
		go idx.runEmbedLoop()
	}
}

// Stop halts background indexing and waits up to 5 seconds for active helpers.
func (idx *Indexer) Stop() {
	if idx == nil {
		return
	}
	idx.mu.Lock()
	cancel := idx.cancel
	started := idx.started
	idx.mu.Unlock()
	if !started || cancel == nil {
		return
	}
	cancel()
	done := make(chan struct{})
	go func() {
		idx.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
}

// NotifyAttachment prioritizes a newly saved live attachment for OCR, document
// extraction, or voice transcription.
func (idx *Indexer) NotifyAttachment(chatID, messageID string) {
	if idx == nil || chatID == "" || messageID == "" {
		return
	}
	key := store.MessageKey{ChatID: chatID, MessageID: messageID}
	idx.mu.Lock()
	if idx.cfg.OCROn {
		idx.ocrQueue = append(idx.ocrQueue, key)
	}
	if idx.cfg.DocIndexOn {
		idx.docQueue = append(idx.docQueue, key)
	}
	if idx.cfg.TranscribeOn {
		idx.trQueue = append(idx.trQueue, key)
	}
	if idx.cfg.VisualOn {
		idx.visualQueue = append(idx.visualQueue, key)
	}
	idx.mu.Unlock()
	if idx.cfg.OCROn {
		signalChan(idx.ocrKick)
	}
	if idx.cfg.DocIndexOn {
		signalChan(idx.docKick)
	}
	if idx.cfg.TranscribeOn {
		signalChan(idx.trKick)
	}
	if idx.cfg.VisualOn {
		signalChan(idx.visualKick)
	}
}

// KickEmbed wakes the background embedding drainer (after new messages or new media text).
func (idx *Indexer) KickEmbed() {
	if idx == nil || idx.cfg.Embedder == nil {
		return
	}
	signalChan(idx.embedKick)
}

// TranscribeEnabled reports whether local voice transcription is enabled and ready.
func (idx *Indexer) TranscribeEnabled() bool {
	if idx == nil {
		return false
	}
	return idx.cfg.TranscribeOn && TranscribeAvailable(idx.cfg.DataDir, idx.cfg.WhisperModel)
}

// VisualEnabled reports whether local visual image indexing is enabled.
func (idx *Indexer) VisualEnabled() bool {
	if idx == nil {
		return false
	}
	return idx.cfg.VisualOn
}

// DataDir returns the configured data directory (for Vision helper caching).
func (idx *Indexer) DataDir() string {
	if idx == nil {
		return ""
	}
	return idx.cfg.DataDir
}

// WhisperModel returns the configured whisper model name or path.
func (idx *Indexer) WhisperModel() string {
	if idx == nil {
		return ""
	}
	return idx.cfg.WhisperModel
}

// TranscribeOnDemand transcribes an audio message (reusing cached transcript
// unless language is explicitly specified) and persists it when enabled.
func (idx *Indexer) TranscribeOnDemand(ctx context.Context, chatID, messageID string, atts []store.Attachment, language string) (string, error) {
	if idx == nil || idx.store == nil {
		return "", nil
	}
	if language == "" {
		if mt, err := idx.store.MediaTextForMessage(ctx, chatID, messageID); err == nil && mt.Transcript != "" {
			return mt.Transcript, nil
		}
	}
	if !idx.TranscribeEnabled() {
		return "", nil
	}
	txt, err := TranscribeAttachments(ctx, idx.cfg.DataDir, idx.cfg.WhisperModel, atts, language)
	if err != nil {
		return "", err
	}
	if changed, serr := idx.store.SetMediaText(ctx, chatID, messageID, store.MediaTextTranscript, txt, store.AttachmentSourceHash(atts)); serr == nil && changed && txt != "" {
		idx.KickEmbed()
	}
	return txt, nil
}

// IndexOpened triggers background indexing of an attachment opened via get_media
// if that indexer is enabled and the row is not yet stored.
func (idx *Indexer) IndexOpened(chatID, messageID string) {
	if idx == nil {
		return
	}
	idx.NotifyAttachment(chatID, messageID)
}

// Status returns the current indexer configuration and database coverage counts.
func (idx *Indexer) Status(ctx context.Context) IndexerStatus {
	st := IndexerStatus{}
	if idx == nil {
		return st
	}
	st.OCREnabled = idx.cfg.OCROn
	st.OCRBackend = OCRBackend(idx.cfg.DataDir)
	st.DocIndexEnabled = idx.cfg.DocIndexOn
	st.TranscribeEnabled = idx.cfg.TranscribeOn
	st.TranscribeReady = TranscribeAvailable(idx.cfg.DataDir, idx.cfg.WhisperModel)
	st.VisualEnabled = idx.cfg.VisualOn
	st.VisualReady = VisualAvailable(idx.cfg.DataDir)
	if st.VisualEnabled && st.VisualReady {
		if info, err := VisualBackendInfo(ctx, idx.cfg.DataDir); err == nil {
			st.VisualModel = info.Model
		}
	}
	if idx.store != nil {
		if counts, err := idx.store.MediaTextCounts(ctx); err == nil {
			st.Stats = counts
		}
		if vstats, err := idx.store.VisualIndexCounts(ctx, st.VisualModel); err == nil {
			st.VisualStats = vstats
			if st.VisualModel == "" {
				st.VisualModel = vstats.Model
			}
		}
		if idx.cfg.Embedder != nil {
			st.EmbedModel = idx.cfg.Embedder.Name()
			if indexed, pending, err := idx.store.EmbeddingCounts(ctx, st.EmbedModel); err == nil {
				st.EmbedIndexed = indexed
				st.EmbedPending = pending
			}
		}
	}
	return st
}

func (idx *Indexer) logf(format string, args ...any) {
	if idx.cfg.Log != nil {
		idx.cfg.Log(format, args...)
	}
}

func (idx *Indexer) popQueue(kind string) (store.MessageKey, bool) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	var q *[]store.MessageKey
	switch kind {
	case store.MediaTextOCR:
		q = &idx.ocrQueue
	case store.MediaTextDoc:
		q = &idx.docQueue
	case store.MediaTextTranscript:
		q = &idx.trQueue
	default:
		return store.MessageKey{}, false
	}
	if len(*q) == 0 {
		return store.MessageKey{}, false
	}
	item := (*q)[0]
	*q = (*q)[1:]
	return item, true
}

func (idx *Indexer) runLoop(kind string, kick <-chan struct{}) {
	defer idx.wg.Done()
	// Run an initial backlog pass immediately, then sleep until kicked or periodic sweep.
	backlogDue := true
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()

	for {
		if idx.ctx.Err() != nil {
			return
		}
		// Drain live queue first (newest arrivals get priority).
		for {
			if idx.ctx.Err() != nil {
				return
			}
			key, ok := idx.popQueue(kind)
			if !ok {
				break
			}
			idx.processOne(kind, key.ChatID, key.MessageID, nil)
			if !sleepCtx(idx.ctx, idx.cfg.Pace) {
				return
			}
		}
		if backlogDue {
			var beforeTS int64
			for {
				if idx.ctx.Err() != nil {
					return
				}
				var page []store.PendingMediaItem
				var err error
				switch kind {
				case store.MediaTextOCR:
					page, err = idx.store.PendingMediaForOCR(idx.ctx, 50, beforeTS)
				case store.MediaTextDoc:
					page, err = idx.store.PendingMediaForDocIndex(idx.ctx, 50, beforeTS)
				case store.MediaTextTranscript:
					page, err = idx.store.PendingMediaForTranscribe(idx.ctx, 50, beforeTS)
				}
				if err != nil || len(page) == 0 {
					backlogDue = false
					break
				}
				progressed := false
				for _, item := range page {
					if idx.ctx.Err() != nil {
						return
					}
					if idx.failCount(kind, item.ChatID, item.MessageID) >= 2 {
						continue
					}
					idx.processOne(kind, item.ChatID, item.MessageID, item.Attachments)
					progressed = true
					if !sleepCtx(idx.ctx, idx.cfg.Pace) {
						return
					}
				}
				lastTS := page[len(page)-1].TS
				if len(page) < 50 || !progressed || (beforeTS > 0 && lastTS >= beforeTS) {
					backlogDue = false
					break
				}
				beforeTS = lastTS
			}
		}
		select {
		case <-idx.ctx.Done():
			return
		case <-kick:
		case <-ticker.C:
			backlogDue = true
		}
	}
}

func (idx *Indexer) processOne(kind, chatID, messageID string, atts []store.Attachment) {
	if len(atts) == 0 {
		var err error
		atts, err = idx.store.Attachments(idx.ctx, chatID, messageID)
		if err != nil || len(atts) == 0 {
			return
		}
	}
	var text string
	var err error
	hasRelevant := false
	switch kind {
	case store.MediaTextOCR:
		for _, a := range atts {
			if IsImageAttachment(a) {
				hasRelevant = true
				break
			}
		}
		if !hasRelevant {
			return
		}
		text, err = OCRAttachments(idx.ctx, idx.cfg.DataDir, atts)
	case store.MediaTextDoc:
		for _, a := range atts {
			if IsDocumentAttachment(a) {
				hasRelevant = true
				break
			}
		}
		if !hasRelevant {
			return
		}
		text, err = ExtractDocAttachments(idx.ctx, atts)
	case store.MediaTextTranscript:
		for _, a := range atts {
			if IsAudioAttachment(a) {
				hasRelevant = true
				break
			}
		}
		if !hasRelevant {
			return
		}
		text, err = TranscribeAttachments(idx.ctx, idx.cfg.DataDir, idx.cfg.WhisperModel, atts, "")
	default:
		return
	}
	if err != nil {
		if idx.ctx.Err() != nil {
			return
		}
		n := idx.incFail(kind, chatID, messageID)
		if n >= 2 {
			// Record empty text after retries so broken files don't spin forever.
			_, _ = idx.store.SetMediaText(idx.ctx, chatID, messageID, kind, "", store.AttachmentSourceHash(atts))
		} else {
			idx.logf("mediaproc %s (%s/%s): %v", kind, chatID, messageID, err)
		}
		return
	}
	idx.clearFail(kind, chatID, messageID)
	changed, serr := idx.store.SetMediaText(idx.ctx, chatID, messageID, kind, text, store.AttachmentSourceHash(atts))
	if serr != nil {
		idx.logf("mediaproc save %s (%s/%s): %v", kind, chatID, messageID, serr)
		return
	}
	if changed && text != "" {
		idx.KickEmbed()
	}
}

func (idx *Indexer) runEmbedLoop() {
	defer idx.wg.Done()
	// Give startup a brief moment before draining pending embeddings.
	if !sleepCtx(idx.ctx, 2*time.Second) {
		return
	}
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	backoff := 2 * time.Second

	for {
		if idx.ctx.Err() != nil {
			return
		}
		for {
			if idx.ctx.Err() != nil {
				return
			}
			n, caughtUp, err := idx.store.IndexEmbeddingsBatch(idx.ctx, idx.cfg.Embedder, 64)
			if err != nil {
				if idx.ctx.Err() != nil {
					return
				}
				idx.logf("embed background: %v (retrying in %s)", err, backoff)
				if !sleepCtx(idx.ctx, backoff) {
					return
				}
				backoff = min(backoff*2, 2*time.Minute)
				break
			}
			backoff = 2 * time.Second
			if caughtUp || n == 0 {
				break
			}
			if !sleepCtx(idx.ctx, 100*time.Millisecond) {
				return
			}
		}
		select {
		case <-idx.ctx.Done():
			return
		case <-idx.embedKick:
		case <-ticker.C:
		}
	}
}

func (idx *Indexer) failKey(kind, chatID, messageID string) string {
	return kind + "\x00" + chatID + "\x00" + messageID
}

func (idx *Indexer) failCount(kind, chatID, messageID string) int {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	return idx.failures[idx.failKey(kind, chatID, messageID)]
}

func (idx *Indexer) incFail(kind, chatID, messageID string) int {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	k := idx.failKey(kind, chatID, messageID)
	idx.failures[k]++
	return idx.failures[k]
}

func (idx *Indexer) clearFail(kind, chatID, messageID string) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	delete(idx.failures, idx.failKey(kind, chatID, messageID))
}

func signalChan(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (idx *Indexer) popVisualQueueBatch(maxItems int) []store.MessageKey {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if len(idx.visualQueue) == 0 {
		return nil
	}
	n := min(maxItems, len(idx.visualQueue))
	batch := make([]store.MessageKey, n)
	copy(batch, idx.visualQueue[:n])
	idx.visualQueue = idx.visualQueue[n:]
	return batch
}

func (idx *Indexer) resolveAttachmentPath(raw string) string {
	if raw == "" || filepath.IsAbs(raw) || idx.cfg.DataDir == "" {
		return raw
	}
	return filepath.Join(idx.cfg.DataDir, raw)
}

func (idx *Indexer) runVisualLoop() {
	defer idx.wg.Done()
	info, err := VisualBackendInfo(idx.ctx, idx.cfg.DataDir)
	if err != nil {
		idx.logf("mediaproc visual: %v", err)
		return
	}
	model := info.Model
	backlogDue := true
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()

	for {
		if idx.ctx.Err() != nil {
			return
		}
		// Drain live queue first (newest arrivals get priority, batched up to 16 messages).
		for {
			if idx.ctx.Err() != nil {
				return
			}
			keys := idx.popVisualQueueBatch(16)
			if len(keys) == 0 {
				break
			}
			attsByMsg, aerr := idx.store.AttachmentsForMessages(idx.ctx, keys)
			if aerr != nil {
				continue
			}
			var items []store.PendingVisualItem
			for _, k := range keys {
				for _, a := range attsByMsg[k] {
					if !IsImageAttachment(a) || a.Path == "" {
						continue
					}
					items = append(items, store.PendingVisualItem{
						ChatID:     k.ChatID,
						MessageID:  k.MessageID,
						Ordinal:    a.Ordinal,
						Attachment: a,
						SourceHash: store.SingleAttachmentSourceHash(a),
					})
				}
			}
			if len(items) > 0 {
				idx.processVisualBatch(model, items)
			}
			if !sleepCtx(idx.ctx, idx.cfg.Pace) {
				return
			}
		}

		if backlogDue {
			for {
				if idx.ctx.Err() != nil {
					return
				}
				page, perr := idx.store.PendingMediaForVisualIndex(idx.ctx, model, visualBatchSize, 0)
				if perr != nil || len(page) == 0 {
					backlogDue = false
					break
				}
				saved := idx.processVisualBatch(model, page)
				if saved == 0 {
					backlogDue = false
					break
				}
				if !sleepCtx(idx.ctx, idx.cfg.Pace) {
					return
				}
			}
		}

		select {
		case <-idx.ctx.Done():
			return
		case <-idx.visualKick:
		case <-ticker.C:
			backlogDue = true
		}
	}
}

func (idx *Indexer) processVisualBatch(model string, items []store.PendingVisualItem) int {
	if len(items) == 0 {
		return 0
	}
	var toExtract []store.PendingVisualItem
	var paths []string
	var skipped []store.VisualFeature

	for _, it := range items {
		p := idx.resolveAttachmentPath(it.Attachment.Path)
		if p == "" {
			continue
		}
		st, err := os.Stat(p)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				skipped = append(skipped, store.VisualFeature{
					ChatID:     it.ChatID,
					MessageID:  it.MessageID,
					Ordinal:    it.Ordinal,
					Model:      model,
					Dims:       0,
					FullVec:    []byte{},
					SourceHash: it.SourceHash,
				})
			} else {
				idx.logf("mediaproc visual stat %s: %v", p, err)
			}
			continue
		}
		if !st.Mode().IsRegular() || st.Size() == 0 {
			skipped = append(skipped, store.VisualFeature{
				ChatID:     it.ChatID,
				MessageID:  it.MessageID,
				Ordinal:    it.Ordinal,
				Model:      model,
				Dims:       0,
				FullVec:    []byte{},
				SourceHash: it.SourceHash,
			})
			continue
		}
		toExtract = append(toExtract, it)
		paths = append(paths, p)
	}

	var toSave []store.VisualFeature
	toSave = append(toSave, skipped...)

	if len(paths) > 0 {
		extracted, err := ExtractVisualBatch(idx.ctx, idx.cfg.DataDir, paths)
		if err != nil {
			if idx.ctx.Err() == nil {
				idx.logf("mediaproc visual batch (%d files): %v", len(paths), err)
			}
			return 0
		}
		byPath := make(map[string]VisualExtract, len(extracted))
		for _, r := range extracted {
			byPath[r.Path] = r
		}
		for i, it := range toExtract {
			p := paths[i]
			r, ok := byPath[p]
			if !ok {
				continue
			}
			if !r.OK || len(r.FullVec) == 0 {
				// Record sentinel dims=0 so corrupt/unsupported files do not spin forever.
				toSave = append(toSave, store.VisualFeature{
					ChatID:     it.ChatID,
					MessageID:  it.MessageID,
					Ordinal:    it.Ordinal,
					Model:      model,
					Dims:       0,
					FullVec:    []byte{},
					SourceHash: it.SourceHash,
				})
				continue
			}
			m := r.Model
			if m == "" {
				m = model
			}
			toSave = append(toSave, store.VisualFeature{
				ChatID:     it.ChatID,
				MessageID:  it.MessageID,
				Ordinal:    it.Ordinal,
				Model:      m,
				DHash:      r.DHash,
				Dims:       r.Dims,
				FullVec:    r.FullVec,
				AnimalVec:  r.AnimalVec,
				SourceHash: it.SourceHash,
			})
		}
	}

	if len(toSave) > 0 {
		if err := idx.store.SetVisualIndexBatch(idx.ctx, toSave); err != nil {
			if idx.ctx.Err() == nil {
				idx.logf("mediaproc visual save (%d rows): %v", len(toSave), err)
			}
			return 0
		}
	}
	return len(toSave)
}
