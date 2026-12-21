package live

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waArmadilloApplication"
	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

// Download sources stored in media_downloads.source.
const (
	sourceE2EE  = "e2ee"
	sourceInbox = "inbox"
)

const (
	mediaConcurrency    = 2
	mediaAttemptTimeout = 90 * time.Second
	// mediaLease keeps a running download from being picked again by the
	// retry loop. A finished attempt replaces it.
	mediaLease       = 3 * time.Minute
	mediaPoll        = 30 * time.Second
	defaultRetryBase = 30 * time.Second
	maxRetryDelay    = time.Hour
	defaultAttempts  = 6
	mediaBatch       = 50
	// payloadPurgeEvery is how often the retry loop clears old payloads.
	payloadPurgeEvery = time.Hour
	// mediaNotReadyWait is when a download that found the socket down is
	// tried again. It is not counted as an attempt.
	mediaNotReadyWait = 30 * time.Second
)

var errNoFileSaved = errors.New("no file could be saved")

// mediaJob is one download attempt. tracked means a media_downloads row
// exists and gets the result; version is the row's payload version the
// attempt downloads. e2ee means it needs the encrypted socket.
type mediaJob struct {
	load    func(context.Context) ([]*Media, error)
	tracked bool
	version int64
	e2ee    bool
}

// downloadPayload is what a later process needs to fetch the files again: the
// encrypted message (it carries the media keys and direct paths) or the inbox
// file URLs. It is stored, never logged.
type downloadPayload struct {
	App   string        `json:"app,omitempty"`
	Proto []byte        `json:"proto,omitempty"`
	Files []payloadFile `json:"files,omitempty"`
}

type payloadFile struct {
	Ordinal int    `json:"ordinal"`
	URL     string `json:"url"`
	Mime    string `json:"mime,omitempty"`
	Name    string `json:"name,omitempty"`
	Kind    string `json:"kind,omitempty"`
	Size    int64  `json:"size,omitempty"`
}

// errNotPersisted wraps a download that could not be written to
// media_downloads. The event must not be acknowledged then, so the server
// sends it again.
var errNotPersisted = errors.New("media download not persisted")

// queueMedia records an encrypted media message before its event is
// acknowledged, then starts the first download with the event in hand. An
// error means the row was not written and the event must not be acked.
func (s *Syncer) queueMedia(evt *events.FBMessage, chatID, messageID string) error {
	if s == nil || s.media == nil || s.mediaDir == "" || evt == nil {
		return nil
	}
	var p downloadPayload
	var err error
	switch msg := evt.Message.(type) {
	case *waConsumerApplication.ConsumerApplication:
		p.App = "consumer"
		p.Proto, err = proto.Marshal(msg)
	case *waArmadilloApplication.Armadillo:
		p.App = "armadillo"
		p.Proto, err = proto.Marshal(msg)
	default:
		err = errors.New("unknown message type")
	}
	if err != nil {
		// Nothing a redelivery could fix: try once in this process, untracked.
		s.enqueueMedia(chatID, messageID, mediaJob{load: func(ctx context.Context) ([]*Media, error) {
			return s.media.DownloadMedia(ctx, evt)
		}})
		return nil
	}
	start, tracked, err := s.persistDownload(chatID, messageID, sourceE2EE, p)
	if err != nil {
		return err
	}
	if start {
		// A new row starts at version 1.
		job := s.e2eeJob(chatID, messageID, evt, 1)
		job.tracked = tracked
		s.enqueueMedia(chatID, messageID, job)
	}
	return nil
}

// e2eeJob downloads the files of an encrypted message that are not saved
// yet. The check runs when the attempt starts, so a retry of an album does
// not fetch again the files an earlier attempt saved: with a per-attempt
// timeout, fetching them all every time could keep the last file from ever
// getting its turn. A file already saved is not fetched, so an error for it
// cannot decide the outcome either.
func (s *Syncer) e2eeJob(chatID, messageID string, evt *events.FBMessage, version int64) mediaJob {
	return mediaJob{tracked: true, version: version, e2ee: true, load: func(ctx context.Context) ([]*Media, error) {
		if s.media == nil {
			return nil, errors.New("encrypted downloader is not connected")
		}
		var saved map[int]bool
		if s.store != nil {
			saved = s.savedOrdinals(ctx, chatID, messageID)
		}
		if len(saved) == 0 {
			return s.media.DownloadMedia(ctx, evt)
		}
		files, err := s.media.DownloadMedia(withSavedOrdinals(ctx, saved), evt)
		// A downloader that ignores the saved set must not overwrite a
		// saved file either.
		kept := files[:0:0]
		for _, f := range files {
			if f != nil && !saved[f.Ordinal] {
				kept = append(kept, f)
			}
		}
		return kept, err
	}}
}

// queueRemote records inbox files (signed URLs) and starts their download.
// The files of one message can arrive in separate tables, and the inbox is
// replayed on every start, so the files are merged by ordinal into the stored
// payload: a file already saved is skipped, a known one gets its fresher URL
// (a pending or expired download then starts an attempt with it), and a new
// one makes the download pending again (even when it was done) and starts an
// attempt for the new payload version.
func (s *Syncer) queueRemote(chatID, messageID string, files []remoteFile) error {
	if s.store == nil {
		pending := append([]remoteFile(nil), files...)
		s.enqueueMedia(chatID, messageID, mediaJob{load: func(ctx context.Context) ([]*Media, error) {
			return s.fetchRemote(ctx, pending)
		}})
		return nil
	}
	saved := s.savedOrdinals(s.ctx, chatID, messageID)
	var fresh []payloadFile
	for _, f := range files {
		if !saved[f.ordinal] {
			fresh = append(fresh, payloadFile{Ordinal: f.ordinal, URL: f.url, Mime: f.mime, Name: f.name, Kind: f.kind, Size: f.size})
		}
	}
	var merged []payloadFile
	started, version, err := s.store.MergeDownload(s.ctx, chatID, messageID, sourceInbox, time.Now().Add(mediaLease).UnixMilli(),
		func(cur *store.MediaDownload) ([]byte, bool, error) {
			var added bool
			merged, added = mergePayloadFiles(cur, fresh, saved)
			if len(merged) == 0 {
				return nil, false, nil
			}
			raw, err := json.Marshal(downloadPayload{Files: merged})
			return raw, added, err
		})
	if err != nil {
		s.logger.Warn().Str("reason", safeReason(err)).Str("chat_id", chatID).Str("message_id", messageID).Msg("live: media download not persisted; the event is not acknowledged")
		return fmt.Errorf("%w: %s", errNotPersisted, safeReason(err))
	}
	if started {
		s.enqueueMedia(chatID, messageID, s.inboxJob(chatID, messageID, remoteFiles(merged), version))
	}
	return nil
}

// mergePayloadFiles combines the files stored for an inbox download with the
// ones just seen, by ordinal, leaving out ordinals already saved. A newer URL
// replaces the stored one. added reports a file the stored payload did not
// have. A row from another source is not touched (nil).
func mergePayloadFiles(cur *store.MediaDownload, fresh []payloadFile, saved map[int]bool) (merged []payloadFile, added bool) {
	byOrdinal := map[int]payloadFile{}
	if cur != nil {
		if cur.Source != sourceInbox {
			return nil, false
		}
		var old downloadPayload
		if len(cur.Payload) > 0 && json.Unmarshal(cur.Payload, &old) == nil {
			for _, f := range old.Files {
				if !saved[f.Ordinal] {
					byOrdinal[f.Ordinal] = f
				}
			}
		}
	}
	for _, f := range fresh {
		if _, known := byOrdinal[f.Ordinal]; !known {
			added = true
		}
		byOrdinal[f.Ordinal] = f
	}
	for _, f := range byOrdinal {
		merged = append(merged, f)
	}
	sort.Slice(merged, func(i, j int) bool { return merged[i].Ordinal < merged[j].Ordinal })
	return merged, added
}

func remoteFiles(files []payloadFile) []remoteFile {
	out := make([]remoteFile, 0, len(files))
	for _, f := range files {
		out = append(out, remoteFile{ordinal: f.Ordinal, url: f.URL, mime: f.Mime, name: f.Name, kind: f.Kind, size: f.Size})
	}
	return out
}

// savedOrdinals is the set of attachment ordinals already stored for a
// message. A read error counts as none saved: the files are fetched again
// and overwrite the same rows.
func (s *Syncer) savedOrdinals(ctx context.Context, chatID, messageID string) map[int]bool {
	out := map[int]bool{}
	files, err := s.store.Attachments(ctx, chatID, messageID)
	if err != nil {
		return out
	}
	for _, f := range files {
		out[f.Ordinal] = true
	}
	return out
}

// errNothingToFetch means every file of an inbox download is already saved.
// The attempt then finishes the download without fetching anything.
var errNothingToFetch = errors.New("every file is already saved")

// inboxJob fetches the inbox files of payload version that are not saved
// yet. The check runs when the attempt starts, so a rerun or a retry does
// not fetch a file that an earlier attempt already saved.
func (s *Syncer) inboxJob(chatID, messageID string, files []remoteFile, version int64) mediaJob {
	return mediaJob{tracked: true, version: version, load: func(ctx context.Context) ([]*Media, error) {
		saved := s.savedOrdinals(ctx, chatID, messageID)
		missing := make([]remoteFile, 0, len(files))
		for _, f := range files {
			if !saved[f.ordinal] {
				missing = append(missing, f)
			}
		}
		if len(missing) == 0 {
			return nil, errNothingToFetch
		}
		return s.fetchRemote(ctx, missing)
	}}
}

// persistDownload writes the download row. start says whether to run the
// first attempt now (a new row, or no store); tracked whether a row records
// the result. An error means the row could not be written.
func (s *Syncer) persistDownload(chatID, messageID, source string, p downloadPayload) (start, tracked bool, err error) {
	if s.store == nil {
		return true, false, nil
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return true, false, nil // cannot happen for this struct; try untracked
	}
	// Leased: the caller starts the first attempt now.
	start, err = s.store.QueueDownload(s.ctx, chatID, messageID, source, raw, time.Now().Add(mediaLease).UnixMilli())
	if err != nil {
		s.logger.Warn().Str("reason", safeReason(err)).Str("chat_id", chatID).Str("message_id", messageID).Msg("live: media download not persisted; the event is not acknowledged")
		return false, false, fmt.Errorf("%w: %s", errNotPersisted, safeReason(err))
	}
	return start, true, nil
}

// jobFromRow rebuilds a download from its stored payload.
func (s *Syncer) jobFromRow(d store.MediaDownload) (mediaJob, error) {
	var p downloadPayload
	if err := json.Unmarshal(d.Payload, &p); err != nil {
		return mediaJob{}, errors.New("stored download is unreadable")
	}
	switch d.Source {
	case sourceE2EE:
		evt := &events.FBMessage{}
		switch p.App {
		case "consumer":
			msg := &waConsumerApplication.ConsumerApplication{}
			if err := proto.Unmarshal(p.Proto, msg); err != nil {
				return mediaJob{}, errors.New("stored message is unreadable")
			}
			evt.Message = msg
		case "armadillo":
			msg := &waArmadilloApplication.Armadillo{}
			if err := proto.Unmarshal(p.Proto, msg); err != nil {
				return mediaJob{}, errors.New("stored message is unreadable")
			}
			evt.Message = msg
		default:
			return mediaJob{}, errors.New("stored message has an unknown type")
		}
		return s.e2eeJob(d.ChatID, d.MessageID, evt, d.Version), nil
	case sourceInbox:
		return s.inboxJob(d.ChatID, d.MessageID, remoteFiles(p.Files), d.Version), nil
	}
	return mediaJob{}, fmt.Errorf("unknown download source %q", d.Source)
}

// StartMediaRetry resumes stored downloads now and keeps retrying the ones
// that failed, until the syncer's context ends.
func (s *Syncer) StartMediaRetry() {
	if s == nil || s.store == nil || s.mediaDir == "" {
		return
	}
	kick := s.ensureMediaSem()
	// The loop joins mediaWG, so WaitMedia also waits for it to stop. No new
	// work is added once the context has ended.
	s.mediaMu.Lock()
	if s.ctx.Err() != nil {
		s.mediaMu.Unlock()
		return
	}
	s.mediaWG.Add(1)
	s.mediaMu.Unlock()
	go func() {
		defer s.mediaWG.Done()
		defer Recover("media retry")
		// Only rows that are due run, at start too: a backoff still holds, and
		// a lease left by a stopped process runs out within mediaLease. Each
		// pass reads a bounded batch.
		var lastPurge time.Time
		for {
			if time.Since(lastPurge) >= payloadPurgeEvery {
				s.purgeStalePayloads()
				lastPurge = time.Now()
			}
			s.resumeDue()
			wait := mediaPoll
			if next, err := s.store.NextDownloadDue(s.ctx); err == nil && next > 0 {
				wait = min(wait, max(time.Until(time.UnixMilli(next)), 100*time.Millisecond))
			}
			select {
			case <-s.ctx.Done():
				return
			case <-kick:
			case <-time.After(wait):
			}
		}
	}()
}

// KickMediaRetry makes the retry loop look for due downloads now.
func (s *Syncer) KickMediaRetry() {
	select {
	case s.ensureMediaSem() <- struct{}{}:
	default:
	}
}

// purgeStalePayloads clears the keys and URLs of downloads that failed or
// expired more than store.PayloadRetention ago.
func (s *Syncer) purgeStalePayloads() {
	n, err := s.store.ClearStalePayloads(s.ctx, time.Now().Add(-store.PayloadRetention).UnixMilli())
	if err != nil {
		s.logger.Warn().Err(err).Msg("live: old media download keys could not be cleared")
		return
	}
	if n > 0 {
		s.logger.Info().Int64("rows", n).Msg("live: cleared keys and links of old failed media downloads")
	}
}

// resumeDue starts up to mediaBatch pending downloads that are due now.
func (s *Syncer) resumeDue() {
	due, err := s.store.DueDownloads(s.ctx, time.Now().UnixMilli(), mediaBatch)
	if err != nil {
		s.logger.Warn().Err(err).Msg("live: pending media downloads could not be read")
		return
	}
	for _, d := range due {
		if s.mediaRunning(d.ChatID, d.MessageID) {
			continue
		}
		job, err := s.jobFromRow(d)
		if err != nil {
			s.failDownload(d.ChatID, d.MessageID, d.Version, store.DownloadFailed, err.Error(), 0)
			continue
		}
		if err = s.store.LeaseDownload(s.ctx, d.ChatID, d.MessageID, time.Now().Add(mediaLease).UnixMilli()); err != nil {
			s.logger.Warn().Err(err).Str("message_id", d.MessageID).Msg("live: media download state not saved")
		}
		s.enqueueMedia(d.ChatID, d.MessageID, job)
	}
}

// ensureMediaSem creates the download slots and the retry wake-up channel.
func (s *Syncer) ensureMediaSem() chan struct{} {
	s.mediaMu.Lock()
	defer s.mediaMu.Unlock()
	if s.mediaSem == nil {
		s.mediaSem = make(chan struct{}, mediaConcurrency)
	}
	if s.mediaKick == nil {
		s.mediaKick = make(chan struct{}, 1)
	}
	return s.mediaKick
}

func (s *Syncer) mediaRunning(chatID, messageID string) bool {
	s.mediaMu.Lock()
	defer s.mediaMu.Unlock()
	_, ok := s.mediaBusy[chatID+"\x00"+messageID]
	return ok
}

// enqueueMedia runs one download in the background, at most mediaConcurrency
// at once. A second request for a message that is already downloading is kept
// and run once when the first finishes, so a duplicate is not dropped when the
// first attempt fails.
func (s *Syncer) enqueueMedia(chatID, messageID string, job mediaJob) {
	if s == nil || job.load == nil || chatID == "" || messageID == "" || s.mediaDir == "" {
		return
	}
	s.ensureMediaSem()
	key := chatID + "\x00" + messageID
	s.mediaMu.Lock()
	if s.mediaBusy == nil {
		s.mediaBusy = map[string]struct{}{}
		s.mediaAgain = map[string]mediaJob{}
	}
	if _, running := s.mediaBusy[key]; running {
		s.mediaAgain[key] = job
		s.mediaMu.Unlock()
		s.logger.Debug().Str("chat_id", chatID).Str("message_id", messageID).Msg("live: media download already running")
		return
	}
	if s.ctx.Err() != nil {
		// Shutting down: WaitMedia may already be waiting, so no download is
		// added. A stored row stays pending for the next start.
		s.mediaMu.Unlock()
		return
	}
	s.mediaBusy[key] = struct{}{}
	sem := s.mediaSem
	s.mediaWG.Add(1)
	s.mediaMu.Unlock()

	go func() {
		// First defer, so it runs last: a queued rerun is added before this
		// goroutine is counted as finished.
		defer s.mediaWG.Done()
		defer Recover("media download")
		defer func() {
			s.mediaMu.Lock()
			delete(s.mediaBusy, key)
			again, ok := s.mediaAgain[key]
			delete(s.mediaAgain, key)
			s.mediaMu.Unlock()
			if ok {
				s.enqueueMedia(chatID, messageID, again)
			}
		}()
		// A stored encrypted download does not hold a slot while the socket
		// is down: it is put back without counting an attempt, so inbox
		// downloads keep both slots. Checked again once a slot is free.
		socketDown := func() bool {
			if !job.e2ee || !job.tracked || !s.mediaSocketDown() {
				return false
			}
			s.logger.Info().Str("chat_id", chatID).Str("message_id", messageID).Msg("live: media download waits for the encrypted socket")
			s.deferDownload(chatID, messageID)
			return true
		}
		if socketDown() {
			return
		}
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		case <-s.ctx.Done():
			return // the stored row stays pending for the next start
		}
		if socketDown() {
			return
		}
		if job.tracked && s.staleJob(chatID, messageID, job.version) {
			return
		}
		ctx, cancel := context.WithTimeout(s.ctx, mediaAttemptTimeout)
		defer cancel()
		files, err := job.load(ctx)
		nothingLeft := errors.Is(err, errNothingToFetch)
		if nothingLeft {
			err = nil
		}
		saved := 0
		var writeErr error
		if len(files) > 0 {
			saved, writeErr = s.storeMedia(chatID, messageID, files)
		}
		if writeErr != nil {
			// A file that could not be written is one more missing part.
			err = joinParts(err, writeErr)
		}
		if err == nil && saved == 0 && !nothingLeft {
			err = errNoFileSaved
		}
		if err != nil {
			if s.ctx.Err() != nil && job.tracked {
				return // shutting down: leave it pending, not counted
			}
			if errors.Is(err, ErrNotReady) && saved == 0 {
				// The socket was down for the whole attempt: not the file's
				// fault, so it is not counted either.
				s.logger.Info().Str("chat_id", chatID).Str("message_id", messageID).Msg("live: media download waits for the encrypted socket")
				if job.tracked {
					s.deferDownload(chatID, messageID)
				}
				return
			}
			s.logger.Warn().Str("reason", safeReason(err)).Int("saved", saved).Str("chat_id", chatID).Str("message_id", messageID).Msg("live: media download failed")
		}
		if job.tracked {
			s.recordAttempt(chatID, messageID, job.version, saved, err)
		}
	}()
}

// staleJob reports a tracked attempt that has nothing to do any more: its
// row is done, or files were added and an attempt for the newer version is
// queued. A row that cannot be read is not stale; the attempt runs.
func (s *Syncer) staleJob(chatID, messageID string, version int64) bool {
	d, err := s.store.Download(s.ctx, chatID, messageID)
	if err != nil {
		return false
	}
	return d.State == store.DownloadDone || d.Version != version
}

// deferDownload moves a pending download's next attempt without counting
// one.
func (s *Syncer) deferDownload(chatID, messageID string) {
	if err := s.store.LeaseDownload(s.ctx, chatID, messageID, time.Now().Add(mediaNotReadyWait).UnixMilli()); err != nil {
		s.logger.Warn().Err(err).Str("message_id", messageID).Msg("live: media download state not saved")
		return
	}
	s.KickMediaRetry()
}

// mediaSocketDown reports that the encrypted downloader says its socket is
// down. A downloader that cannot tell is taken as up.
func (s *Syncer) mediaSocketDown() bool {
	r, ok := s.media.(interface{ Ready() bool })
	return ok && !r.Ready()
}

// WaitMedia waits up to timeout for running downloads and the retry loop to
// finish writing, so the live lock is not released while one still writes.
// It reports whether they all finished. Call it after the syncer's context
// has ended: from then on no download is added.
func (s *Syncer) WaitMedia(timeout time.Duration) bool {
	if s == nil {
		return true
	}
	// Adds happen under mediaMu after a context check; taking the lock here
	// orders this Wait after any Add that saw the context still live.
	s.mediaMu.Lock()
	s.mediaMu.Unlock() //nolint:staticcheck // the empty critical section is the point
	done := make(chan struct{})
	go func() {
		s.mediaWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		s.logger.Warn().Msg("live: media downloads still running at shutdown")
		return false
	}
}

// recordAttempt stores the outcome of one tracked attempt of payload
// version. When files were added during the attempt, the row belongs to the
// attempt for the newer version and this outcome is not recorded.
func (s *Syncer) recordAttempt(chatID, messageID string, version int64, saved int, err error) {
	if err == nil {
		ok, ferr := s.store.FinishDownload(s.ctx, chatID, messageID, version)
		if ferr != nil {
			s.logger.Warn().Err(ferr).Str("message_id", messageID).Msg("live: media download state not saved")
		} else if !ok {
			s.logger.Debug().Str("chat_id", chatID).Str("message_id", messageID).Msg("live: media download gained files; a newer attempt finishes it")
		}
		return
	}
	attempts := 1
	if d, lookupErr := s.store.Download(s.ctx, chatID, messageID); lookupErr == nil {
		if d.State == store.DownloadDone || d.Version != version {
			return
		}
		attempts = d.Attempts + 1
	}
	reason := safeReason(err)
	if saved > 0 {
		reason = fmt.Sprintf("saved %d file(s); %s", saved, reason)
	}
	limit := s.retryAttempts
	if limit <= 0 {
		limit = defaultAttempts
	}
	state, next := store.DownloadPending, int64(0)
	switch final := mediaFinalState(err); {
	case final == store.DownloadExpired:
		state, reason = store.DownloadExpired, "media link expired: "+reason
	case final == store.DownloadFailed:
		state = store.DownloadFailed
	case attempts >= limit:
		state, reason = store.DownloadFailed, fmt.Sprintf("gave up after %d attempts: %s", attempts, reason)
	default:
		next = time.Now().Add(s.retryDelay(attempts)).UnixMilli()
	}
	s.failDownload(chatID, messageID, version, state, reason, next)
	if state == store.DownloadPending {
		s.KickMediaRetry() // recompute the wait for the new next attempt
	}
}

func (s *Syncer) failDownload(chatID, messageID string, version int64, state, reason string, next int64) {
	ok, err := s.store.FailDownload(s.ctx, chatID, messageID, version, state, reason, next)
	if err != nil {
		s.logger.Warn().Err(err).Str("message_id", messageID).Msg("live: media download state not saved")
		return
	}
	if !ok {
		return // done meanwhile, or files were added: a newer attempt owns it
	}
	s.logger.Info().Str("chat_id", chatID).Str("message_id", messageID).Str("state", state).Str("reason", reason).Msg("live: media download not finished")
}

// retryDelay is 30s, 2m, 8m, 32m, then an hour.
func (s *Syncer) retryDelay(attempts int) time.Duration {
	d := s.retryBase
	if d <= 0 {
		d = defaultRetryBase
	}
	for i := 1; i < attempts && d < maxRetryDelay; i++ {
		d *= 4
	}
	return min(d, maxRetryDelay)
}

var expiredStatus = regexp.MustCompile(`\b(403|404|410)\b`)

// partErrors holds one error per file of a message that failed. Error reads
// like errors.Join. The download queue classifies each part on its own, so
// one file that is gone does not finalise a sibling that only hit a network
// error.
type partErrors []error

func (p partErrors) Error() string {
	return errors.Join(p...).Error()
}

func (p partErrors) Unwrap() []error {
	return p
}

// joinParts is errors.Join for per-file errors: nil for none, else a
// partErrors.
func joinParts(errs ...error) error {
	var out partErrors
	for _, err := range errs {
		if err == nil {
			continue
		}
		var nested partErrors
		if errors.As(err, &nested) {
			out = append(out, nested...)
			continue
		}
		out = append(out, err)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// mediaFinalState is the state a failed attempt ends the download in:
// DownloadExpired or DownloadFailed when no retry can help, or "" to retry.
// A message with several files is final only when every file that is still
// missing failed for good; expired wins when one of them is expired.
func mediaFinalState(err error) string {
	var parts partErrors
	if !errors.As(err, &parts) {
		return partFinalState(err)
	}
	final := ""
	for _, part := range parts {
		switch partFinalState(part) {
		case "":
			return ""
		case store.DownloadExpired:
			final = store.DownloadExpired
		default:
			if final == "" {
				final = store.DownloadFailed
			}
		}
	}
	return final
}

func partFinalState(err error) string {
	switch {
	case mediaExpired(err):
		return store.DownloadExpired
	case mediaPermanent(err):
		return store.DownloadFailed
	}
	return ""
}

// mediaExpired is a 403, 404 or 410 from the media host: the signed link or
// the encrypted file is gone, and retrying will not bring it back.
func mediaExpired(err error) bool {
	if errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403) || errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410) {
		return true
	}
	msg := err.Error()
	return (strings.Contains(msg, "status code") || strings.Contains(msg, "returned")) && expiredStatus.MatchString(msg)
}

// permanentError marks a failure that no retry can fix.
type permanentError struct{ err error }

func (p permanentError) Error() string { return p.err.Error() }
func (p permanentError) Unwrap() error { return p.err }

// mediaPermanent is a file no retry can fetch: too large, no media, or one
// whose decrypted bytes do not match the message (a bad HMAC or plaintext
// hash: the keys are wrong, and the same bytes come back every time). A
// ciphertext hash mismatch is not permanent: whatsmeow takes it as a bad copy
// on one media host and tries the next, so a later attempt can still work.
func mediaPermanent(err error) bool {
	var marked permanentError
	if errors.As(err, &marked) {
		return true
	}
	if errors.Is(err, whatsmeow.ErrInvalidMediaHMAC) || errors.Is(err, whatsmeow.ErrInvalidMediaSHA256) {
		return true
	}
	msg := err.Error()
	for _, s := range []string{"no downloadable media", "not a media message", "larger than", "has no url", "has no transport", "has no content", "unreadable", "unknown type", errNoFileSaved.Error()} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

var urlPattern = regexp.MustCompile(`(?i)\bhttps?://\S+`)

// safeReason is an error message without URLs (they carry access tokens),
// cut to 300 characters, for logs and the stored reason.
func safeReason(err error) string {
	msg := strings.Join(strings.Fields(urlPattern.ReplaceAllString(err.Error(), "<url>")), " ")
	if r := []rune(msg); len(r) > 300 {
		msg = string(r[:300]) + "…"
	}
	return msg
}
