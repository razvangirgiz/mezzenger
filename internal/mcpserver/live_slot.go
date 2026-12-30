package mcpserver

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

// LiveSlot is the live client for one server process. It stays empty until
// this process holds the live lock, so archive tools can keep reading the
// shared status file. Send and mark-read delegate only while a client is set.
type LiveSlot struct {
	mu  sync.RWMutex
	cur Live
}

// Set installs or clears the client owned by this process.
func (s *LiveSlot) Set(live Live) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.cur = live
	s.mu.Unlock()
}

// SetConnecting marks this process as the live owner before the socket is up.
// Send and mark-read return immediately. They do not wait for the inbox load.
func (s *LiveSlot) SetConnecting() {
	s.Set(connectingLive{})
}

// connectingLive is the stand-in while this process holds the live lock and
// the Messenger socket is not up yet.
type connectingLive struct{}

func (connectingLive) Ready() bool { return false }

func (connectingLive) SendApproved(context.Context, store.ReplyRecipient, string) (string, error) {
	return "", fmt.Errorf("%w: live Messenger is connecting", store.ErrReplyNotSent)
}

func (connectingLive) MarkRead(context.Context, string, int64) (bool, error) {
	return false, fmt.Errorf("live Messenger is connecting")
}

func (connectingLive) LiveStatus() (bool, bool, time.Time) {
	return false, false, time.Time{}
}

// OwnsLive reports whether this process is running the live client.
func (s *LiveSlot) OwnsLive() bool {
	return s.get() != nil
}

func (s *LiveSlot) get() Live {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cur
}

// Ready reports whether the owned client can send.
func (s *LiveSlot) Ready() bool {
	cur := s.get()
	return cur != nil && cur.Ready()
}

// SendApproved forwards to the owned client.
func (s *LiveSlot) SendApproved(ctx context.Context, recipient store.ReplyRecipient, text string) (string, error) {
	cur := s.get()
	if cur == nil {
		return "", fmt.Errorf("%w: live Messenger is not configured", store.ErrReplyNotSent)
	}
	return cur.SendApproved(ctx, recipient, text)
}

// CanExecute reports whether the owned client can send replies, files,
// reactions, edits and unsends.
func (s *LiveSlot) CanExecute() bool {
	_, ok := s.get().(draftExecutor)
	return ok
}

// ExecuteDraft forwards to the owned client.
func (s *LiveSlot) ExecuteDraft(ctx context.Context, recipient store.ReplyRecipient, d store.ReplyDraft, ids []string) ([]string, error) {
	ex, ok := s.get().(draftExecutor)
	if !ok {
		return nil, fmt.Errorf("%w: live Messenger is not configured", store.ErrReplyNotSent)
	}
	return ex.ExecuteDraft(ctx, recipient, d, ids)
}

// MarkRead forwards to the owned client.
func (s *LiveSlot) MarkRead(ctx context.Context, chatID string, until int64) (bool, error) {
	cur := s.get()
	if cur == nil {
		return false, fmt.Errorf("live Messenger is not configured")
	}
	return cur.MarkRead(ctx, chatID, until)
}

// LiveStatus is the owned client's snapshot. An empty slot reports down.
// Callers that share a data directory should check OwnsLive first and read
// live-status.json when this process is not the owner.
func (s *LiveSlot) LiveStatus() (bool, bool, time.Time) {
	cur := s.get()
	if cur == nil {
		return false, false, time.Time{}
	}
	if st, ok := cur.(liveState); ok {
		return st.LiveStatus()
	}
	if cur.Ready() {
		return true, false, time.Time{}
	}
	return false, false, time.Time{}
}
