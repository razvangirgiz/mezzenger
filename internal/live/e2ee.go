package live

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow"
	waCommon "go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	"go.mau.fi/whatsmeow/proto/waMediaTransport"
	waStore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

// E2EE is the encrypted Messenger client used for live one-to-one and group chats.
type E2EE struct {
	Client *whatsmeow.Client
	Device *waStore.Device
	// Registered is true when OpenE2EE added this device to the account.
	Registered bool

	store     *sqlstore.Container
	logger    zerolog.Logger
	connected atomic.Bool
	// closed stops a stall handler from dialing again during shutdown.
	closed atomic.Bool
	// forcing is set while a stall reset is in flight. Connected clears it.
	forcing atomic.Bool
	// downSince is the first time the flag said up while the socket was down.
	downSince   atomic.Int64
	watchMu     sync.Mutex
	watchCancel context.CancelFunc
	// handler is the event handler given to Connect; ForceRedial hands it
	// the Disconnected event. Guarded by watchMu.
	handler func(any) bool
}

const (
	// socketWatchInterval is how often a connected flag is checked against the
	// socket. socketWatchGrace is how long the socket may be down first, so a
	// stream restart that finishes quickly is left alone.
	socketWatchInterval = 20 * time.Second
	socketWatchGrace    = 15 * time.Second
)

// OpenE2EE loads or registers the encrypted device and prepares the client.
// Registering adds a device to the Facebook account, like a new Messenger
// client would. The device id is saved back into the session.
func OpenE2EE(ctx context.Context, lc *Client, s *Session, sessionPath, dataPath string, logger zerolog.Logger) (*E2EE, error) {
	if lc == nil || s == nil {
		return nil, fmt.Errorf("live: missing client or session")
	}
	if s.UserID == 0 {
		return nil, fmt.Errorf("live: session has no user id")
	}
	container, err := openDeviceDB(ctx, dataPath, logger)
	if err != nil {
		return nil, err
	}

	jid := waTypes.JID{User: strconv.FormatInt(s.UserID, 10), Server: waTypes.MessengerServer}
	var device *waStore.Device
	if s.WADeviceID != 0 {
		jid.Device = s.WADeviceID
		device, err = container.GetDevice(ctx, jid)
		if err != nil {
			container.Close()
			return nil, fmt.Errorf("load e2ee device: %w", err)
		}
	}
	registered := device == nil
	if registered {
		logger.Info().Int64("user_id", s.UserID).Msg("registering a new e2ee device")
		device = container.NewDevice()
		lc.SetDevice(device)
		if err = lc.RegisterE2EE(ctx, s.UserID); err != nil {
			container.Close()
			return nil, fmt.Errorf("register e2ee device: %w", err)
		}
		if err = device.Save(ctx); err != nil {
			container.Close()
			return nil, fmt.Errorf("save e2ee device: %w", err)
		}
		s.WADeviceID = device.ID.Device
		if sessionPath != "" {
			if err = SaveSession(sessionPath, s); err != nil {
				container.Close()
				return nil, fmt.Errorf("save session: %w", err)
			}
		}
		logger.Info().Uint16("device_id", s.WADeviceID).Msg("e2ee device registered")
	} else {
		lc.SetDevice(device)
	}

	client, err := lc.PrepareE2EEClient()
	if err != nil {
		container.Close()
		return nil, fmt.Errorf("prepare e2ee client: %w", err)
	}
	// whatsmeow logs failed media downloads with the signed media URL.
	client.Log = redactURLLogger{client.Log}
	return &E2EE{Client: client, Device: device, Registered: registered, store: container, logger: logger}, nil
}

// openDeviceDB opens the whatsmeow device store. The file holds identity keys,
// so it is created owner-only, in WAL mode, with a busy timeout. One connection
// keeps the key writes serial. Sidecar files created by SQLite are tightened
// after the schema upgrade, which is when they appear.
func openDeviceDB(ctx context.Context, dataPath string, logger zerolog.Logger) (*sqlstore.Container, error) {
	if strings.TrimSpace(dataPath) == "" || dataPath == ":memory:" {
		return nil, errors.New("live: e2ee database path is empty")
	}
	if strings.ContainsAny(dataPath, "?#") {
		return nil, fmt.Errorf("live: e2ee database path %q must not contain '?' or '#'", dataPath)
	}
	if err := preparePrivateFile(dataPath); err != nil {
		return nil, err
	}
	dsn := "file:" + dataPath + "?_foreign_keys=on&_journal_mode=WAL&_busy_timeout=5000&_txlock=immediate&_synchronous=FULL"
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("open e2ee device store: %w", err)
	}
	db.SetMaxOpenConns(1)
	container := sqlstore.NewWithDB(db, "sqlite3", waLog.Zerolog(logger))
	if err = container.Upgrade(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open e2ee device store: %w", err)
	}
	var journal string
	var timeout int
	if err = db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journal); err != nil {
		_ = container.Close()
		return nil, fmt.Errorf("open e2ee device store: %w", err)
	}
	if err = db.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&timeout); err != nil {
		_ = container.Close()
		return nil, fmt.Errorf("open e2ee device store: %w", err)
	}
	if !strings.EqualFold(journal, "wal") || timeout < 5000 {
		_ = container.Close()
		return nil, fmt.Errorf("live: e2ee database journal=%s busy_timeout=%d", journal, timeout)
	}
	if err = securePrivateSidecars(dataPath); err != nil {
		_ = container.Close()
		return nil, err
	}
	return container, nil
}

func preparePrivateFile(path string) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create e2ee directory: %w", err)
		}
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("create e2ee database: %w", err)
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("set e2ee database permissions: %w", err)
	}
	return nil
}

func securePrivateSidecars(path string) error {
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("set e2ee database permissions: %w", err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Chmod(path+suffix, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("set permissions on %s%s: %w", path, suffix, err)
		}
	}
	return nil
}

// Connect starts the encrypted socket. The handler receives every whatsmeow
// event after the connection state has been updated.
func (e *E2EE) Connect(handler func(any) bool) error {
	if e == nil || e.Client == nil {
		return fmt.Errorf("live: e2ee client is nil")
	}
	e.prepare(handler)
	e.startSocketWatch(handler)
	return e.Client.Connect()
}

// prepare sets the client options and installs the event handler. It does
// not dial, so tests can drive the client with crafted stanzas.
func (e *E2EE) prepare(handler func(any) bool) {
	// Syncer owns the backoff loop and stops it when the session expires.
	// The library loop would dial at the same time.
	e.Client.EnableAutoReconnect = false
	e.Client.InitialAutoReconnect = false
	e.watchMu.Lock()
	e.handler = handler
	e.watchMu.Unlock()
	enableDecryptedBuffer(e.Client)
	// The handler's result holds back the receipt of an encrypted message
	// only. Read receipts and group notifications are acknowledged before
	// the handler runs (SynchronousAck stays off), whatever it returns.
	e.Client.AddEventHandlerWithSuccessStatus(func(raw any) bool {
		switch evt := raw.(type) {
		case *events.Connected:
			e.connected.Store(true)
			e.forcing.Store(false)
			e.downSince.Store(0)
			e.logger.Info().Msg("e2ee socket connected")
		case *events.Disconnected:
			e.connected.Store(false)
			e.logger.Warn().Msg("e2ee socket disconnected")
		case *events.KeepAliveRestored:
			e.downSince.Store(0)
		case *events.KeepAliveTimeout:
			// Auto-reconnect is off, so a ping stall past the library's limit
			// never disconnects on its own. Tell Syncer the socket is down.
			if keepaliveStale(evt.LastSuccess, time.Now(), whatsmeow.KeepAliveMaxFailTime) {
				e.forceRedial(handler)
			}
		case events.PermanentDisconnect:
			e.connected.Store(false)
			e.logger.Warn().Str("reason", evt.PermanentDisconnectDescription()).Msg("e2ee session ended")
		}
		if handler != nil {
			return handler(raw)
		}
		return true
	})
}

// enableDecryptedBuffer keeps each decrypted message in the device store
// (whatsmeow_event_buffer) until the handler accepts it. HandleEvent returns
// false when a message could not be stored, so no receipt is sent and the
// server redelivers it. The Signal ratchet has already moved on by then, so
// without the buffer the resend fails to decrypt and is acknowledged and lost.
// The plaintext is cleared once the handler succeeds; the hash row is pruned
// by whatsmeow after 14 days.
func enableDecryptedBuffer(c *whatsmeow.Client) {
	c.EnableDecryptedEventBuffer = true
}

// keepaliveStale reports that pings have failed longer than the library waits
// before forcing a reconnect. A zero last success is ignored.
func keepaliveStale(lastSuccess, now time.Time, maxFail time.Duration) bool {
	if lastSuccess.IsZero() || maxFail <= 0 || now.Before(lastSuccess) {
		return false
	}
	return now.Sub(lastSuccess) > maxFail
}

// noteSocketGap remembers the first moment flagUp was true while the wire was
// down. It reports true once that gap has lasted grace. When the socket is up
// again, the mark is cleared, so a short stream restart does not count.
func noteSocketGap(since *atomic.Int64, flagUp, wireUp bool, now time.Time, grace time.Duration) bool {
	if since == nil {
		return false
	}
	if !flagUp || wireUp {
		since.Store(0)
		return false
	}
	stamp := now.UnixNano()
	if stamp == 0 {
		stamp = 1
	}
	prev := since.Load()
	if prev == 0 {
		since.CompareAndSwap(0, stamp)
		return false
	}
	deadline := time.Unix(0, prev).Add(grace)
	return !now.Before(deadline)
}

func (e *E2EE) socketStale(now time.Time) bool {
	if e == nil || e.Client == nil || e.closed.Load() {
		return false
	}
	return noteSocketGap(&e.downSince, e.connected.Load(), e.Client.IsConnected(), now, socketWatchGrace)
}

// forceRedial drops a socket the library still considers fine, then hands
// Syncer a Disconnected event so the backoff loop dials. Disconnect runs off
// the event handler so it does not nest under the handler lock. One stall
// starts one reset; Connected allows another.
func (e *E2EE) forceRedial(handler func(any) bool) {
	if e == nil || e.closed.Load() {
		return
	}
	if !e.forcing.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				e.forcing.Store(false)
				log.Printf("live: e2ee redial panicked: %v", r)
			}
		}()
		if e.closed.Load() {
			return
		}
		e.connected.Store(false)
		e.logger.Warn().Msg("e2ee socket stalled, reconnecting")
		if e.Client != nil {
			e.Client.Disconnect()
		}
		if e.closed.Load() || handler == nil {
			return
		}
		handler(&events.Disconnected{})
	}()
}

// ForceRedial drops the socket and dials again through Syncer's backoff
// loop, so the server resends the messages that were not acknowledged.
func (e *E2EE) ForceRedial() {
	if e == nil {
		return
	}
	e.watchMu.Lock()
	handler := e.handler
	e.watchMu.Unlock()
	e.forceRedial(handler)
}

func (e *E2EE) startSocketWatch(handler func(any) bool) {
	e.watchMu.Lock()
	if e.watchCancel != nil {
		e.watchMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.watchCancel = cancel
	e.watchMu.Unlock()
	go func() {
		ticker := time.NewTicker(socketWatchInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				func() {
					defer Recover("e2ee socket watch")
					if e.socketStale(time.Now()) {
						e.forceRedial(handler)
					}
				}()
			}
		}
	}()
}

func (e *E2EE) stopSocketWatch() {
	e.watchMu.Lock()
	cancel := e.watchCancel
	e.watchCancel = nil
	e.watchMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Reconnect dials the encrypted socket again. A socket that is already up is left alone.
func (e *E2EE) Reconnect() error {
	if e == nil || e.Client == nil {
		return fmt.Errorf("live: e2ee client is nil")
	}
	if e.closed.Load() {
		return fmt.Errorf("live: e2ee client is closed")
	}
	if e.Client.IsConnected() {
		return nil
	}
	err := e.Client.Connect()
	if errors.Is(err, whatsmeow.ErrAlreadyConnected) {
		return nil
	}
	return err
}

// Ready reports whether the encrypted socket is connected.
// The flag alone can stay true after a stream restart that never came back.
func (e *E2EE) Ready() bool {
	return e != nil && e.Client != nil && e.connected.Load() && e.Client.IsConnected()
}

// SendText sends one text message to a Facebook user or group JID through the
// encrypted socket. It returns the message id assigned by the server.
func (e *E2EE) SendText(ctx context.Context, to, text string) (string, error) {
	if e == nil || e.Client == nil {
		return "", fmt.Errorf("%w: live e2ee client is nil", store.ErrReplyNotSent)
	}
	if !e.Ready() {
		return "", fmt.Errorf("%w: live e2ee socket is not connected", store.ErrReplyNotSent)
	}
	if to == "" {
		return "", fmt.Errorf("%w: live recipient is missing", store.ErrReplyNotSent)
	}
	if text == "" {
		return "", fmt.Errorf("%w: live message is empty", store.ErrReplyNotSent)
	}
	jid, err := waTypes.ParseJID(to)
	if err != nil {
		return "", fmt.Errorf("%w: invalid live recipient: %v", store.ErrReplyNotSent, err)
	}
	if jid.Server != waTypes.MessengerServer && jid.Server != waTypes.GroupServer {
		return "", fmt.Errorf("%w: unsupported live recipient server %q", store.ErrReplyNotSent, jid.Server)
	}
	message := &waConsumerApplication.ConsumerApplication{
		Payload: &waConsumerApplication.ConsumerApplication_Payload{
			Payload: &waConsumerApplication.ConsumerApplication_Payload_Content{
				Content: &waConsumerApplication.ConsumerApplication_Content{
					Content: &waConsumerApplication.ConsumerApplication_Content_MessageText{
						MessageText: &waCommon.MessageText{Text: proto.String(text)},
					},
				},
			},
		},
	}
	resp, err := e.Client.SendFBMessage(ctx, jid, message, nil)
	if err != nil {
		return "", err
	}
	return string(resp.ID), nil
}

// Media is one downloaded file from a live message. Ordinal is its place in
// the message, starting at 0. A photo album is several Media values.
type Media struct {
	Data    []byte
	Mime    string
	Kind    string
	Name    string
	Ordinal int
	// Width and Height are pixels when the message said so, else 0.
	Width  int
	Height int
}

// MediaDownloader downloads every file attached to an encrypted message.
// A message with no file returns an error. A partial album returns the files
// that downloaded and an error for the rest.
type MediaDownloader interface {
	DownloadMedia(ctx context.Context, evt *events.FBMessage) ([]*Media, error)
}

const maxMediaBytes = 25 << 20

// DownloadMedia downloads every file on one encrypted message. It waits out a
// brief disconnect, and it refuses a file above 25 MB before and after the
// download. Files that fit are returned even when a sibling does not.
func (e *E2EE) DownloadMedia(ctx context.Context, evt *events.FBMessage) ([]*Media, error) {
	if e == nil || e.Client == nil {
		return nil, fmt.Errorf("live: e2ee client is nil")
	}
	if err := e.waitReady(ctx); err != nil {
		return nil, err
	}
	return downloadMessageMedia(ctx, evt, func(ctx context.Context, integral *waMediaTransport.WAMediaTransport_Integral, mediaType whatsmeow.MediaType) ([]byte, error) {
		if integral == nil {
			return nil, fmt.Errorf("media has no transport")
		}
		data, err := e.Client.DownloadFB(ctx, integral, mediaType)
		if err != nil {
			return nil, fmt.Errorf("download media: %w", err)
		}
		return data, nil
	}, maxMediaBytes)
}

// ErrNotReady means the encrypted socket stayed down for a whole download
// attempt. The download queue does not count it against the file.
var ErrNotReady = errors.New("live: e2ee socket is not connected")

// waitReady blocks until the encrypted socket is up or ctx ends. A photo that
// arrives while the socket is redialing would otherwise be dropped.
func (e *E2EE) waitReady(ctx context.Context) error {
	if e.Ready() {
		return nil
	}
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ErrNotReady
		case <-ticker.C:
			if e.Ready() {
				return nil
			}
		}
	}
}

// audioAttachmentKind marks a push-to-talk clip as voice and every other audio
// file as audio. The message itself stays kind media so the download queue
// still runs.
func audioAttachmentKind(msg *waConsumerApplication.ConsumerApplication_AudioMessage) string {
	if msg.GetPTT() {
		return "voice"
	}
	return "audio"
}

// LiveGroup is a joined group and its participants, as seen by the encrypted
// client.
type LiveGroup struct {
	JID          string
	Name         string
	Participants []store.Contact
	// Created is when the group was made, in milliseconds; 0 when unknown.
	// It is the activity of a group nobody has written in yet.
	Created int64
}

// GroupDirectory lists the groups the account is currently in.
type GroupDirectory interface {
	ListGroups(ctx context.Context) ([]LiveGroup, error)
	GroupInfo(ctx context.Context, jid string) (LiveGroup, error)
}

// GroupInfo asks the encrypted client for one group's name and participants.
func (e *E2EE) GroupInfo(ctx context.Context, jid string) (LiveGroup, error) {
	if e == nil || e.Client == nil {
		return LiveGroup{JID: jid}, fmt.Errorf("live: e2ee client is nil")
	}
	if !e.Ready() {
		return LiveGroup{JID: jid}, fmt.Errorf("live: e2ee socket is not connected")
	}
	parsed, err := waTypes.ParseJID(jid)
	if err != nil {
		return LiveGroup{JID: jid}, fmt.Errorf("live: invalid group jid %q: %w", jid, err)
	}
	info, err := e.Client.GetGroupInfo(ctx, parsed)
	if err != nil {
		return LiveGroup{JID: jid}, fmt.Errorf("group info: %w", err)
	}
	group := liveGroupFromInfo(info)
	if group.JID == "" {
		group.JID = jid
	}
	return group, nil
}

// ListGroups returns the joined groups with their names and participants.
func (e *E2EE) ListGroups(ctx context.Context) ([]LiveGroup, error) {
	if e == nil || e.Client == nil {
		return nil, fmt.Errorf("live: e2ee client is nil")
	}
	if !e.Ready() {
		return nil, fmt.Errorf("live: e2ee socket is not connected")
	}
	infos, err := e.Client.GetJoinedGroups(ctx)
	if err != nil {
		return nil, fmt.Errorf("list groups: %w", err)
	}
	groups := make([]LiveGroup, 0, len(infos))
	for _, info := range infos {
		groups = append(groups, liveGroupFromInfo(info))
	}
	return groups, nil
}

func liveGroupFromInfo(info *waTypes.GroupInfo) LiveGroup {
	if info == nil {
		return LiveGroup{}
	}
	name := realLabel(info.Name, "")
	if name == "" {
		topic := strings.Join(strings.Fields(info.Topic), " ")
		if runes := []rune(topic); len(runes) > 80 {
			topic = string(runes[:80]) + "..."
		}
		name = realLabel(topic, "")
	}
	group := LiveGroup{JID: info.JID.String(), Name: name}
	if !info.GroupCreated.IsZero() && info.GroupCreated.Unix() > 0 {
		group.Created = info.GroupCreated.UnixMilli()
	}
	for _, participant := range info.Participants {
		user := participant.JID.User
		if user == "" {
			user = participant.PhoneNumber.User
		}
		if user == "" {
			continue
		}
		label := realLabel(participant.DisplayName, user)
		if label == "" {
			label = user
		}
		group.Participants = append(group.Participants, store.Contact{
			ID: "fbp:" + user, Name: label, Kind: "contact",
			Admin: participant.IsAdmin || participant.IsSuperAdmin,
		})
	}
	return group
}

// MarkRead sends a read receipt for the given message ids to a chat or group.
func (e *E2EE) MarkRead(ctx context.Context, ids []string, ts int64, chatJID, senderJID string) error {
	if e == nil || e.Client == nil {
		return fmt.Errorf("live: e2ee client is nil")
	}
	if !e.Ready() {
		return fmt.Errorf("live: e2ee socket is not connected")
	}
	if len(ids) == 0 {
		return nil
	}
	chat, err := waTypes.ParseJID(chatJID)
	if err != nil {
		return fmt.Errorf("live: invalid chat jid %q: %w", chatJID, err)
	}
	sender, err := waTypes.ParseJID(senderJID)
	if err != nil {
		return fmt.Errorf("live: invalid sender jid %q: %w", senderJID, err)
	}
	messageIDs := make([]waTypes.MessageID, len(ids))
	for i, id := range ids {
		messageIDs[i] = waTypes.MessageID(id)
	}
	if ts <= 0 {
		ts = time.Now().UnixMilli()
	}
	if err = e.Client.MarkRead(ctx, messageIDs, time.UnixMilli(ts), chat, sender); err != nil {
		return fmt.Errorf("send read receipt: %w", err)
	}
	return nil
}

// Disconnect closes the encrypted socket for good but keeps the device store
// open, so no further event is received (and acknowledged) during shutdown
// while running downloads finish. Close completes it.
func (e *E2EE) Disconnect() {
	if e == nil {
		return
	}
	e.closed.Store(true)
	e.stopSocketWatch()
	if e.Client != nil {
		e.Client.Disconnect()
	}
}

// Close disconnects the encrypted socket and closes the device store.
func (e *E2EE) Close() {
	if e == nil {
		return
	}
	e.Disconnect()
	if e.store != nil {
		_ = e.store.Close()
	}
}

// redactURLLogger strips URLs from whatsmeow's log lines. Its media download
// warnings ("Failed to download media…") include the signed media URL, which
// carries an access token.
type redactURLLogger struct {
	waLog.Logger
}

func redactURLs(msg string, args []any) string {
	return urlPattern.ReplaceAllString(fmt.Sprintf(msg, args...), "<url>")
}

func (l redactURLLogger) Warnf(msg string, args ...any) {
	l.Logger.Warnf("%s", redactURLs(msg, args))
}

func (l redactURLLogger) Errorf(msg string, args ...any) {
	l.Logger.Errorf("%s", redactURLs(msg, args))
}

func (l redactURLLogger) Infof(msg string, args ...any) {
	l.Logger.Infof("%s", redactURLs(msg, args))
}

func (l redactURLLogger) Debugf(msg string, args ...any) {
	l.Logger.Debugf("%s", redactURLs(msg, args))
}

func (l redactURLLogger) Sub(module string) waLog.Logger {
	return redactURLLogger{l.Logger.Sub(module)}
}
