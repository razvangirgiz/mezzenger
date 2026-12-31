package live

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow/proto/waArmadilloApplication"
	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	waStore "go.mau.fi/whatsmeow/store"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

// TextSender is the encrypted client used to send text messages.
type TextSender interface {
	Ready() bool
	SendText(ctx context.Context, to, text string) (string, error)
	MarkRead(ctx context.Context, ids []string, ts int64, chatJID, senderJID string) error
}

// Syncer turns live encrypted events into archive rows and sends replies.
type Syncer struct {
	ctx    context.Context
	store  *store.Store
	meID   int64
	meName string
	sender TextSender
	groups GroupDirectory
	logger zerolog.Logger
	sendMu sync.Mutex

	groupMu     sync.RWMutex
	groupsByJID map[string]LiveGroup
	syncing     atomic.Bool

	media    MediaDownloader
	mediaDir string
	mediaSem chan struct{}
	fetcher  FileFetcher

	mediaMu    sync.Mutex
	mediaBusy  map[string]struct{}
	mediaAgain map[string]mediaJob
	mediaKick  chan struct{}
	mediaWG    sync.WaitGroup
	// retryBase and retryAttempts override the retry schedule (tests).
	retryBase     time.Duration
	retryAttempts int

	threadMu sync.Mutex
	threads  map[int64]threadInfo

	dialer Dialer

	// persistBackoff is the wait before each in-process retry of a message
	// that could not be stored; redialAfter is how long after the last retry
	// failed the socket is redialed so the server resends it. Tests shorten
	// both.
	persistBackoff []time.Duration
	redialAfter    time.Duration
	redialMu       sync.Mutex
	redialTimer    *time.Timer
	redialGap      time.Duration
	lastRedial     time.Time
	// lastFailure is when an event last could not be stored; the redial gap
	// resets only after redialQuietReset without one.
	lastFailure time.Time
	// eventsActive counts HandleEvent calls still running (WaitEvents).
	eventsActive  atomic.Int64
	connected     atomic.Bool
	expired       atomic.Bool
	wantReconnect atomic.Bool
	seenConnected atomic.Bool
	gaveUp        atomic.Bool
	sinceMu       sync.RWMutex
	since         time.Time

	reconnectMu       sync.Mutex
	reconnectCancel   context.CancelFunc
	reconnectCtx      context.Context
	reconnectInitial  time.Duration
	reconnectMax      time.Duration
	reconnectAttempts int

	status *StatusTracker

	undecryptable atomic.Int64

	profiles     ProfileDirectory
	naming       atomic.Bool
	profileMu    sync.Mutex
	profileCache map[int64]profileHit

	// announceFrom is the oldest message time (ms) that goes to the webhook
	// outbox. See AnnounceFrom.
	announceFrom atomic.Int64

	hookMu         sync.RWMutex
	onMediaSaved   func(chatID, messageID string)
	onMessageSaved func()
}

// SetMediaSavedHook registers a callback invoked whenever live media files are
// written to disk and recorded in the store.
func (s *Syncer) SetMediaSavedHook(fn func(chatID, messageID string)) {
	if s == nil {
		return
	}
	s.hookMu.Lock()
	s.onMediaSaved = fn
	s.hookMu.Unlock()
}

// SetMessageSavedHook registers a callback invoked after live messages are
// saved to the store (for example, to wake the background embedder).
func (s *Syncer) SetMessageSavedHook(fn func()) {
	if s == nil {
		return
	}
	s.hookMu.Lock()
	s.onMessageSaved = fn
	s.hookMu.Unlock()
}

func (s *Syncer) notifyMediaSaved(chatID, messageID string) {
	s.hookMu.RLock()
	fn := s.onMediaSaved
	s.hookMu.RUnlock()
	if fn != nil {
		fn(chatID, messageID)
	}
}

func (s *Syncer) notifyMessageSaved() {
	s.hookMu.RLock()
	fn := s.onMessageSaved
	s.hookMu.RUnlock()
	if fn != nil {
		fn()
	}
}

// AnnounceFrom sends messages new to the archive and written at ms or later
// to the webhook outbox. While the first inbox snapshot is stored it is the
// last time the previous live owner recorded data, so what arrived while
// serve was down is announced and older history is not; then it is 0.
func (s *Syncer) AnnounceFrom(ms int64) {
	if s != nil {
		s.announceFrom.Store(ms)
	}
}

// saveReceived stores messages that arrived from Messenger. A message new to
// the archive also goes to the webhook outbox, unless it predates
// AnnounceFrom.
func (s *Syncer) saveReceived(ctx context.Context, msgs []store.Message) error {
	from := s.announceFrom.Load()
	var err error
	historical := false
	for _, m := range msgs {
		if m.TS < from {
			historical = true
			break
		}
	}
	if historical {
		err = s.store.UpsertUnannouncedLiveMessages(ctx, msgs)
	} else {
		err = s.store.UpsertLiveMessages(ctx, msgs)
	}
	if err == nil && len(msgs) > 0 {
		s.notifyMessageSaved()
	}
	return err
}

// SetMedia enables attachment downloads. The directory is created on demand.
// A nil downloader still sets the directory, which inbox file downloads use.
func (s *Syncer) SetMedia(downloader MediaDownloader, dir string) {
	if s == nil {
		return
	}
	s.media = downloader
	s.mediaDir = dir
	if dir != "" {
		s.ensureMediaSem()
	}
}

// SetFetcher installs the HTTP reader used for Messenger inbox attachments.
// Nil disables those downloads. Encrypted-message downloads use SetMedia.
func (s *Syncer) SetFetcher(f FileFetcher) {
	if s == nil {
		return
	}
	s.fetcher = f
}

func NewSyncer(ctx context.Context, st *store.Store, meID int64, meName string, sender TextSender, groups GroupDirectory, logger zerolog.Logger) *Syncer {
	if ctx == nil {
		ctx = context.Background()
	}
	return &Syncer{
		ctx: ctx, store: st, meID: meID, meName: meName, sender: sender, groups: groups,
		logger: logger, groupsByJID: map[string]LiveGroup{},
	}
}

// Dialer redials the encrypted socket after it drops.
// Reconnect returns nil when the socket is already up.
type Dialer interface {
	Reconnect() error
}

// SetDialer installs the socket used to reconnect. Call it before events arrive.
// Without a dialer, a drop is recorded and left down.
func (s *Syncer) SetDialer(d Dialer) {
	if s == nil {
		return
	}
	s.dialer = d
}

// SetStatusTracker records connection and expiry events in live-status.json.
func (s *Syncer) SetStatusTracker(tracker *StatusTracker) {
	if s == nil {
		return
	}
	s.status = tracker
}

// Ready reports whether the encrypted socket can send.
func (s *Syncer) Ready() bool {
	return s != nil && !s.expired.Load() && s.sender != nil && s.sender.Ready()
}

// LiveStatus reports whether the encrypted session is up, whether it has
// expired, and when that state started.
func (s *Syncer) LiveStatus() (connected, expired bool, since time.Time) {
	if s == nil {
		return false, false, time.Time{}
	}
	s.sinceMu.RLock()
	since = s.since
	s.sinceMu.RUnlock()
	return s.connected.Load(), s.expired.Load(), since
}

// HandleEvent implements the whatsmeow event handler. An encrypted message
// (including a reaction, edit or revoke) whose write failed is not
// acknowledged: HandleEvent returns false, whatsmeow sends no receipt and
// keeps the decrypted message buffered (see enableDecryptedBuffer), and the
// socket is redialed shortly after so the server sends it again (it only
// resends on a new connection). A message is first retried a few times in
// process. Only a message that can never be stored (errBadEvent: no target,
// no sender) is acknowledged anyway, since a redelivery would fail the same
// way. A failed name update is logged and the message is still stored.
//
// Read receipts and group notifications (joined group, membership change)
// are different: whatsmeow acknowledges them before this handler runs
// (SynchronousAck is off) and ignores its result, so a failed write there is
// logged and the change is lost; returning false or redialing would not get
// it resent.
func (s *Syncer) HandleEvent(raw any) bool {
	s.eventsActive.Add(1)
	defer s.eventsActive.Add(-1)
	switch evt := raw.(type) {
	case *events.FBMessage:
		if !s.storeMessage(evt) {
			return false
		}
	case *events.UndecryptableMessage:
		s.noteUndecryptable(evt)
	case *events.Connected:
		s.markConnected()
		s.logger.Info().Msg("live: encrypted socket ready")
		s.startGroupSync()
	case *events.JoinedGroup:
		// Already acknowledged by whatsmeow: a failed write is only logged.
		if err := s.absorbJoinedGroup(evt); err != nil {
			s.logger.Warn().Err(err).Str("group", evt.JID.User).Msg("live: failed to store a joined group; already acknowledged, not resent")
		}
		s.startGroupSync()
	case *events.GroupInfo:
		// Already acknowledged by whatsmeow: a failed write is only logged.
		if err := s.applyMembershipEvent(evt); err != nil {
			s.logger.Warn().Err(err).Str("group", evt.JID.User).Msg("live: failed to apply a group membership change; already acknowledged, not resent")
		}
		s.startGroupSync()
	case *events.Disconnected:
		s.logger.Warn().Msg("live: encrypted socket disconnected")
		s.ScheduleReconnect()
	case events.PermanentDisconnect:
		if s.replaced(raw) {
			s.markReplaced()
			s.logger.Warn().Str("reason", replacedByAnother).Msg("live: stream replaced by another instance")
		} else {
			s.markExpired(evt.PermanentDisconnectDescription())
			s.logger.Warn().Str("reason", evt.PermanentDisconnectDescription()).Msg("live: session expired, not reconnecting")
		}
	case *events.Receipt:
		// Already acknowledged by whatsmeow: a failed write is only logged.
		if err := s.handleReceipt(evt); err != nil {
			s.logger.Warn().Err(err).Str("chat", evt.Chat.User).Msg("live: failed to apply a read receipt; already acknowledged, not resent")
		}
	}
	return true
}

// errBadEvent marks an event that can never be stored, such as a reaction
// without a target. It is acknowledged: a redelivery would fail the same way.
// Every other handling error is taken as a write that did not happen.
var errBadEvent = errors.New("event cannot be stored")

func badEvent(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errBadEvent, fmt.Sprintf(format, args...))
}

// notStored reports whether an event that failed with err must not be
// acknowledged, and if so schedules the redial that gets it resent.
func (s *Syncer) notStored(err error) bool {
	if err == nil || errors.Is(err, errBadEvent) {
		return false
	}
	s.scheduleRedial()
	return true
}

// WaitEvents waits up to timeout for event handlers that are still running
// to return, so their writes finish before the syncer's context ends. Call it
// after the encrypted socket is disconnected. It reports whether they did.
func (s *Syncer) WaitEvents(timeout time.Duration) bool {
	if s == nil {
		return true
	}
	deadline := time.Now().Add(timeout)
	for s.eventsActive.Load() > 0 {
		if time.Now().After(deadline) {
			s.logger.Warn().Msg("live: event handlers still running at shutdown")
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}

// noteUndecryptable logs an encrypted message this device could not read. A
// group message fails this way when its sender key never reached us. Before,
// such messages vanished without a trace.
func (s *Syncer) noteUndecryptable(evt *events.UndecryptableMessage) {
	if evt == nil {
		return
	}
	n := s.undecryptable.Add(1)
	if !undecryptableLogged(n) {
		return
	}
	s.logger.Warn().
		Str("chat", evt.Info.Chat.String()).
		Str("sender", evt.Info.Sender.String()).
		Str("message_id", string(evt.Info.ID)).
		Bool("group", evt.Info.IsGroup).
		Bool("unavailable", evt.IsUnavailable).
		Str("fail_mode", string(evt.DecryptFailMode)).
		Int64("total", n).
		Msg("live: encrypted message could not be decrypted")
}

// undecryptableLogged keeps a group with a missing sender key from flooding
// stderr: the first five failures are logged, then every 50th with the total.
func undecryptableLogged(n int64) bool {
	return n <= 5 || n%50 == 0
}

// Undecryptable counts the encrypted messages this process could not read.
func (s *Syncer) Undecryptable() int64 {
	if s == nil {
		return 0
	}
	return s.undecryptable.Load()
}

const (
	reconnectInitialDelay  = time.Second
	reconnectMaxDelay      = 30 * time.Second
	replacedReconnectLimit = 3
)

func (s *Syncer) setSince(t time.Time) {
	s.sinceMu.Lock()
	s.since = t
	s.sinceMu.Unlock()
}

func (s *Syncer) markConnected() {
	s.seenConnected.Store(true)
	s.gaveUp.Store(false)
	s.expired.Store(false)
	s.wantReconnect.Store(false)
	if !s.connected.Swap(true) {
		s.setSince(time.Now())
	}
	s.setReconnectLimit(0)
	s.stopReconnect()
	s.noteStatus(StatusConnected, "")
	s.StartContactSync()
}

func (s *Syncer) markDisconnected() {
	if s.expired.Load() {
		return
	}
	wasUp := s.connected.Swap(false)
	if wasUp || s.sinceIsZero() {
		s.setSince(time.Now())
	}
	s.wantReconnect.Store(true)
	s.noteStatus(StatusDisconnected, "socket disconnected")
}

func (s *Syncer) sinceIsZero() bool {
	s.sinceMu.RLock()
	defer s.sinceMu.RUnlock()
	return s.since.IsZero()
}

func (s *Syncer) markExpired(detail string) {
	s.connected.Store(false)
	s.wantReconnect.Store(false)
	if !s.expired.Swap(true) {
		s.setSince(time.Now())
	}
	s.stopReconnect()
	if detail == "" {
		detail = "session expired"
	}
	s.noteStatus(StatusExpired, detail)
}

// replaced is a stream Facebook handed to another client. StreamReplaced is
// that event. A 401 LoggedOut after this process already had a socket is the
// same handover. A logout before the first connect stays expired.
func (s *Syncer) replaced(raw any) bool {
	switch evt := raw.(type) {
	case *events.StreamReplaced:
		return true
	case *events.LoggedOut:
		return ReplacementLogout(evt, s.seenConnected.Load())
	default:
		return false
	}
}

// markReplaced records the handover and dials a few more times. It does not
// stick the way expiry does, so a later connect can clear it. Once the bound
// is used up, further replacement events do not start another loop.
func (s *Syncer) markReplaced() {
	if s == nil || s.expired.Load() || s.gaveUp.Load() {
		return
	}
	s.connected.Store(false)
	s.wantReconnect.Store(true)
	s.setSince(time.Now())
	s.setReconnectLimit(replacedReconnectLimit)
	s.noteStatus(StatusDisconnected, replacedByAnother)
	s.startReconnect()
}

func (s *Syncer) setReconnectLimit(n int) {
	s.reconnectMu.Lock()
	s.reconnectAttempts = n
	s.reconnectMu.Unlock()
}

func (s *Syncer) pastReconnectLimit(attempts int) bool {
	s.reconnectMu.Lock()
	limit := s.reconnectAttempts
	s.reconnectMu.Unlock()
	return limit > 0 && attempts >= limit
}

func (s *Syncer) noteStatus(state, detail string) {
	if s.status != nil {
		s.status.Set(state, detail)
	}
}

// ScheduleReconnect records a down socket and starts the backoff loop.
// A loop that is already running is left alone. An expired session does not restart.
// A stream that was handed to another instance keeps its bounded loop. A plain
// disconnect must not wipe that detail or start an unlimited redial.
func (s *Syncer) ScheduleReconnect() {
	if s.gaveUp.Load() || s.reconnectLimited() {
		s.connected.Store(false)
		return
	}
	s.markDisconnected()
	s.startReconnect()
}

func (s *Syncer) reconnectLimited() bool {
	s.reconnectMu.Lock()
	defer s.reconnectMu.Unlock()
	return s.reconnectAttempts > 0
}

func (s *Syncer) startReconnect() {
	s.reconnectMu.Lock()
	defer s.reconnectMu.Unlock()
	if s.dialer == nil || s.expired.Load() || !s.wantReconnect.Load() {
		return
	}
	if s.reconnectCancel != nil {
		return
	}
	s.launchReconnectLocked()
}

func (s *Syncer) launchReconnectLocked() {
	ctx, cancel := context.WithCancel(s.ctx)
	s.reconnectCtx = ctx
	s.reconnectCancel = cancel
	go s.reconnectLoop(ctx)
}

func (s *Syncer) stopReconnect() {
	s.reconnectMu.Lock()
	cancel := s.reconnectCancel
	s.reconnectCancel = nil
	s.reconnectCtx = nil
	s.reconnectMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *Syncer) finishReconnect(ctx context.Context) {
	s.reconnectMu.Lock()
	defer s.reconnectMu.Unlock()
	if s.reconnectCtx != ctx {
		return
	}
	s.reconnectCancel = nil
	s.reconnectCtx = nil
	up := s.sender != nil && s.sender.Ready()
	if s.wantReconnect.Load() && !s.expired.Load() && s.ctx.Err() == nil && s.dialer != nil && !up {
		s.launchReconnectLocked()
	}
}

func (s *Syncer) initialReconnectDelay() time.Duration {
	if s.reconnectInitial > 0 {
		return s.reconnectInitial
	}
	return reconnectInitialDelay
}

func (s *Syncer) maxReconnectDelay() time.Duration {
	if s.reconnectMax > 0 {
		return s.reconnectMax
	}
	return reconnectMaxDelay
}

func (s *Syncer) reconnectLoop(ctx context.Context) {
	defer s.finishReconnect(ctx)
	defer Recover("reconnect")
	if s.dialer == nil {
		return
	}
	delay := s.initialReconnectDelay()
	maxDelay := s.maxReconnectDelay()
	attempts := 0
	for {
		if !wait(ctx, delay) {
			return
		}
		if ctx.Err() != nil || s.expired.Load() || !s.wantReconnect.Load() {
			return
		}
		if s.sender != nil && s.sender.Ready() {
			return
		}
		err := s.dialer.Reconnect()
		attempts++
		if ctx.Err() != nil || s.expired.Load() || !s.wantReconnect.Load() {
			return
		}
		limited := s.pastReconnectLimit(attempts)
		if err == nil {
			s.logger.Info().Msg("live: reconnect dialed")
			if s.sender != nil && s.sender.Ready() {
				return
			}
		} else if errors.Is(err, waStore.ErrDeviceDeleted) {
			s.logger.Warn().Err(err).Msg("live: encrypted device was removed")
			s.markExpired(err.Error())
			return
		} else if !limited {
			s.logger.Warn().Err(err).Dur("next", nextDelay(delay, maxDelay)).Msg("live: reconnect failed")
		}
		if limited {
			s.gaveUp.Store(true)
			s.wantReconnect.Store(false)
			s.logger.Warn().Int("attempts", attempts).Msg("live: stopped reconnecting after the stream was replaced")
			return
		}
		delay = nextDelay(delay, maxDelay)
	}
}

func nextDelay(current, max time.Duration) time.Duration {
	next := current * 2
	if next <= 0 || next > max {
		return max
	}
	return next
}

func wait(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// Redialer drops a socket that is up and dials it again. The server resends
// unacknowledged messages only on a new connection.
type Redialer interface {
	ForceRedial()
}

var defaultPersistBackoff = []time.Duration{100 * time.Millisecond, 400 * time.Millisecond, 1500 * time.Millisecond}

const (
	// defaultRedialAfter is how long after a message could not be stored the
	// socket is redialed, so the server resends it soon instead of at the next
	// natural reconnect, which can be hours away.
	defaultRedialAfter = 5 * time.Second
	// minRedialGap and maxRedialGap bound how often a store that keeps failing
	// redials: the gap doubles from one redial to the next and resets once
	// no event has failed for redialQuietReset.
	minRedialGap = time.Minute
	maxRedialGap = 30 * time.Minute
	// redialQuietReset is longer than maxRedialGap: a message that fails on
	// every resend fails again just over maxRedialGap after the previous
	// failure, and that must not count as a quiet period.
	redialQuietReset = 2 * maxRedialGap
)

// storeMessage stores one encrypted message (or reaction, edit, revoke) and
// reports whether it may be acknowledged. A write failure (for example
// SQLITE_BUSY) is retried a few times with a short backoff first; if it still
// fails, a redial is scheduled so the unacknowledged event comes back soon.
// Any error other than errBadEvent counts as a failed write, so a write
// path that forgets to mark its error is still not acknowledged.
func (s *Syncer) storeMessage(evt *events.FBMessage) bool {
	backoff := s.persistBackoff
	if backoff == nil {
		backoff = defaultPersistBackoff
	}
	err := s.handleMessage(evt)
	for i := 0; err != nil && !errors.Is(err, errBadEvent) && i < len(backoff); i++ {
		if !wait(s.ctx, backoff[i]) {
			break
		}
		err = s.handleMessage(evt)
	}
	if err == nil {
		return true
	}
	s.logger.Warn().Err(err).Msg("live: failed to store an encrypted message")
	return !s.notStored(err)
}

// scheduleRedial redials the encrypted socket a little later, once, so the
// server resends the events that were not acknowledged. Further failures
// before it fires share the same redial. The gap between redials doubles
// while failures keep coming, even when other events are stored in between,
// and resets only after redialQuietReset without a failure: one event that
// keeps failing must not redial the socket every few seconds.
func (s *Syncer) scheduleRedial() {
	r, ok := s.dialer.(Redialer)
	if !ok || s.ctx.Err() != nil {
		return
	}
	s.redialMu.Lock()
	defer s.redialMu.Unlock()
	now := time.Now()
	if !s.lastFailure.IsZero() && now.Sub(s.lastFailure) >= redialQuietReset {
		s.redialGap = 0
	}
	s.lastFailure = now
	if s.redialTimer != nil {
		return
	}
	delay := s.redialAfter
	if delay <= 0 {
		delay = defaultRedialAfter
	}
	if !s.lastRedial.IsZero() {
		delay = max(delay, time.Until(s.lastRedial.Add(s.redialGap)))
	}
	s.redialTimer = time.AfterFunc(delay, func() {
		defer Recover("redial")
		s.redialMu.Lock()
		s.redialTimer = nil
		s.lastRedial = time.Now()
		s.redialGap = min(max(2*s.redialGap, minRedialGap), maxRedialGap)
		s.redialMu.Unlock()
		if s.ctx.Err() != nil || s.expired.Load() {
			return
		}
		s.logger.Warn().Msg("live: redialing so the server resends messages that could not be stored")
		r.ForceRedial()
	})
}

func (s *Syncer) handleMessage(evt *events.FBMessage) error {
	if handled, err := s.handleApplicationEvent(evt); handled {
		return err
	}
	info := evt.Info
	if info.IsGroup || info.Chat.Server == waTypes.GroupServer {
		return s.handleGroupMessage(evt)
	}
	fromMe := info.IsFromMe
	chatUser := jidUser(info.Chat)
	senderUser := jidUser(info.Sender)
	otherID := senderUser
	if fromMe {
		otherID = chatUser
	}
	if otherID == 0 || otherID == s.meID {
		otherID = chatUser
	}
	if otherID == 0 {
		return badEvent("message %s has no user id", info.ID)
	}
	ts := info.Timestamp.UnixMilli()
	if ts <= 0 {
		ts = time.Now().UnixMilli()
	}

	senderID := otherID
	if fromMe {
		senderID = s.meID
	}
	name := s.resolveDisplayName(s.ctx, otherID, info.PushName, fromMe)
	// Names are refreshed by every later message, so a failed write here is
	// logged and the message is still stored.
	if err := s.saveContactName(s.ctx, otherID, name); err != nil {
		s.logger.Warn().Err(err).Msg("live: failed to save sender name")
	}
	if s.meName != "" {
		if err := s.store.UpsertContact(s.ctx, contactID(s.meID), s.meName); err != nil {
			s.logger.Warn().Err(err).Msg("live: failed to save own name")
		}
	}

	chatID, created, err := s.resolveChat(otherID, name, ts)
	if err != nil {
		return fmt.Errorf("%w: %w", errNotPersisted, err)
	}
	if !created {
		if err = s.store.TouchChat(s.ctx, chatID, ts); err != nil {
			return fmt.Errorf("touch chat: %w: %w", errNotPersisted, err)
		}
	}

	text, kind := extractMessage(evt)
	if text == "" && kind == "text" {
		kind = "other"
	}
	msgID := string(info.ID)
	if msgID == "" {
		msgID = fmt.Sprintf("live-%d-%d", ts, otherID)
	}
	if err = s.saveReceived(s.ctx, []store.Message{{
		ChatID:   chatID,
		ID:       msgID,
		SenderID: contactID(senderID),
		FromMe:   fromMe,
		TS:       ts,
		Text:     text,
		Kind:     kind,
	}}); err != nil {
		return fmt.Errorf("save message: %w: %w", errNotPersisted, err)
	}
	s.status.RecordSync()
	s.autoExtract(s.ctx, chatID, msgID)
	if kind == "media" {
		if err = s.queueMedia(evt, chatID, msgID); err != nil {
			return err
		}
	}
	s.logger.Info().
		Str("chat_id", chatID).
		Str("message_id", msgID).
		Bool("from_me", fromMe).
		Str("kind", kind).
		Msg("live: message stored")
	return nil
}

func (s *Syncer) resolveChat(otherID int64, name string, ts int64) (chatID string, created bool, err error) {
	label := realDisplayName(otherID, name)
	if label == "" && otherID != 0 {
		label = strconv.FormatInt(otherID, 10)
	}
	chat, err := s.store.ChatByThreadKey(s.ctx, otherID)
	if err == nil {
		// Names are refreshed by later messages; a failed write must not
		// keep the message from being stored.
		if err = s.store.UpsertContact(s.ctx, contactID(otherID), label); err != nil {
			s.logger.Warn().Err(err).Msg("live: failed to save contact name")
		}
		if err = s.store.ImproveChatName(s.ctx, chat.ID, label); err != nil {
			s.logger.Warn().Err(err).Msg("live: failed to update chat name")
		}
		return chat.ID, false, nil
	}
	if !isNotFound(err) {
		return "", false, fmt.Errorf("look up thread: %w", err)
	}
	displayName := label
	if displayName == "" {
		displayName = strconv.FormatInt(otherID, 10)
	}
	chatID = fmt.Sprintf("fb:live:%d", otherID)
	if err = s.store.UpsertChat(s.ctx, store.Chat{
		ID:           chatID,
		FBThreadKey:  otherID,
		Kind:         "individual",
		Name:         displayName,
		LastActivity: ts,
		LastRead:     0,
	}); err != nil {
		var conflict *store.LinkConflictError
		if errors.As(err, &conflict) && conflict.OwnerID != "" {
			return conflict.OwnerID, false, nil
		}
		return "", false, fmt.Errorf("create live chat: %w", err)
	}
	if err = s.store.UpsertContact(s.ctx, contactID(otherID), displayName); err != nil {
		s.logger.Warn().Err(err).Msg("live: failed to save contact name")
	}
	participants := []store.Contact{{ID: contactID(otherID), Name: displayName, Kind: "contact"}}
	if s.meName != "" {
		participants = append(participants, store.Contact{ID: contactID(s.meID), Name: s.meName, Kind: "contact"})
	}
	if err = s.store.UpsertParticipants(s.ctx, chatID, participants); err != nil {
		return "", false, fmt.Errorf("save participants: %w", err)
	}
	s.logger.Info().Str("chat_id", chatID).Int64("user_id", otherID).Msg("live: created a live chat")
	return chatID, true, nil
}

// MarkRead reports whether at least one receipt went out. A later group
// participant can fail after earlier receipts have already been sent.
func (s *Syncer) MarkRead(ctx context.Context, chatID string, until int64) (bool, error) {
	if until <= 0 {
		return false, nil
	}
	to, err := s.liveAddress(ctx, chatID, nil)
	if err != nil {
		return false, err
	}
	inbound, err := s.store.InboundMessages(ctx, chatID, until, 100)
	if err != nil {
		return false, fmt.Errorf("read inbound messages: %w", err)
	}

	// A receipt has one participant. Batch in newest-first order and
	// validate every group author before sending anything.
	group := strings.HasSuffix(to, "@"+waTypes.GroupServer)
	bySender := make(map[string][]string)
	var senders []string
	for _, message := range inbound {
		// Export IDs can contain names. Neither those nor inbox IDs
		// belong on the encrypted socket, even after a confirmed link.
		if !store.LiveMessageID(message.ID) {
			continue
		}
		sender := to
		if group {
			sender = jidFromContact(s.store.CanonicalContactID(message.SenderID))
			if sender == "" || sender == s.meJID() {
				return false, errors.New("cannot identify the sender of an incoming group message")
			}
		}
		if len(bySender[sender]) == 0 {
			senders = append(senders, sender)
		}
		bySender[sender] = append(bySender[sender], message.ID)
	}
	for i, sender := range senders {
		if err := s.sender.MarkRead(ctx, bySender[sender], until, to, sender); err != nil {
			return i > 0, err
		}
	}
	return len(senders) > 0, nil
}

func jidFromContact(id string) string {
	user := strings.TrimPrefix(id, "fbp:")
	n, err := strconv.ParseInt(user, 10, 64)
	if err != nil || n <= 0 || contactID(n) != id {
		return ""
	}
	return waTypes.NewJID(user, waTypes.MessengerServer).String()
}

// Send delivers a text message to a chat that is linked to a live user id.
func (s *Syncer) Send(ctx context.Context, chatID, text string) (string, error) {
	return s.send(ctx, chatID, strings.TrimSpace(text), nil)
}

// SendApproved verifies the archived identity and address immediately before
// sending. A reassociated chat requires a new approval.
func (s *Syncer) SendApproved(ctx context.Context, recipient store.ReplyRecipient, text string) (string, error) {
	return s.send(ctx, recipient.ChatID, text, &recipient)
}

func (s *Syncer) send(ctx context.Context, chatID, text string, approved *store.ReplyRecipient) (string, error) {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	to, err := s.sendAddress(ctx, chatID, text, approved)
	if err != nil {
		return "", fmt.Errorf("%w: %w", store.ErrReplyNotSent, err)
	}
	id, err := s.sender.SendText(ctx, to, text)
	if err != nil {
		return "", err
	}
	if id == "" {
		id = fmt.Sprintf("live-out-%d", time.Now().UnixMilli())
	}
	ts := time.Now().UnixMilli()
	if s.meName != "" {
		_ = s.store.UpsertContact(ctx, contactID(s.meID), s.meName)
	}
	if err = s.store.UpsertSentByTool(ctx, []store.Message{{
		ChatID:   chatID,
		ID:       id,
		SenderID: contactID(s.meID),
		FromMe:   true,
		TS:       ts,
		Text:     text,
		Kind:     "text",
	}}); err != nil {
		s.logger.Warn().Err(err).Msg("live: message was sent but not stored")
	}
	_ = s.store.TouchChat(ctx, chatID, ts)
	return id, nil
}

func (s *Syncer) sendAddress(ctx context.Context, chatID, text string, approved *store.ReplyRecipient) (string, error) {
	if text == "" {
		return "", fmt.Errorf("message is empty")
	}
	if s.sender == nil {
		return "", fmt.Errorf("live Messenger is not configured")
	}
	if s.expired.Load() {
		return "", fmt.Errorf("live Messenger session expired; run `mezzenger login`")
	}
	if !s.sender.Ready() {
		return "", fmt.Errorf("live Messenger is not connected")
	}
	chat, err := s.store.Chat(ctx, chatID)
	if err != nil {
		return "", err
	}
	recipient := chat.ReplyRecipient()
	if approved != nil && recipient != *approved {
		return "", fmt.Errorf("the recipient changed; reopen the draft and approve it again")
	}
	if !recipient.Linked() {
		if chat.Kind == "group" {
			return "", fmt.Errorf("group %q is not linked to a live group yet; wait for the group sync or receive a message from it, then confirm the archive/live pair with link_chat", chatID)
		}
		return "", fmt.Errorf("chat %q is not linked to a live thread yet; receive a message from it first, then confirm the archive/live pair with link_chat", chatID)
	}
	if err = checkLiveLinkTrust(chat); err != nil {
		return "", err
	}
	if recipient.LiveJID == "" {
		return waTypes.NewJID(strconv.FormatInt(recipient.ThreadKey, 10), waTypes.MessengerServer).String(), nil
	}
	jid, err := waTypes.ParseJID(recipient.LiveJID)
	if err != nil {
		return "", fmt.Errorf("invalid live address for chat %q: %w", chatID, err)
	}
	expectedServer := waTypes.MessengerServer
	if chat.Kind == "group" {
		expectedServer = waTypes.GroupServer
	}
	if jid.User == "" || jid.Server != expectedServer {
		return "", fmt.Errorf("the live address does not match the conversation type for chat %q", chatID)
	}
	return jid.String(), nil
}

// checkLiveLinkTrust refuses outbound actions on a live association that
// was not explicitly confirmed by the owner. Live chats are authoritative;
// imported chats are not, because their old automatic matches used only names.
func checkLiveLinkTrust(chat *store.Chat) error {
	if !store.HasLiveChatID(chat.ID) && !chat.LinkConfirmed {
		return fmt.Errorf("chat %q has an unconfirmed live association; confirm the exact live destination before writing to it", chat.ID)
	}
	return nil
}

func (s *Syncer) handleApplicationEvent(evt *events.FBMessage) (bool, error) {
	ca := evt.GetConsumerApplication()
	if ca == nil {
		return false, nil
	}
	payload := ca.GetPayload()
	if app := payload.GetApplicationData(); app != nil && app.GetRevoke() != nil {
		return true, s.handleRevoke(evt, app.GetRevoke().GetKey().GetID())
	}
	content := payload.GetContent()
	if content == nil {
		return false, nil
	}
	switch c := content.GetContent().(type) {
	case *waConsumerApplication.ConsumerApplication_Content_ReactionMessage:
		return true, s.handleReaction(evt, c.ReactionMessage)
	case *waConsumerApplication.ConsumerApplication_Content_EditMessage:
		return true, s.handleEdit(evt, c.EditMessage)
	}
	return false, nil
}

// eventTargetChat follows the exact message id when an upgrade split old live
// history into an archive chat and later revisions arrive on the replacement
// live chat. Ambiguous or unknown ids stay on the event's own chat.
func (s *Syncer) eventTargetChat(chatID, target string) string {
	if target == "" {
		return chatID
	}
	if _, err := s.store.Message(s.ctx, chatID, target); err == nil {
		return chatID
	}
	if actual, err := s.store.ChatIDForMessage(s.ctx, target); err == nil {
		return actual
	}
	return chatID
}

// reactionTargetChat follows a reaction into stranded archive history only
// when the reactor is already visible in that conversation. A message id alone
// is not authorization to write into another thread.
func (s *Syncer) reactionTargetChat(chatID, target string, sender int64, fromMe bool) string {
	actual := s.eventTargetChat(chatID, target)
	if actual == chatID || fromMe {
		return actual
	}
	if sender == 0 {
		return chatID
	}
	member, err := s.store.ChatHasContact(s.ctx, actual, contactID(sender))
	if err != nil || !member {
		return chatID
	}
	return actual
}

// revisionTargetChat is eventTargetChat narrowed to a message written by the
// same sender as the edit or revoke event. The fallback exists for live
// history stranded in an archive chat, not for changing an unrelated message
// whose id someone guesses.
func (s *Syncer) revisionTargetChat(chatID, target string, sender int64) string {
	actual := s.eventTargetChat(chatID, target)
	if actual == chatID || sender == 0 {
		return actual
	}
	msg, err := s.store.Message(s.ctx, actual, target)
	if err != nil {
		return chatID
	}
	if s.store.CanonicalContactID(msg.SenderID) != s.store.CanonicalContactID(contactID(sender)) {
		return chatID
	}
	return actual
}

func (s *Syncer) handleReaction(evt *events.FBMessage, reaction *waConsumerApplication.ConsumerApplication_ReactionMessage) error {
	target := reaction.GetKey().GetID()
	if target == "" {
		return badEvent("reaction has no target message")
	}
	chatID, err := s.chatForEvent(evt)
	if err != nil {
		return err
	}
	sender := jidUser(evt.Info.Sender)
	if evt.Info.IsFromMe {
		sender = s.meID
	}
	if sender == 0 {
		return badEvent("reaction has no sender")
	}
	chatID = s.reactionTargetChat(chatID, target, sender, evt.Info.IsFromMe)
	if !evt.Info.IsFromMe {
		name := s.resolveDisplayName(s.ctx, sender, evt.Info.PushName, false)
		if err = s.saveContactName(s.ctx, sender, name); err != nil {
			return fmt.Errorf("save reaction sender: %w", err)
		}
	}
	ts := evt.Info.Timestamp.UnixMilli()
	if ts <= 0 {
		ts = time.Now().UnixMilli()
	}
	if reaction.GetText() == "" {
		if err = s.store.DeleteReaction(s.ctx, chatID, target, contactID(sender), ts); err != nil {
			return fmt.Errorf("delete reaction: %w", err)
		}
		s.logger.Info().Str("chat_id", chatID).Str("message_id", target).Msg("live: reaction removed")
		return nil
	}
	if err = s.store.UpsertReaction(s.ctx, store.Reaction{
		ChatID: chatID, MessageID: target, SenderID: contactID(sender), Emoji: reaction.GetText(), TS: ts,
	}); err != nil {
		return fmt.Errorf("save reaction: %w", err)
	}
	s.logger.Info().Str("chat_id", chatID).Str("message_id", target).Msg("live: reaction stored")
	return nil
}

func (s *Syncer) handleEdit(evt *events.FBMessage, edit *waConsumerApplication.ConsumerApplication_EditMessage) error {
	target := edit.GetKey().GetID()
	if target == "" {
		return badEvent("edit has no target message")
	}
	chatID, err := s.chatForEvent(evt)
	if err != nil {
		return err
	}
	sender := jidUser(evt.Info.Sender)
	if evt.Info.IsFromMe {
		sender = s.meID
	}
	chatID = s.revisionTargetChat(chatID, target, sender)
	ts := edit.GetTimestampMS()
	if ts <= 0 {
		ts = evt.Info.Timestamp.UnixMilli()
	}
	text := edit.GetMessage().GetText()
	if err = s.store.EditMessage(s.ctx, chatID, target, text, ts); err != nil {
		if isNotFound(err) {
			s.logger.Warn().Str("chat_id", chatID).Str("message_id", target).Msg("live: edit for an unknown message")
			return nil
		}
		return fmt.Errorf("apply edit: %w", err)
	}
	s.logger.Info().Str("chat_id", chatID).Str("message_id", target).Msg("live: edit applied")
	return nil
}

func (s *Syncer) handleRevoke(evt *events.FBMessage, target string) error {
	if target == "" {
		return badEvent("revoke has no target message")
	}
	chatID, err := s.chatForEvent(evt)
	if err != nil {
		return err
	}
	sender := jidUser(evt.Info.Sender)
	if evt.Info.IsFromMe {
		sender = s.meID
	}
	chatID = s.revisionTargetChat(chatID, target, sender)
	ts := evt.Info.Timestamp.UnixMilli()
	if ts <= 0 {
		ts = time.Now().UnixMilli()
	}
	if err = s.store.UnsendMessage(s.ctx, chatID, target, ts); err != nil {
		if isNotFound(err) {
			s.logger.Warn().Str("chat_id", chatID).Str("message_id", target).Msg("live: revoke for an unknown message")
			return nil
		}
		return fmt.Errorf("apply revoke: %w", err)
	}
	s.logger.Info().Str("chat_id", chatID).Str("message_id", target).Msg("live: message revoked")
	return nil
}

func (s *Syncer) chatForEvent(evt *events.FBMessage) (string, error) {
	info := evt.Info
	ts := info.Timestamp.UnixMilli()
	if ts <= 0 {
		ts = time.Now().UnixMilli()
	}
	if info.IsGroup || info.Chat.Server == waTypes.GroupServer {
		groupJID := info.Chat.String()
		if groupJID == "" {
			return "", badEvent("event has no group jid")
		}
		group, haveRoster := s.refreshGroup(groupJID)
		chatID, _, err := s.ensureGroupChat(group, ts)
		if err == nil && haveRoster {
			if saveErr := s.persistRoster(s.ctx, chatID, group); saveErr != nil {
				s.logger.Warn().Err(saveErr).Str("jid", groupJID).Msg("live: failed to store group members")
			}
		}
		return chatID, err
	}
	chatUser := jidUser(info.Chat)
	senderUser := jidUser(info.Sender)
	otherID := senderUser
	if info.IsFromMe {
		otherID = chatUser
	}
	if otherID == 0 || otherID == s.meID {
		otherID = chatUser
	}
	if otherID == 0 {
		return "", badEvent("event %s has no user id", info.ID)
	}
	name := s.resolveDisplayName(s.ctx, otherID, info.PushName, info.IsFromMe)
	if err := s.saveContactName(s.ctx, otherID, name); err != nil {
		return "", err
	}
	chatID, _, err := s.resolveChat(otherID, name, ts)
	return chatID, err
}

func (s *Syncer) handleReceipt(evt *events.Receipt) error {
	if evt.Type != waTypes.ReceiptTypeRead && evt.Type != waTypes.ReceiptTypeReadSelf {
		return nil
	}
	if evt.Type == waTypes.ReceiptTypeRead && !evt.IsFromMe && jidUser(evt.Sender) != s.meID {
		// A receipt from someone else says they read a message of ours. It is not
		// our own read state and must not advance last_read.
		return nil
	}
	ts := evt.Timestamp.UnixMilli()
	if ts <= 0 {
		return nil
	}
	var chatID string
	if evt.Chat.Server == waTypes.GroupServer || evt.IsGroup {
		chat, err := s.store.ChatByLiveJID(s.ctx, evt.Chat.String())
		switch {
		case err == nil:
			chatID = chat.ID
		case !isNotFound(err):
			return fmt.Errorf("look up receipt chat: %w", err)
		}
	} else {
		for _, candidate := range []int64{jidUser(evt.Chat), jidUser(evt.Sender)} {
			if candidate == 0 {
				continue
			}
			chat, err := s.store.ChatByThreadKey(s.ctx, candidate)
			if err == nil {
				chatID = chat.ID
				break
			}
			if !isNotFound(err) {
				return fmt.Errorf("look up receipt chat: %w", err)
			}
		}
	}
	if chatID == "" {
		return nil
	}
	if err := s.store.MarkRead(s.ctx, chatID, ts); err != nil {
		return fmt.Errorf("mark read from receipt: %w", err)
	}
	s.logger.Info().Str("chat_id", chatID).Msg("live: read receipt applied")
	return nil
}

func (s *Syncer) handleGroupMessage(evt *events.FBMessage) error {
	info := evt.Info
	groupJID := info.Chat.String()
	if groupJID == "" {
		return badEvent("group message %s has no group jid", info.ID)
	}
	fromMe := info.IsFromMe
	senderUser := jidUser(info.Sender)
	if senderUser == 0 {
		senderUser = s.meID
	}
	ts := info.Timestamp.UnixMilli()
	if ts <= 0 {
		ts = time.Now().UnixMilli()
	}
	pushName := ""
	if !fromMe && senderUser != 0 {
		pushName = s.resolveDisplayName(s.ctx, senderUser, info.PushName, false)
		if err := s.saveContactName(s.ctx, senderUser, pushName); err != nil {
			s.logger.Warn().Err(err).Msg("live: failed to save sender name")
		}
		if realDisplayName(senderUser, pushName) == "" && pushName != "" {
			if err := s.store.UpsertContact(s.ctx, contactID(senderUser), pushName); err != nil {
				s.logger.Warn().Err(err).Msg("live: failed to save sender name")
			}
		}
	}
	group, haveRoster := s.refreshGroup(groupJID)
	if label := realDisplayName(senderUser, pushName); label != "" {
		group.Participants = mergeParticipants(group.Participants, []store.Contact{{
			ID: contactID(senderUser), Name: label, Kind: "contact",
		}})
	}
	if s.meName != "" {
		_ = s.store.UpsertContact(s.ctx, contactID(s.meID), s.meName)
	}
	chatID, created, err := s.ensureGroupChat(group, ts)
	if err != nil {
		return fmt.Errorf("%w: %w", errNotPersisted, err)
	}
	if haveRoster {
		if saveErr := s.persistRoster(s.ctx, chatID, group); saveErr != nil {
			s.logger.Warn().Err(saveErr).Str("jid", groupJID).Msg("live: failed to store group members")
		}
	}
	if !created {
		if err = s.store.TouchChat(s.ctx, chatID, ts); err != nil {
			return fmt.Errorf("touch chat: %w: %w", errNotPersisted, err)
		}
	}
	text, kind := extractMessage(evt)
	if text == "" && kind == "text" {
		kind = "other"
	}
	msgID := string(info.ID)
	if msgID == "" {
		msgID = fmt.Sprintf("live-%d-%s-%d", ts, slugJID(groupJID), senderUser)
	}
	senderContact := contactID(senderUser)
	if fromMe {
		senderContact = contactID(s.meID)
	}
	if err = s.saveReceived(s.ctx, []store.Message{{
		ChatID:   chatID,
		ID:       msgID,
		SenderID: senderContact,
		FromMe:   fromMe,
		TS:       ts,
		Text:     text,
		Kind:     kind,
	}}); err != nil {
		return fmt.Errorf("save group message: %w: %w", errNotPersisted, err)
	}
	s.status.RecordSync()
	s.autoExtract(s.ctx, chatID, msgID)
	if kind == "media" {
		if err = s.queueMedia(evt, chatID, msgID); err != nil {
			return err
		}
	}
	s.logger.Info().
		Str("chat_id", chatID).
		Str("message_id", msgID).
		Bool("from_me", fromMe).
		Str("kind", kind).
		Msg("live: group message stored")
	return nil
}

func (s *Syncer) groupFor(jid string) LiveGroup {
	s.groupMu.RLock()
	group, ok := s.groupsByJID[jid]
	s.groupMu.RUnlock()
	if !ok {
		group = LiveGroup{JID: jid}
	}
	return group
}

func (s *Syncer) rememberGroup(group LiveGroup) {
	if group.JID == "" {
		return
	}
	s.groupMu.Lock()
	defer s.groupMu.Unlock()
	if old, ok := s.groupsByJID[group.JID]; ok {
		if group.Name == "" {
			group.Name = old.Name
		}
		group.Participants = mergeParticipants(old.Participants, group.Participants)
	}
	s.groupsByJID[group.JID] = group
}

func (s *Syncer) ensureGroupChat(group LiveGroup, ts int64) (chatID string, created bool, err error) {
	if group.JID == "" {
		return "", false, badEvent("group has no jid")
	}
	chat, err := s.store.ChatByLiveJID(s.ctx, group.JID)
	if err == nil {
		// The name is refreshed by later messages; a failed check or write
		// must not keep the message from being stored.
		name := realLabel(group.Name, "")
		if name == "" {
			generated, genErr := s.store.GeneratedGroupTitle(s.ctx, chat)
			if genErr != nil {
				s.logger.Warn().Err(genErr).Msg("live: failed to check group name")
			}
			if generated {
				name = s.groupDisplayName(group)
			}
		}
		if _, err = s.store.ImproveGroupName(s.ctx, chat.ID, name); err != nil {
			s.logger.Warn().Err(err).Msg("live: failed to update group name")
		}
		return chat.ID, false, nil
	}
	if !isNotFound(err) {
		return "", false, fmt.Errorf("look up group: %w", err)
	}
	// The same thread may already be stored by its key: a group whose
	// messages came through the inbox, or a one-to-one chat whose key is the
	// other person's id. Use that chat instead of opening a second one.
	if key, convErr := strconv.ParseInt(store.JIDUser(group.JID), 10, 64); convErr == nil && key > 0 {
		byKey, keyErr := s.store.ChatByThreadKey(s.ctx, key)
		switch {
		case keyErr == nil && byKey.Kind == "individual":
			return byKey.ID, false, nil
		case keyErr == nil && byKey.LiveJID == "":
			if err = s.store.SetLiveJID(s.ctx, byKey.ID, group.JID); err != nil {
				if linked, lookupErr := s.store.ChatByLiveJID(s.ctx, group.JID); lookupErr == nil {
					return linked.ID, false, nil
				}
				return "", false, fmt.Errorf("link group by thread key: %w", err)
			}
			return byKey.ID, false, nil
		case keyErr != nil && !isNotFound(keyErr):
			return "", false, fmt.Errorf("look up group by thread key: %w", keyErr)
		}
	}
	// An archive group is never claimed from a live display name or participant
	// names: both are chosen by the people in the live group. The owner can
	// confirm that pair explicitly with link_chat.
	chatID = groupChatID(group.JID)
	if err = s.store.UpsertChat(s.ctx, store.Chat{
		ID: chatID, Kind: "group", Name: s.groupDisplayName(group), LiveJID: group.JID,
		LastActivity: ts, LastRead: 0,
	}); err != nil {
		var conflict *store.LinkConflictError
		if errors.As(err, &conflict) && conflict.OwnerID != "" {
			return conflict.OwnerID, false, nil
		}
		return "", false, fmt.Errorf("create live group: %w", err)
	}
	if err = s.saveGroupParticipants(s.ctx, chatID, group); err != nil {
		return "", false, fmt.Errorf("save group participants: %w", err)
	}
	s.logger.Info().Str("chat_id", chatID).Str("jid", group.JID).Msg("live: created a live group")
	return chatID, true, nil
}

func (s *Syncer) saveGroupParticipants(ctx context.Context, chatID string, group LiveGroup) error {
	participants := s.groupContacts(group)
	if len(participants) == 0 {
		return nil
	}
	for _, participant := range participants {
		if participant.Name == "" {
			continue
		}
		if err := s.store.UpsertContact(ctx, participant.ID, participant.Name); err != nil {
			return err
		}
	}
	return s.store.UpsertParticipants(ctx, chatID, participants)
}

func (s *Syncer) enrichGroup(ctx context.Context, group LiveGroup) LiveGroup {
	for i, participant := range group.Participants {
		user := strings.TrimPrefix(participant.ID, "fbp:")
		if realLabel(participant.Name, user) != "" {
			continue
		}
		if name := realLabel(s.store.ContactName(ctx, participant.ID), user); name != "" {
			group.Participants[i].Name = name
		}
	}
	return group
}

// SyncGroups loads the joined groups, creates separate live chats for groups
// that are not already correlated by thread id, and refreshes their
// participants. Archive groups are merged only after explicit owner confirmation.
func (s *Syncer) SyncGroups(ctx context.Context) error {
	if s.groups == nil {
		return nil
	}
	groups, err := s.groups.ListGroups(ctx)
	if err != nil {
		return err
	}
	created, existing := 0, 0
	for _, group := range groups {
		if group.JID == "" {
			continue
		}
		group = s.enrichGroup(s.ctx, group)
		s.rememberGroup(group)
		chatID, isNew, err := s.ensureGroupChat(group, group.Created)
		if err == nil && !isNew && group.Created > 0 {
			// A group stored before its first message keeps last activity 0
			// and sorts last; its creation time is a better floor.
			err = s.store.TouchChat(ctx, chatID, group.Created)
		}
		if err != nil {
			s.logger.Warn().Err(err).Str("jid", group.JID).Msg("live: failed to sync a group")
			continue
		}
		if len(group.Participants) > 0 {
			err = s.persistRoster(ctx, chatID, group)
		} else {
			err = s.saveGroupParticipants(ctx, chatID, group)
		}
		if err != nil {
			s.logger.Warn().Err(err).Str("jid", group.JID).Msg("live: failed to save group participants")
			continue
		}
		if isNew {
			created++
		} else {
			existing++
		}
	}
	s.logger.Info().Int("groups", len(groups)).Int("created", created).Int("existing", existing).Msg("live: groups synced")
	if err = s.SyncContactNames(ctx); err != nil && ctx.Err() == nil {
		s.logger.Warn().Err(err).Msg("live: contact name sync after groups failed")
	}
	return nil
}

func (s *Syncer) startGroupSync() {
	if s.groups == nil {
		return
	}
	if !s.syncing.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer Recover("group sync")
		defer s.syncing.Store(false)
		ctx, cancel := context.WithTimeout(s.ctx, 45*time.Second)
		defer cancel()
		if err := s.SyncGroups(ctx); err != nil {
			s.logger.Warn().Err(err).Msg("live: group sync failed")
		}
	}()
}

func groupChatID(jid string) string {
	return "fb:live:group:" + jid
}

// groupDisplayName is the group's title, or a fallback built from up to three
// other participants. We are never listed in our own group names. We are
// found by id; the name is the fallback only for a participant without an id,
// so another person who shares our name is still listed.
func (s *Syncer) groupDisplayName(group LiveGroup) string {
	return groupDisplayName(group, contactID(s.meID), s.meName)
}

func groupDisplayName(group LiveGroup, meID, meName string) string {
	if name := realLabel(group.Name, ""); name != "" {
		return name
	}
	names := make([]string, 0, 3)
	seen := make(map[string]bool, 3)
	for _, participant := range group.Participants {
		user := strings.TrimPrefix(participant.ID, "fbp:")
		name := realLabel(participant.Name, user)
		isMe := false
		if participant.ID != "" && meID != "" && meID != contactID(0) {
			isMe = participant.ID == meID
		} else {
			isMe = meName != "" && store.Fold(name) == store.Fold(meName)
		}
		if name == "" || isMe || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
		if len(names) == 3 {
			break
		}
	}
	if len(names) > 0 {
		return "Group: " + strings.Join(names, ", ")
	}
	if jid, err := waTypes.ParseJID(group.JID); err == nil && jid.User != "" {
		return "Group " + jid.User
	}
	return "Group"
}

func mergeParticipants(existing, extra []store.Contact) []store.Contact {
	index := make(map[string]int, len(existing)+len(extra))
	out := make([]store.Contact, 0, len(existing)+len(extra))
	add := func(participant store.Contact) {
		if participant.ID == "" {
			return
		}
		user := strings.TrimPrefix(participant.ID, "fbp:")
		if i, ok := index[participant.ID]; ok {
			if realLabel(out[i].Name, user) == "" && realLabel(participant.Name, user) != "" {
				out[i].Name = participant.Name
			}
			if participant.Admin {
				out[i].Admin = true
			}
			return
		}
		index[participant.ID] = len(out)
		out = append(out, participant)
	}
	for _, list := range [][]store.Contact{existing, extra} {
		for _, participant := range list {
			add(participant)
		}
	}
	return out
}

var jidSlug = strings.NewReplacer("@", "-", ".", "-", ":", "-", "/", "-")

func slugJID(jid string) string {
	return jidSlug.Replace(jid)
}

// storeMedia writes the files and their attachment rows. It returns how many
// were saved and whether a write failed (worth retrying).
func (s *Syncer) storeMedia(chatID, messageID string, files []*Media) (saved int, writeErr error) {
	if s == nil || s.store == nil {
		return 0, errors.New("archive is not open")
	}
	used := map[int]bool{}
	for _, media := range files {
		if media == nil || len(media.Data) == 0 {
			continue
		}
		if len(media.Data) > maxMediaBytes {
			s.logger.Warn().Str("message_id", messageID).Int("bytes", len(media.Data)).Msg("live: media is too large")
			continue
		}
		ordinal := media.Ordinal
		if ordinal < 0 {
			ordinal = 0
		}
		for used[ordinal] {
			ordinal++
		}
		used[ordinal] = true
		path, name, err := s.saveMedia(chatID, messageID, ordinal, media)
		if err != nil {
			writeErr = err
			s.logger.Warn().Err(err).Str("message_id", messageID).Int("ordinal", ordinal).Msg("live: media file could not be written")
			continue
		}
		filename := name
		if display := safeFilename(media.Name); display != "" {
			filename = display
		}
		width, height := media.Width, media.Height
		if width == 0 && height == 0 && strings.HasPrefix(media.Mime, "image/") {
			width, height = store.ImageDimensions(bytes.NewReader(media.Data))
		}
		if err = s.store.UpsertAttachment(s.ctx, store.Attachment{
			ChatID: chatID, MessageID: messageID, Ordinal: ordinal, Path: path, Mime: media.Mime,
			Filename: filename, Size: int64(len(media.Data)), Kind: media.Kind,
			Width: width, Height: height,
		}); err != nil {
			writeErr = err
			s.logger.Warn().Err(err).Str("message_id", messageID).Int("ordinal", ordinal).Msg("live: attachment could not be stored")
			continue
		}
		saved++
		s.logger.Info().Str("chat_id", chatID).Str("message_id", messageID).Int("ordinal", ordinal).Str("kind", media.Kind).Msg("live: media saved")
	}
	if saved == 0 && len(files) > 0 {
		s.logger.Warn().Str("chat_id", chatID).Str("message_id", messageID).Msg("live: media produced no file")
	} else if saved > 0 {
		s.notifyMediaSaved(chatID, messageID)
	}
	return saved, writeErr
}

func (s *Syncer) saveMedia(chatID, messageID string, ordinal int, media *Media) (path, name string, err error) {
	if media == nil {
		return "", "", fmt.Errorf("empty media")
	}
	dir := filepath.Join(s.mediaDir, slugJID(chatID))
	if err = os.MkdirAll(dir, 0o700); err != nil {
		return "", "", err
	}
	if err = os.Chmod(s.mediaDir, 0o700); err != nil {
		return "", "", err
	}
	if err = os.Chmod(dir, 0o700); err != nil {
		return "", "", err
	}
	base := slugJID(messageID)
	if ordinal > 0 {
		base = fmt.Sprintf("%s-%d", base, ordinal)
	}
	name = base + mediaExtension(media.Mime, media.Kind)
	path = filepath.Join(dir, name)
	tmp, err := os.CreateTemp(dir, base+"-*")
	if err != nil {
		return "", "", err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			os.Remove(tmpName)
		}
	}()
	if _, err = tmp.Write(media.Data); err != nil {
		tmp.Close()
		return "", "", err
	}
	if err = tmp.Sync(); err != nil {
		tmp.Close()
		return "", "", err
	}
	if err = tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return "", "", err
	}
	if err = tmp.Close(); err != nil {
		return "", "", err
	}
	if err = os.Rename(tmpName, path); err != nil {
		return "", "", err
	}
	cleanup = false
	if dirFile, dirErr := os.Open(dir); dirErr == nil {
		err = dirFile.Sync()
		dirFile.Close()
		if err != nil {
			return "", "", err
		}
	}
	return path, name, nil
}

func safeFilename(name string) string {
	name = strings.TrimSpace(name)
	name = strings.ReplaceAll(name, "\\", "/")
	name = filepath.Base(name)
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, 0) {
		return ""
	}
	return name
}

func mediaExtension(mimeType, kind string) string {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	case "video/mp4":
		return ".mp4"
	case "audio/mp4", "audio/aac":
		return ".m4a"
	case "audio/ogg":
		return ".ogg"
	case "application/pdf":
		return ".pdf"
	}
	switch kind {
	case "image":
		return ".jpg"
	case "sticker":
		return ".webp"
	case "video":
		return ".mp4"
	case "audio", "voice":
		return ".m4a"
	case "document":
		return ".bin"
	}
	return ".bin"
}

func extractMessage(evt *events.FBMessage) (text, kind string) {
	if ca := evt.GetConsumerApplication(); ca != nil {
		content := ca.GetPayload().GetContent()
		switch c := content.GetContent().(type) {
		case *waConsumerApplication.ConsumerApplication_Content_MessageText:
			return c.MessageText.GetText(), "text"
		case *waConsumerApplication.ConsumerApplication_Content_ExtendedTextMessage:
			return c.ExtendedTextMessage.GetText().GetText(), "text"
		case *waConsumerApplication.ConsumerApplication_Content_ImageMessage:
			return c.ImageMessage.GetCaption().GetText(), "media"
		case *waConsumerApplication.ConsumerApplication_Content_VideoMessage:
			return c.VideoMessage.GetCaption().GetText(), "media"
		case *waConsumerApplication.ConsumerApplication_Content_AudioMessage,
			*waConsumerApplication.ConsumerApplication_Content_DocumentMessage,
			*waConsumerApplication.ConsumerApplication_Content_StickerMessage,
			*waConsumerApplication.ConsumerApplication_Content_ViewOnceMessage:
			return "", "media"
		case *waConsumerApplication.ConsumerApplication_Content_ReactionMessage:
			return "", "reaction"
		}
	}
	if arm := evt.GetArmadillo(); arm != nil {
		content := arm.GetPayload().GetContent()
		switch c := content.GetContent().(type) {
		case *waArmadilloApplication.Armadillo_Content_ExtendedContentMessage:
			return c.ExtendedContentMessage.GetTitleText(), "link"
		case *waArmadilloApplication.Armadillo_Content_RavenMessage_,
			*waArmadilloApplication.Armadillo_Content_RavenMessageMsgr,
			*waArmadilloApplication.Armadillo_Content_ImageGalleryMessage_:
			return "", "media"
		}
	}
	return "", "other"
}

func jidUser(jid waTypes.JID) int64 {
	user, _ := strconv.ParseInt(jid.User, 10, 64)
	return user
}

func contactID(userID int64) string {
	return fmt.Sprintf("fbp:%d", userID)
}

func isNotFound(err error) bool {
	return errors.Is(err, store.ErrNotFound)
}

// autoExtract stores tag and fact proposals for a new message. It runs local
// rules only, writes proposals only, and never fails the message: an error is
// logged and the message stays stored.
func (s *Syncer) autoExtract(ctx context.Context, chatID, msgID string) {
	tags, facts, err := s.store.AutoExtract(ctx, chatID, msgID)
	if err != nil {
		s.logger.Warn().Err(err).Str("chat_id", chatID).Str("message_id", msgID).Msg("live: proposal extraction failed")
		return
	}
	if len(facts) > 0 || len(tags) > 0 {
		s.logger.Debug().Str("chat_id", chatID).Str("message_id", msgID).
			Int("fact_proposals", len(facts)).Int("tag_proposals", len(tags)).Msg("live: proposals updated")
	}
}
