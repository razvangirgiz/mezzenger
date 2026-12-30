package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/live"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

func (s *server) addArchiveTools(srv *mcp.Server) {
	overviewDesc := "What the local archive contains: conversation and message counts, date range, how old the newest message is, unread totals, " +
		"whether search, visual indexing, OCR, document indexing, voice transcription, and semantic embeddings are enabled and caught up, and whether the live Messenger session is connected, expired, or stale. " +
		"Stale means the status file is left over from a process that is not running, is not holding the live lock, or has not updated its heartbeat for 45 seconds. " +
		"The place to check when results look empty or old."
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "archive_overview",
		Title:       "Archive overview",
		Description: overviewDesc,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, s.archiveOverview)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_status",
		Title:       "Get archive and live status (alias for archive_overview)",
		Description: overviewDesc,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, s.archiveOverview)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "mark_read",
		Title:       "Mark a conversation read",
		Description: "Mark a conversation read up to a time, or up to its newest message. The local last-read marker only moves forward. If this server's live Messenger session is connected and the conversation is linked to live Messenger, also send a read receipt to Facebook for up to 100 of the latest incoming messages up to that point, even when sending messages is disabled. An imported conversation needs a confirmed live link. If there are no incoming messages to acknowledge, no receipt is sent. If the live session is not connected, only the local archive changes. A failed receipt does not undo the local mark.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: boolPtr(false),
			IdempotentHint:  true,
			OpenWorldHint:   boolPtr(false),
		},
	}, s.markRead)
}

type overviewInput struct{}

type overviewOutput struct {
	DatabasePath   string `json:"database_path,omitempty"`
	SizeBytes      int64  `json:"size_bytes,omitempty"`
	Chats          int    `json:"chats"`
	EncryptedChats int    `json:"encrypted_chats"`
	Contacts       int    `json:"contacts"`
	Messages       int    `json:"messages"`
	Oldest         string `json:"oldest,omitempty"`
	OldestMS       int64  `json:"oldest_ms,omitempty"`
	Newest         string `json:"newest,omitempty"`
	NewestMS       int64  `json:"newest_ms,omitempty"`
	NewestAge      string `json:"newest_age,omitempty"`
	UnreadChats    int    `json:"unread_chats"`
	UnreadMessages int    `json:"unread_messages"`
	SearchIndex    string `json:"search_index"`
	LiveConnected  bool   `json:"live_connected"`
	LiveExpired    bool   `json:"live_expired"`
	LiveStale      bool   `json:"live_stale"`
	LiveDetail     string `json:"live_detail,omitempty"`
	LiveSince      string `json:"live_since,omitempty"`
	LiveSinceMS    int64  `json:"live_since_ms,omitempty"`
	LastLiveSync   string `json:"last_live_sync,omitempty"`
	// LiveGaps are times when live was off and messages can be missing.
	LiveGaps       []liveGap `json:"live_gaps,omitempty"`
	LiveStatusPath string    `json:"live_status_path,omitempty"`
	LiveOwnerPID   int       `json:"live_owner_pid,omitempty"`
	// Webhook is "off", or where new live messages are posted.
	Webhook          string `json:"webhook,omitempty"`
	WebhookWaiting   int    `json:"webhook_waiting,omitempty"`
	WebhookPosted    int64  `json:"webhook_posted,omitempty"`
	WebhookFailed    int64  `json:"webhook_failed,omitempty"`
	WebhookLastOK    string `json:"webhook_last_ok,omitempty"`
	WebhookLastError string `json:"webhook_last_error,omitempty"`
	// Local media and semantic index status.
	EmbedModel      string `json:"embed_model,omitempty"`
	EmbedIndexed    int    `json:"embed_indexed,omitempty"`
	EmbedPending    int    `json:"embed_pending,omitempty"`
	OCREnabled      bool   `json:"ocr_enabled,omitempty"`
	OCRBackend      string `json:"ocr_backend,omitempty"`
	OCRDone         int    `json:"ocr_done,omitempty"`
	OCRWithText     int    `json:"ocr_with_text,omitempty"`
	OCRPending      int    `json:"ocr_pending,omitempty"`
	DocIndexEnabled bool   `json:"doc_index_enabled,omitempty"`
	DocDone         int    `json:"doc_done,omitempty"`
	DocWithText     int    `json:"doc_with_text,omitempty"`
	DocPending      int    `json:"doc_pending,omitempty"`
	TranscribeOn    bool   `json:"transcribe_enabled,omitempty"`
	TranscribeDone  int    `json:"transcribe_done,omitempty"`
	TranscribeText  int    `json:"transcribe_with_text,omitempty"`
	TranscribePend  int    `json:"transcribe_pending,omitempty"`
	VisualEnabled   bool   `json:"visual_enabled,omitempty"`
	VisualModel     string `json:"visual_model,omitempty"`
	VisualIndexed   int    `json:"visual_indexed,omitempty"`
	VisualSkipped   int    `json:"visual_skipped,omitempty"`
	VisualPending   int    `json:"visual_pending,omitempty"`
	VisualTotal     int    `json:"visual_total_images,omitempty"`
}

func (s *server) archiveOverview(ctx context.Context, _ *mcp.CallToolRequest, _ overviewInput) (*mcp.CallToolResult, overviewOutput, error) {
	counts, err := s.store.Counts(ctx)
	if err != nil {
		return nil, overviewOutput{}, fmt.Errorf("read archive totals: %w", err)
	}
	path, size := s.databaseFile()
	index := "unindexed scan (no FTS5)"
	if s.store.UsesFTS() {
		index = "indexed (FTS5 trigram)"
	}
	liveView := s.liveOverview()
	var sinceText string
	var sinceMS int64
	if !liveView.since.IsZero() {
		sinceMS = liveView.since.UnixMilli()
		sinceText = s.when(sinceMS)
	}
	out := overviewOutput{
		DatabasePath:   path,
		SizeBytes:      size,
		Chats:          counts.Chats,
		EncryptedChats: counts.Encrypted,
		Contacts:       counts.Contacts,
		Messages:       counts.Messages,
		Oldest:         s.when(counts.OldestTS),
		OldestMS:       counts.OldestTS,
		Newest:         s.when(counts.NewestTS),
		NewestMS:       counts.NewestTS,
		NewestAge:      messageAge(time.Now(), counts.NewestTS),
		UnreadChats:    counts.UnreadChats,
		UnreadMessages: counts.UnreadMessages,
		SearchIndex:    index,
		LiveConnected:  liveView.connected,
		LiveExpired:    liveView.expired,
		LiveStale:      liveView.stale,
		LiveDetail:     liveView.detail,
		LiveSince:      sinceText,
		LiveSinceMS:    sinceMS,
		LastLiveSync:   s.when(liveView.lastSync.UnixMilli()),
		LiveGaps:       s.gapViews(liveView.gaps, time.Now()),
		LiveStatusPath: liveView.path,
		LiveOwnerPID:   liveView.ownerPID,
		Webhook:        s.opts.Webhook,
	}
	if hook, err := s.store.WebhookStatus(ctx); err == nil {
		out.WebhookWaiting = hook.Waiting
		out.WebhookPosted = hook.Delivered
		out.WebhookFailed = hook.Failed
		if hook.LastOKMS > 0 {
			out.WebhookLastOK = s.when(hook.LastOKMS)
		}
		if hook.LastError != "" && hook.LastErrorMS > hook.LastOKMS {
			out.WebhookLastError = s.when(hook.LastErrorMS) + ": " + hook.LastError
		}
	}
	if s.indexer != nil {
		st := s.indexer.Status(ctx)
		out.OCREnabled = st.OCREnabled
		out.OCRBackend = st.OCRBackend
		out.OCRDone = st.Stats.OCRScanned
		out.OCRWithText = st.Stats.OCRWithText
		out.OCRPending = st.Stats.OCRPending
		out.DocIndexEnabled = st.DocIndexEnabled
		out.DocDone = st.Stats.DocScanned
		out.DocWithText = st.Stats.DocWithText
		out.DocPending = st.Stats.DocPending
		out.TranscribeOn = st.TranscribeEnabled
		out.TranscribeDone = st.Stats.TranscriptScanned
		out.TranscribeText = st.Stats.TranscriptText
		out.TranscribePend = st.Stats.TranscriptPending
		out.VisualEnabled = st.VisualEnabled
		out.VisualModel = st.VisualModel
		out.VisualIndexed = st.VisualStats.Indexed
		out.VisualSkipped = st.VisualStats.Skipped
		out.VisualPending = st.VisualStats.Pending
		out.VisualTotal = st.VisualStats.TotalImages
		out.EmbedModel = st.EmbedModel
		out.EmbedIndexed = st.EmbedIndexed
		out.EmbedPending = st.EmbedPending
	} else {
		if stats, err := s.store.MediaTextCounts(ctx); err == nil {
			out.OCRDone = stats.OCRScanned
			out.OCRWithText = stats.OCRWithText
			out.OCRPending = stats.OCRPending
			out.DocDone = stats.DocScanned
			out.DocWithText = stats.DocWithText
			out.DocPending = stats.DocPending
			out.TranscribeDone = stats.TranscriptScanned
			out.TranscribeText = stats.TranscriptText
			out.TranscribePend = stats.TranscriptPending
		}
		if vstats, err := s.store.VisualIndexCounts(ctx, ""); err == nil {
			out.VisualModel = vstats.Model
			out.VisualIndexed = vstats.Indexed
			out.VisualSkipped = vstats.Skipped
			out.VisualPending = vstats.Pending
			out.VisualTotal = vstats.TotalImages
		}
		if emb, _ := s.activeEmbedder(); emb != nil {
			out.EmbedModel = emb.Name()
			if indexed, pending, err := s.store.EmbeddingCounts(ctx, out.EmbedModel); err == nil {
				out.EmbedIndexed = indexed
				out.EmbedPending = pending
			}
		}
	}
	return textResult(renderOverview(out, liveView.label)), out, nil
}

type liveView struct {
	connected bool
	expired   bool
	stale     bool
	since     time.Time
	lastSync  time.Time
	lastUp    time.Time
	gaps      []live.Gap
	label     string
	detail    string
	path      string
	ownerPID  int
}

func (s *server) liveOverview() liveView {
	view := s.liveNow()
	if view.path != "" {
		if snap, err := live.ReadStatus(view.path); err == nil {
			view.lastUp, view.gaps = snap.LastUp, snap.Gaps
		}
	}
	return view
}

func (s *server) liveNow() liveView {
	path := s.opts.LiveStatusPath
	if path == "" && s.opts.DBPath != "" {
		path = live.StatusPath(s.opts.DBPath)
	}
	if !s.ownsLive() {
		return liveFileView(path)
	}
	view := liveView{path: path, label: "disconnected"}
	fileDetail := ""
	if path != "" {
		if snap, err := live.ReadStatus(path); err == nil {
			fileDetail = snap.Detail
			view.lastSync = snap.LastSync
		}
	}
	if st, ok := s.live.(liveState); ok {
		connected, expired, since := st.LiveStatus()
		view.since = since
		if expired {
			view.expired = true
			view.label = "expired"
			view.detail = fileDetail
			return view
		}
		if connected {
			view.connected = true
			view.label = "connected"
			return view
		}
		if since.IsZero() {
			view.label = "connecting"
			return view
		}
		return view
	}
	if s.live.Ready() {
		view.connected = true
		view.label = "connected"
		return view
	}
	return view
}

// ownsLive is false when this process is archive-only. A slot that does not
// hold the client reports that, so overview reads live-status.json instead of
// the empty in-memory state. A Live value without OwnsLive is the client.
func (s *server) ownsLive() bool {
	if s.live == nil {
		return false
	}
	if owner, ok := s.live.(interface{ OwnsLive() bool }); ok {
		return owner.OwnsLive()
	}
	return true
}

// liveDownText says why live cannot be used from this process and what to do.
// It reads the same view as archive_overview.
func (s *server) liveDownText() string {
	return liveDownText(s.liveOverview(), s.ownsLive(), os.Getpid())
}

// liveDownText picks the wording for one live state. An expired session is not
// retried (docs/live.md), so it asks for a login. A session held by another
// process cannot send from here. Everything else is a connect in progress.
func liveDownText(view liveView, owns bool, self int) string {
	detail := ""
	if view.detail != "" {
		detail = " (" + view.detail + ")"
	}
	switch {
	case view.expired:
		return "live session expired" + detail + "; run `mezzenger login`"
	case view.label == "unreadable":
		return "live status is unknown" + detail + "; restart the server if this persists"
	case view.stale:
		return "no live Messenger session is running" + detail + "; retry in a minute, or restart the server"
	case !owns && view.ownerPID > 0 && view.ownerPID != self:
		return fmt.Sprintf("live Messenger is %s in another mezzenger process (pid %d); send from that server", view.label, view.ownerPID)
	case view.label == "not configured":
		return "live Messenger is not running; run `mezzenger login` and restart the server"
	default:
		return "live Messenger is still connecting" + detail + "; retry in a few seconds"
	}
}

// liveFileView is the archive-only view. A startup that died on bad cookies
// writes the status file and never starts the live client, so the flag is
// still visible here. A file left by a process that is gone, or that is not
// holding the live lock, is stale: connected is not reported as connected.
// Expired stays expired, because that is a fact about the session.
func liveFileView(path string) liveView {
	if path == "" {
		return liveView{label: "not configured"}
	}
	snap, err := live.ReadStatus(path)
	if err != nil {
		return liveView{
			stale:  true,
			label:  "unreadable",
			detail: "live-status.json could not be read: " + err.Error(),
			path:   path,
		}
	}
	if snap.State == "" || snap.State == live.StatusOff {
		return liveView{label: "not configured"}
	}
	stale, why := liveFileStale(filepath.Dir(path), snap)
	switch snap.State {
	case live.StatusExpired:
		return liveView{
			expired:  true,
			stale:    stale,
			since:    snap.Since,
			lastSync: snap.LastSync,
			label:    "expired",
			detail:   joinDetail(snap.Detail, staleReason(stale, why)),
			path:     path,
			ownerPID: snap.PID,
		}
	case live.StatusConnected, live.StatusConnecting, live.StatusDisconnected:
		if stale {
			claimed := fmt.Sprintf("status file says %s but %s", snap.State, why)
			return liveView{
				stale:    true,
				since:    snap.Since,
				lastSync: snap.LastSync,
				label:    "stale",
				detail:   joinDetail(snap.Detail, claimed),
				path:     path,
				ownerPID: snap.PID,
			}
		}
		view := liveView{
			connected: snap.State == live.StatusConnected,
			since:     snap.Since,
			lastSync:  snap.LastSync,
			label:     snap.State,
			path:      path,
			ownerPID:  snap.PID,
		}
		if snap.State != live.StatusConnected {
			view.detail = snap.Detail
		}
		return view
	default:
		return liveView{label: "not configured"}
	}
}

func staleReason(stale bool, why string) string {
	if !stale {
		return ""
	}
	return why
}

func joinDetail(left, right string) string {
	switch {
	case left == "":
		return right
	case right == "":
		return left
	default:
		return left + "; " + right
	}
}

// liveFileStale reports why a status file should not be treated as a live session.
// A dead pid wins. Otherwise the live lock must be held by that pid. A lock check
// that cannot be performed does not, by itself, mark the file stale. A heartbeat
// older than StatusStaleAfter is stale even when the pid is still running and
// holds the lock: a zombie still answers a signal. A missing heartbeat stays
// trusted in that case, so an older writer keeps working.
func liveFileStale(dir string, snap live.Snapshot) (bool, string) {
	if snap.PID > 0 && !live.PIDAlive(snap.PID) {
		return true, fmt.Sprintf("pid %d is not running", snap.PID)
	}
	held, holder, err := live.LockHolder(dir)
	if err != nil {
		// No /proc/locks (macOS): probe the lock instead. A free lock is stale
		// even with a fresh heartbeat. A held lock cannot name its holder, so
		// the heartbeat is the last check.
		free, probeErr := live.LockFree(dir)
		if probeErr == nil && free {
			held = false
		} else {
			return heartbeatStale(snap)
		}
	}
	if !held {
		if snap.PID > 0 {
			return true, fmt.Sprintf("pid %d is not holding the live lock", snap.PID)
		}
		return true, "no process holds the live lock"
	}
	if snap.PID > 0 && holder > 0 && holder != snap.PID {
		return true, fmt.Sprintf("live lock is held by pid %d but the status file says pid %d", holder, snap.PID)
	}
	return heartbeatStale(snap)
}

func heartbeatStale(snap live.Snapshot) (bool, string) {
	if !snap.Heartbeat.IsZero() && time.Since(snap.Heartbeat) > live.StatusStaleAfter {
		if snap.PID > 0 {
			return true, fmt.Sprintf("no heartbeat from pid %d", snap.PID)
		}
		return true, "no heartbeat"
	}
	return false, ""
}

func renderOverview(out overviewOutput, liveLabel string) string {
	var b strings.Builder
	b.WriteString("Mezzenger archive")
	if out.DatabasePath != "" {
		fmt.Fprintf(&b, "\ndatabase: %s", out.DatabasePath)
		if out.SizeBytes > 0 {
			fmt.Fprintf(&b, " (%s)", formatBytes(out.SizeBytes))
		}
	}
	fmt.Fprintf(&b, "\nchats: %d", out.Chats)
	if out.EncryptedChats > 0 {
		fmt.Fprintf(&b, " (%d encrypted)", out.EncryptedChats)
	}
	fmt.Fprintf(&b, "\ncontacts: %d\nmessages: %d", out.Contacts, out.Messages)
	switch {
	case out.Chats == 0 && out.Messages == 0:
		b.WriteString("\nempty: no conversations or messages have been imported yet")
	case out.Messages == 0:
		b.WriteString("\nno messages stored")
	default:
		fmt.Fprintf(&b, "\nrange: %s to %s", out.Oldest, out.Newest)
		if out.NewestAge != "" {
			fmt.Fprintf(&b, "\nlast message: %s", out.NewestAge)
		}
		fmt.Fprintf(&b, "\nunread: %d chats, %d messages", out.UnreadChats, out.UnreadMessages)
	}
	fmt.Fprintf(&b, "\nsearch: %s", out.SearchIndex)
	fmt.Fprintf(&b, "\nlive: %s", liveLabel)
	if out.LiveSince != "" && liveLabel != "not configured" {
		fmt.Fprintf(&b, " since %s", out.LiveSince)
	}
	if out.LiveDetail != "" {
		fmt.Fprintf(&b, "\nlive detail: %s", out.LiveDetail)
	}
	if out.LastLiveSync != "" {
		fmt.Fprintf(&b, "\nlast live data recorded: %s", out.LastLiveSync)
	}
	for _, gap := range out.LiveGaps {
		if gap.EncryptedMissing {
			fmt.Fprintf(&b, "\nmissing: encrypted messages from %s to %s, before a new login", gap.From, gap.To)
		} else {
			fmt.Fprintf(&b, "\nlive was off: %s to %s; older plain group messages from then may be missing", gap.From, gap.To)
		}
	}
	if out.LiveOwnerPID > 0 {
		if out.LiveStale {
			fmt.Fprintf(&b, "\nlive status written by pid %d, which is not the live client", out.LiveOwnerPID)
		} else {
			fmt.Fprintf(&b, "\nlive owned by pid %d", out.LiveOwnerPID)
		}
	}
	if out.LiveStatusPath != "" {
		fmt.Fprintf(&b, "\nlive status file: %s", out.LiveStatusPath)
	}
	if out.Webhook != "" {
		fmt.Fprintf(&b, "\nwebhook: %s", out.Webhook)
		if out.WebhookPosted > 0 || out.WebhookFailed > 0 || out.WebhookWaiting > 0 {
			fmt.Fprintf(&b, "\nwebhook outbox: %d posted, %d failed, %d waiting", out.WebhookPosted, out.WebhookFailed, out.WebhookWaiting)
		}
		if out.WebhookLastOK != "" {
			fmt.Fprintf(&b, "\nwebhook last posted: %s", out.WebhookLastOK)
		}
		if out.WebhookLastError != "" {
			fmt.Fprintf(&b, "\nwebhook last error: %s", out.WebhookLastError)
		}
	}
	if out.EmbedModel != "" {
		fmt.Fprintf(&b, "\nembeddings: %s (%d indexed, %d pending)", out.EmbedModel, out.EmbedIndexed, out.EmbedPending)
	}
	if out.OCREnabled || out.OCRDone > 0 {
		state := "off"
		if out.OCREnabled {
			state = "on"
			if out.OCRBackend != "" && out.OCRBackend != "none" {
				state += " (" + out.OCRBackend + ")"
			}
		}
		fmt.Fprintf(&b, "\nocr: %s (%d processed, %d with text, %d pending)", state, out.OCRDone, out.OCRWithText, out.OCRPending)
	}
	if out.DocIndexEnabled || out.DocDone > 0 {
		state := "off"
		if out.DocIndexEnabled {
			state = "on"
		}
		fmt.Fprintf(&b, "\ndocuments: %s (%d processed, %d with text, %d pending)", state, out.DocDone, out.DocWithText, out.DocPending)
	}
	if out.TranscribeOn || out.TranscribeDone > 0 {
		state := "off"
		if out.TranscribeOn {
			state = "on"
		}
		fmt.Fprintf(&b, "\ntranscripts: %s (%d processed, %d with text, %d pending)", state, out.TranscribeDone, out.TranscribeText, out.TranscribePend)
	}
	if out.VisualEnabled || out.VisualIndexed > 0 {
		state := "off"
		if out.VisualEnabled {
			state = "on"
			if out.VisualModel != "" {
				state += " (" + out.VisualModel + ")"
			}
		} else if out.VisualModel != "" {
			state += " (" + out.VisualModel + ")"
		}
		if out.VisualSkipped > 0 {
			fmt.Fprintf(&b, "\nvisual: %s (%d indexed, %d skipped, %d pending)", state, out.VisualIndexed, out.VisualSkipped, out.VisualPending)
		} else {
			fmt.Fprintf(&b, "\nvisual: %s (%d indexed, %d pending)", state, out.VisualIndexed, out.VisualPending)
		}
		if out.VisualIndexed > 0 {
			b.WriteString("\nFind other photos with search(match=image, query=message_id) or search_by_image if listed.")
		}
	}
	return b.String()
}

type markReadInput struct {
	ChatID string `json:"chat_id" jsonschema:"Conversation to mark read."`
	UpTo   string `json:"up_to,omitempty" jsonschema:"Mark read up to this time, e.g. 2026-10-24 or 2026-10-24 18:30. Default: the newest message."`
}

type markReadOutput struct {
	ChatID        string `json:"chat_id"`
	Name          string `json:"name"`
	UpTo          string `json:"up_to,omitempty"`
	UpToMS        int64  `json:"up_to_ms,omitempty"`
	Unread        int    `json:"unread"`
	ReceiptSent   bool   `json:"receipt_sent"`
	ReceiptUpTo   string `json:"receipt_up_to,omitempty"`
	ReceiptUpToMS int64  `json:"receipt_up_to_ms,omitempty"`
	ReceiptError  string `json:"receipt_error,omitempty"`
}

func (s *server) markRead(ctx context.Context, _ *mcp.CallToolRequest, in markReadInput) (*mcp.CallToolResult, markReadOutput, error) {
	chatID := strings.TrimSpace(in.ChatID)
	if chatID == "" {
		return nil, markReadOutput{}, errors.New("chat_id is required; get one from catch_up, list_chats or find_contacts")
	}
	chat, err := s.store.Chat(ctx, chatID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, markReadOutput{}, fmt.Errorf("chat_id %q not found; use find_contacts or list_chats to get a valid one", chatID)
	}
	if err != nil {
		return nil, markReadOutput{}, fmt.Errorf("read chat: %w", err)
	}
	latest, err := s.store.LatestTS(ctx, chatID)
	if err != nil {
		return nil, markReadOutput{}, fmt.Errorf("read newest message time: %w", err)
	}
	ceiling := latest
	if ceiling == 0 {
		ceiling = chat.LastActivity
	}
	if ceiling <= 0 {
		out := markReadOutput{ChatID: chat.ID, Name: chat.Name, Unread: chat.UnreadMessages}
		return textResult(fmt.Sprintf("Nothing to mark in %s (%s): it has no messages.", displayName(chat.Name), chat.ID)), out, nil
	}
	receiptUpTo := ceiling
	if in.UpTo != "" {
		requested, err := s.parseTime(in.UpTo)
		if err != nil {
			return nil, markReadOutput{}, fmt.Errorf("up_to: %w", err)
		}
		// A future date must not hide messages that have not arrived yet.
		receiptUpTo = min(requested, ceiling)
	}
	// The store keeps the higher local marker. Never use it to extend the
	// receipt: the user may have read further while offline.
	if err = s.store.MarkRead(ctx, chatID, receiptUpTo); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, markReadOutput{}, fmt.Errorf("chat_id %q not found; use find_contacts or list_chats to get a valid one", chatID)
		}
		return nil, markReadOutput{}, fmt.Errorf("mark read: %w", err)
	}
	chat, err = s.store.Chat(ctx, chatID)
	if err != nil {
		return nil, markReadOutput{}, fmt.Errorf("read updated chat: %w", err)
	}
	out := markReadOutput{ChatID: chat.ID, Name: chat.Name, UpToMS: chat.LastRead, Unread: chat.UnreadMessages}
	if chat.LastRead > 0 {
		out.UpTo = time.UnixMilli(chat.LastRead).In(s.loc).Format(time.RFC3339Nano)
	}
	if receiptUpTo <= 0 {
		return textResult("Nothing to mark at or before up_to. No read receipt sent."), out, nil
	}
	text := fmt.Sprintf("Local read point for %s (%s): %s. Unread messages: %d.", displayName(chat.Name), chat.ID, out.UpTo, out.Unread)
	switch {
	case s.live == nil:
		text += " No live session; read receipt not sent."
	case !s.live.Ready():
		text += " Read receipt not sent: " + s.liveDownText() + "."
	default:
		sent, readErr := s.live.MarkRead(ctx, chatID, receiptUpTo)
		out.ReceiptSent = sent
		if readErr != nil {
			out.ReceiptError = readErr.Error()
		}
		if sent {
			out.ReceiptUpTo = time.UnixMilli(receiptUpTo).In(s.loc).Format(time.RFC3339Nano)
			out.ReceiptUpToMS = receiptUpTo
		}
		switch {
		case sent && readErr != nil:
			text += " Some read receipts sent. Further receipts stopped: " + out.ReceiptError
		case readErr != nil:
			text += " Local only; read receipt failed: " + out.ReceiptError
		case sent:
			text += " Read receipt sent."
		default:
			text += " Read receipt not sent: no incoming messages to acknowledge."
		}
		if sent && receiptUpTo < out.UpToMS {
			text += " Receipt limit: " + out.ReceiptUpTo + "."
		}
	}
	return textResult(text), out, nil
}
