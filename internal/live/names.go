package live

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

// ProfileDirectory looks up the display name of a Messenger contact.
// GetContactsFullTask is the profile read mautrix-meta uses when a ghost has
// no name yet.
type ProfileDirectory interface {
	ContactName(ctx context.Context, userID int64) (string, error)
}

// SetProfiles installs the contact lookup used when an encrypted event has no
// real display name. Nil disables the lookup.
func (s *Syncer) SetProfiles(p ProfileDirectory) {
	if s == nil {
		return
	}
	s.profiles = p
}

// ContactName asks Messenger for one contact and returns the profile name.
// An empty name means the row existed but carried no usable label.
func (c *Client) ContactName(ctx context.Context, userID int64) (string, error) {
	if c == nil || c.Client == nil {
		return "", fmt.Errorf("live: messenger client is not loaded")
	}
	if userID == 0 {
		return "", fmt.Errorf("live: missing user id")
	}
	tbl, err := c.ExecuteTasks(ctx, &socket.GetContactsFullTask{ContactID: userID})
	if err != nil {
		return "", fmt.Errorf("fetch contact %d: %w", userID, err)
	}
	return namesFromTable(tbl)[userID], nil
}

// ApplyTable stores contact and one-to-one thread names from a Lightspeed
// table, plain group threads with their activity and messages, and inbox
// media. Placeholder chat names already in the archive are replaced. Real
// names are left alone. The table is the initial inbox page, or the response
// of a contact lookup.
func (s *Syncer) ApplyTable(ctx context.Context, tbl *table.LSTable) error {
	if s == nil || tbl == nil {
		return nil
	}
	for id, name := range namesFromTable(tbl) {
		if err := s.saveContactName(ctx, id, name); err != nil {
			return err
		}
	}
	groupErr := s.applyLightspeedGroups(ctx, tbl)
	s.applyLightspeedThreads(ctx, tbl)
	s.applyLightspeedMedia(ctx, tbl)
	return groupErr
}

// RepairStats counts what RepairNames changed.
type RepairStats struct {
	GroupsRenamed int
	StillUnnamed  int // live contacts and one-to-one chats still on a placeholder
}

// RepairNames stores the names from an inbox table (people, one-to-one chats,
// group titles), then rebuilds generated group names from the stored roster
// so they follow renamed people and never list our own name. Every write
// keeps a real name: placeholders are refused and renames compare-and-swap.
func (s *Syncer) RepairNames(ctx context.Context, tbl *table.LSTable) (RepairStats, error) {
	var st RepairStats
	if err := s.ApplyTable(ctx, tbl); err != nil {
		return st, err
	}
	groups, err := s.store.PlaceholderLiveGroups(ctx)
	if err != nil {
		return st, err
	}
	for _, chat := range groups {
		members, err := s.store.GroupMembers(ctx, chat.ID)
		if err == nil && len(members) == 0 {
			members, err = s.store.ChatParticipants(ctx, chat.ID)
		}
		if err != nil {
			return st, err
		}
		name := s.groupDisplayName(s.enrichGroup(ctx, LiveGroup{JID: chat.LiveJID, Participants: members}))
		if name == chat.Name || !strings.HasPrefix(name, "Group: ") {
			continue
		}
		changed, err := s.store.ImproveGroupName(ctx, chat.ID, name)
		if err != nil {
			return st, err
		}
		if changed {
			st.GroupsRenamed++
		}
	}
	unnamed, err := s.store.PlaceholderLiveUserIDs(ctx)
	st.StillUnnamed = len(unnamed)
	return st, err
}

// SyncContactNames fetches profiles for live contacts and one-to-one chats
// that still have a placeholder name, then stores the real name.
func (s *Syncer) SyncContactNames(ctx context.Context) error {
	if s == nil || s.profiles == nil {
		return nil
	}
	ids, err := s.store.PlaceholderLiveUserIDs(ctx)
	if err != nil {
		return err
	}
	updated := 0
	for _, id := range ids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if id == 0 || id == s.meID {
			continue
		}
		name, err := s.lookupContactName(ctx, id)
		if err != nil {
			s.logger.Debug().Err(err).Int64("user_id", id).Msg("live: contact profile lookup failed")
			continue
		}
		if realDisplayName(id, name) == "" {
			continue
		}
		if err = s.saveContactName(ctx, id, name); err != nil {
			return err
		}
		updated++
	}
	if updated > 0 {
		s.logger.Info().Int("contacts", updated).Msg("live: contact names updated")
	}
	return nil
}

// StartContactSync fetches missing display names in the background.
// A sync that is already running is left alone.
func (s *Syncer) StartContactSync() {
	if s == nil || s.profiles == nil {
		return
	}
	if !s.naming.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer Recover("contact sync")
		defer s.naming.Store(false)
		ctx, cancel := context.WithTimeout(s.ctx, 90*time.Second)
		defer cancel()
		if err := s.SyncContactNames(ctx); err != nil && ctx.Err() == nil {
			s.logger.Warn().Err(err).Msg("live: contact name sync failed")
		}
	}()
}

func (s *Syncer) saveContactName(ctx context.Context, userID int64, name string) error {
	name = realDisplayName(userID, name)
	if userID == 0 || name == "" {
		return nil
	}
	if err := s.store.UpsertContact(ctx, contactID(userID), name); err != nil {
		return err
	}
	chat, err := s.store.ChatByThreadKey(ctx, userID)
	if isNotFound(err) {
		chat, err = s.store.Chat(ctx, fmt.Sprintf("fb:live:%d", userID))
	}
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.store.ImproveChatName(ctx, chat.ID, name)
}

// resolveDisplayName picks the name to store for the other person in a
// one-to-one chat. The encrypted stanza often carries the literal placeholder
// "username" instead of a profile name, so that value is ignored.
func (s *Syncer) resolveDisplayName(ctx context.Context, userID int64, pushName string, fromMe bool) string {
	offered := ""
	if !fromMe {
		offered = realDisplayName(userID, pushName)
	}
	stored := s.store.ContactName(ctx, contactID(userID))
	if offered == "" {
		offered = realDisplayName(userID, stored)
	}
	if offered != "" {
		return offered
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	fetched, err := s.lookupContactName(lookupCtx, userID)
	cancel()
	if err != nil {
		s.logger.Debug().Err(err).Int64("user_id", userID).Msg("live: contact profile lookup failed")
	} else if name := realDisplayName(userID, fetched); name != "" {
		return name
	}
	stored = strings.TrimSpace(stored)
	if !store.PlaceholderDisplayName(stored, "") {
		return stored
	}
	if userID == 0 {
		return ""
	}
	return strconv.FormatInt(userID, 10)
}

func (s *Syncer) lookupContactName(ctx context.Context, userID int64) (string, error) {
	if s == nil || s.profiles == nil || userID == 0 {
		return "", nil
	}
	s.profileMu.Lock()
	if hit, ok := s.profileCache[userID]; ok && (hit.name != "" || time.Now().Before(hit.until)) {
		s.profileMu.Unlock()
		return hit.name, nil
	}
	s.profileMu.Unlock()
	name, err := s.profiles.ContactName(ctx, userID)
	s.profileMu.Lock()
	defer s.profileMu.Unlock()
	if s.profileCache == nil {
		s.profileCache = map[int64]profileHit{}
	}
	prev := s.profileCache[userID]
	if prev.name != "" {
		return prev.name, nil
	}
	now := time.Now()
	if err != nil {
		s.profileCache[userID] = profileHit{until: now.Add(profileBackoff(lookupFailRetry, lookupFailRetryMax, prev.fails)), fails: prev.fails + 1, misses: prev.misses}
		return "", err
	}
	name = realDisplayName(userID, name)
	hit := profileHit{name: name}
	if name == "" {
		// Messenger answered without a name: ask again after an hour,
		// doubling up to a day, so one nameless sender cannot cause a
		// lookup on every message.
		hit.misses = prev.misses + 1
		hit.until = now.Add(profileBackoff(unknownRetry, unknownRetryMax, prev.misses))
	}
	s.profileCache[userID] = hit
	return name, nil
}

const (
	// unknownRetry is the wait after Messenger returned no name for a
	// person. It doubles on every miss, up to unknownRetryMax.
	unknownRetry    = time.Hour
	unknownRetryMax = 24 * time.Hour
	// lookupFailRetry is the wait after a failed lookup, doubling up to
	// lookupFailRetryMax.
	lookupFailRetry    = 2 * time.Minute
	lookupFailRetryMax = time.Hour
)

// profileBackoff is base doubled n times, capped at limit.
func profileBackoff(base, limit time.Duration, n int) time.Duration {
	wait := base
	for i := 0; i < n && wait < limit; i++ {
		wait *= 2
	}
	return min(wait, limit)
}

type profileHit struct {
	name   string
	until  time.Time
	misses int // lookups that returned no name
	fails  int // lookups that failed
}

// realDisplayName returns name when it is a person's name. The literal
// "username", "Unknown", "-", a blank, and a bare number are not.
func realDisplayName(userID int64, name string) string {
	name = strings.TrimSpace(name)
	if userID == 0 {
		// A group title, or a person without an id: digits may be a title.
		if store.PlaceholderDisplayName(name, "") {
			return ""
		}
		return name
	}
	if store.PlaceholderPersonName(name, strconv.FormatInt(userID, 10)) {
		return ""
	}
	return name
}

func realLabel(name, numericID string) string {
	name = strings.TrimSpace(name)
	if store.PlaceholderDisplayName(name, numericID) {
		return ""
	}
	return name
}

func namesFromTable(tbl *table.LSTable) map[int64]string {
	if tbl == nil {
		return nil
	}
	out := map[int64]string{}
	for _, contact := range tbl.LSDeleteThenInsertContact {
		putName(out, contact.GetFBID(), bestContactLabel(contact.GetFBID(), contact.Name, contact.FirstName, contact.SecondaryName, contact.Username))
	}
	for _, contact := range tbl.LSVerifyContactRowExists {
		putName(out, contact.GetFBID(), bestContactLabel(contact.GetFBID(), contact.Name, contact.FirstName, contact.SecondaryName, ""))
	}
	for _, participant := range tbl.LSVerifyContactParticipantExist {
		putName(out, participant.ContactID, participant.Name)
	}
	for _, thread := range tbl.LSDeleteThenInsertThread {
		if thread.GetThreadType().IsOneToOne() {
			putName(out, thread.GetThreadKey(), thread.GetThreadName())
		}
	}
	for _, thread := range tbl.LSUpdateOrInsertThread {
		if thread.GetThreadType().IsOneToOne() {
			putName(out, thread.GetThreadKey(), thread.GetThreadName())
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func bestContactLabel(id int64, name, first, secondary, username string) string {
	for _, candidate := range []string{name, first, secondary, username} {
		if got := realDisplayName(id, candidate); got != "" {
			return got
		}
	}
	return ""
}

func putName(dst map[int64]string, id int64, name string) {
	name = realDisplayName(id, name)
	if id == 0 || name == "" {
		return
	}
	if _, ok := dst[id]; ok {
		return
	}
	dst[id] = name
}
