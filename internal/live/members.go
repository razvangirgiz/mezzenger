package live

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

// applyLightspeedGroups stores group titles and participant rows from a
// Lightspeed table. The inbox page from LoadMessagesPage is a snapshot: threads
// that include participant rows replace the stored roster. A table that only
// removes someone or changes an admin flag updates the roster in place.
func (s *Syncer) applyLightspeedGroups(ctx context.Context, tbl *table.LSTable) error {
	if s == nil || tbl == nil {
		return nil
	}
	names := namesFromTable(tbl)
	if names == nil {
		names = map[int64]string{}
	}
	for _, participant := range tbl.LSAddParticipantIdToGroupThread {
		putName(names, participant.ContactId, participant.Nickname)
	}
	for _, group := range lightspeedGroups(tbl) {
		if err := s.applyLightspeedGroup(ctx, group, names); err != nil {
			s.logger.Warn().Err(err).Int64("thread_key", group.key).Msg("live: failed to store a group roster")
		}
	}
	return nil
}

func (s *Syncer) applyLightspeedGroup(ctx context.Context, group lsGroup, names map[int64]string) error {
	if group.jid == 0 || group.looksOneToOne(s.meID) {
		return nil
	}
	jid := fmt.Sprintf("%d@g.us", group.jid)
	title := realDisplayName(0, group.name)
	hasMembers := group.clear || len(group.added) > 0 || len(group.removed) > 0 || len(group.admin) > 0 || group.adminAll != nil
	if !group.isGroup && !hasMembers {
		if title == "" {
			return nil
		}
		chat, err := s.store.ChatByLiveJID(ctx, jid)
		if isNotFound(err) || (err == nil && chat.Kind != "group") {
			return nil
		}
		if err != nil {
			return err
		}
		_, err = s.store.ImproveGroupName(ctx, chat.ID, title)
		return err
	}

	live := LiveGroup{JID: jid, Name: title}
	if len(group.added) > 0 || group.clear {
		live.Participants = group.roster(names)
	}
	chatID, _, err := s.ensureGroupChat(live, 0)
	if err != nil {
		return err
	}
	if s.isIndividualChat(ctx, chatID) {
		// The key named a one-to-one chat. It has no roster to keep.
		return nil
	}
	if title != "" {
		if _, err = s.store.ImproveGroupName(ctx, chatID, title); err != nil {
			return err
		}
	}
	switch {
	case len(group.added) > 0 || group.clear:
		if len(live.Participants) == 0 {
			return s.store.ClearGroupMembers(ctx, chatID)
		}
		return s.persistRoster(ctx, chatID, live)
	default:
		return s.applyLightspeedMemberEdits(ctx, chatID, group, names)
	}
}

func (s *Syncer) applyLightspeedMemberEdits(ctx context.Context, chatID string, group lsGroup, names map[int64]string) error {
	if group.adminAll != nil {
		members, err := s.store.GroupMembers(ctx, chatID)
		if err != nil {
			return err
		}
		for _, member := range members {
			if err = s.store.SetGroupMemberAdmin(ctx, chatID, member.ID, *group.adminAll); err != nil {
				return err
			}
		}
	}
	for id, admin := range group.admin {
		contact := s.memberContact(ctx, id, names)
		if err := s.store.UpsertContact(ctx, contact.ID, contact.Name); err != nil {
			return err
		}
		if err := s.store.SetGroupMemberAdmin(ctx, chatID, contact.ID, admin); err != nil {
			return err
		}
	}
	for _, id := range group.removed {
		if id == 0 {
			continue
		}
		if err := s.store.RemoveGroupMember(ctx, chatID, contactID(id)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Syncer) memberContact(ctx context.Context, id int64, names map[int64]string) store.Contact {
	name := realDisplayName(id, names[id])
	if name == "" {
		name = realDisplayName(id, s.store.ContactName(ctx, contactID(id)))
	}
	if name == "" && id != 0 {
		name = strconv.FormatInt(id, 10)
	}
	return store.Contact{ID: contactID(id), Name: name, Kind: "contact"}
}

// persistRoster writes a full participant list from Lightspeed or GetGroupInfo.
// An empty directory result is ignored so a failed fetch cannot wipe a roster.
func (s *Syncer) persistRoster(ctx context.Context, chatID string, group LiveGroup) error {
	if len(group.Participants) == 0 || s.isIndividualChat(ctx, chatID) {
		return nil
	}
	if err := s.saveGroupParticipants(ctx, chatID, group); err != nil {
		return err
	}
	return s.store.ReplaceGroupMembers(ctx, chatID, s.groupContacts(group))
}

func (s *Syncer) groupContacts(group LiveGroup) []store.Contact {
	participants := mergeParticipants(nil, group.Participants)
	if s.meName != "" && s.meID != 0 {
		participants = mergeParticipants(participants, []store.Contact{{
			ID: contactID(s.meID), Name: s.meName, Kind: "contact",
		}})
	}
	for i, participant := range participants {
		participants[i] = normalizeParticipant(participant)
	}
	return participants
}

func normalizeParticipant(participant store.Contact) store.Contact {
	user := strings.TrimPrefix(participant.ID, "fbp:")
	if user == participant.ID {
		user = ""
	}
	if realLabel(participant.Name, user) == "" && user != "" {
		participant.Name = user
	}
	return participant
}

// refreshGroup loads one group from the directory when its name is still unknown.
// The boolean is true when that fetch included a participant list.
func (s *Syncer) refreshGroup(jid string) (LiveGroup, bool) {
	group := s.groupFor(jid)
	if group.Name != "" || s.groups == nil {
		return group, false
	}
	fetched, err := s.groups.GroupInfo(s.ctx, jid)
	if err != nil {
		s.logger.Debug().Err(err).Str("jid", jid).Msg("live: group info fetch failed")
		return group, false
	}
	if fetched.Name == "" && len(fetched.Participants) == 0 {
		return group, false
	}
	group = s.enrichGroup(s.ctx, fetched)
	s.rememberGroup(group)
	return group, len(fetched.Participants) > 0
}

func (s *Syncer) applyMembershipEvent(evt *events.GroupInfo) error {
	if s == nil || evt == nil || evt.JID.User == "" {
		return nil
	}
	jid := evt.JID.String()
	group := s.groupFor(jid)
	if evt.Name != nil {
		if name := realLabel(evt.Name.Name, ""); name != "" {
			group.Name = name
		}
	}
	chatID, _, err := s.ensureGroupChat(group, evt.Timestamp.UnixMilli())
	if err != nil {
		return err
	}
	if evt.Name != nil {
		if name := realLabel(evt.Name.Name, ""); name != "" {
			if _, err = s.store.ImproveGroupName(s.ctx, chatID, name); err != nil {
				return err
			}
		}
	}
	for _, user := range evt.Join {
		if err = s.addGroupMember(chatID, user, false); err != nil {
			return err
		}
	}
	for _, user := range evt.Promote {
		if err = s.addGroupMember(chatID, user, true); err != nil {
			return err
		}
	}
	for _, user := range evt.Demote {
		if err = s.setMemberAdmin(chatID, user, false); err != nil {
			return err
		}
	}
	for _, user := range evt.Leave {
		id := memberContactID(user)
		if id == "" {
			continue
		}
		if err = s.store.RemoveGroupMember(s.ctx, chatID, id); err != nil {
			return err
		}
	}
	members, err := s.store.GroupMembers(s.ctx, chatID)
	if err != nil {
		return err
	}
	group.Participants = nil
	for _, member := range members {
		group.Participants = append(group.Participants, member)
	}
	s.replaceGroup(group)
	return nil
}

func (s *Syncer) absorbJoinedGroup(evt *events.JoinedGroup) error {
	if s == nil || evt == nil || evt.JID.User == "" {
		return nil
	}
	group := s.enrichGroup(s.ctx, liveGroupFromInfo(&evt.GroupInfo))
	s.rememberGroup(group)
	chatID, _, err := s.ensureGroupChat(group, evt.GroupCreated.UnixMilli())
	if err != nil {
		return err
	}
	if len(evt.Participants) == 0 {
		return nil
	}
	return s.persistRoster(s.ctx, chatID, group)
}

func (s *Syncer) addGroupMember(chatID string, user waTypes.JID, admin bool) error {
	contact := s.contactFromJID(user)
	if contact.ID == "" {
		return nil
	}
	if err := s.store.UpsertContact(s.ctx, contact.ID, contact.Name); err != nil {
		return err
	}
	contact.Admin = admin
	if admin {
		return s.store.SetGroupMemberAdmin(s.ctx, chatID, contact.ID, true)
	}
	return s.store.UpsertGroupMember(s.ctx, chatID, contact)
}

func (s *Syncer) setMemberAdmin(chatID string, user waTypes.JID, admin bool) error {
	contact := s.contactFromJID(user)
	if contact.ID == "" {
		return nil
	}
	if contact.Name != "" {
		if err := s.store.UpsertContact(s.ctx, contact.ID, contact.Name); err != nil {
			return err
		}
	}
	return s.store.SetGroupMemberAdmin(s.ctx, chatID, contact.ID, admin)
}

func (s *Syncer) contactFromJID(user waTypes.JID) store.Contact {
	id := memberContactID(user)
	if id == "" {
		return store.Contact{}
	}
	numeric := user.User
	name := realDisplayName(jidUser(user), s.store.ContactName(s.ctx, id))
	if name == "" {
		name = numeric
	}
	return store.Contact{ID: id, Name: name, Kind: "contact"}
}

func memberContactID(jid waTypes.JID) string {
	if jid.User == "" {
		return ""
	}
	return "fbp:" + jid.User
}

// replaceGroup stores a group and replaces its in-memory participant list.
// rememberGroup merges lists, which would keep someone who just left.
func (s *Syncer) replaceGroup(group LiveGroup) {
	if group.JID == "" {
		return
	}
	s.groupMu.Lock()
	defer s.groupMu.Unlock()
	if old, ok := s.groupsByJID[group.JID]; ok && group.Name == "" {
		group.Name = old.Name
	}
	s.groupsByJID[group.JID] = group
}

type lsMember struct {
	id    int64
	admin bool
}

type lsGroup struct {
	key     int64
	jid     int64
	isGroup bool
	// typed is set when a thread row in the same batch said this is a group.
	// Participant rows alone do not set it: Messenger sends them for
	// one-to-one threads as well.
	typed    bool
	name     string
	clear    bool
	added    map[int64]lsMember
	removed  []int64
	admin    map[int64]bool
	adminAll *bool
}

func (g lsGroup) roster(names map[int64]string) []store.Contact {
	removed := make(map[int64]bool, len(g.removed))
	for _, id := range g.removed {
		removed[id] = true
	}
	out := make([]store.Contact, 0, len(g.added))
	for id, member := range g.added {
		if id == 0 || removed[id] {
			continue
		}
		name := realDisplayName(id, names[id])
		if name == "" {
			name = strconv.FormatInt(id, 10)
		}
		admin := member.admin
		if forced, ok := g.admin[id]; ok {
			admin = forced
		}
		if g.adminAll != nil {
			admin = *g.adminAll
		}
		out = append(out, store.Contact{ID: contactID(id), Name: name, Kind: "contact", Admin: admin})
	}
	return out
}

// looksOneToOne reports a thread with no group type, no title, and nobody in
// it but the person whose id is the thread key and me. That is a one-to-one
// conversation, and its key is the other person's id.
func (g lsGroup) looksOneToOne(meID int64) bool {
	if g.typed || g.name != "" {
		return false
	}
	if len(g.added) == 0 {
		return g.clear && len(g.removed) == 0 && len(g.admin) == 0 && g.adminAll == nil
	}
	for id := range g.added {
		if id != g.key && id != meID {
			return false
		}
	}
	return true
}

func lightspeedGroups(tbl *table.LSTable) []lsGroup {
	if tbl == nil {
		return nil
	}
	jidOf := map[int64]int64{}
	groupJID := map[int64]bool{}
	oneToOne := map[int64]bool{}
	for _, row := range tbl.LSVerifyHybridThreadExists {
		if row == nil || row.ThreadKey == 0 {
			continue
		}
		jid := row.ThreadJID
		if jid == 0 {
			jid = row.ThreadKey
		}
		jidOf[row.ThreadKey] = jid
		if row.IsGroupThread || isGroupThread(row.ThreadType) {
			groupJID[row.ThreadKey] = true
		}
		if !row.IsGroupThread && row.ThreadType.IsOneToOne() {
			oneToOne[row.ThreadKey] = true
		}
	}
	for _, row := range tbl.LSVerifyThreadExists {
		if row != nil && row.ThreadKey != 0 && row.ThreadType.IsOneToOne() {
			oneToOne[row.ThreadKey] = true
		}
	}
	for _, thread := range tbl.LSDeleteThenInsertThread {
		if thread != nil && thread.GetThreadKey() != 0 && thread.GetThreadType().IsOneToOne() {
			oneToOne[thread.GetThreadKey()] = true
		}
	}
	for _, thread := range tbl.LSUpdateOrInsertThread {
		if thread != nil && thread.GetThreadKey() != 0 && thread.GetThreadType().IsOneToOne() {
			oneToOne[thread.GetThreadKey()] = true
		}
	}
	for _, row := range tbl.LSUpdateThreadAuthorityAndMappingWithOTIDFromJID {
		if row == nil || row.ThreadKey == 0 || row.ThreadJID == 0 {
			continue
		}
		jidOf[row.ThreadKey] = row.ThreadJID
	}

	byKey := map[int64]*lsGroup{}
	bucket := func(key int64) *lsGroup {
		if key == 0 {
			return nil
		}
		if group, ok := byKey[key]; ok {
			return group
		}
		jid := key
		if mapped, ok := jidOf[key]; ok && mapped != 0 {
			jid = mapped
		}
		group := &lsGroup{
			key: key, jid: jid, isGroup: groupJID[key], typed: groupJID[key],
			added: map[int64]lsMember{}, admin: map[int64]bool{},
		}
		byKey[key] = group
		return group
	}
	setName := func(key int64, name string, group bool) {
		title := realDisplayName(0, name)
		item := bucket(key)
		if item == nil || title == "" {
			if item != nil && group {
				item.isGroup = true
				item.typed = true
			}
			return
		}
		item.name = title
		if group {
			item.isGroup = true
			item.typed = true
		}
	}
	for _, thread := range tbl.LSDeleteThenInsertThread {
		if thread == nil || !isGroupThread(thread.GetThreadType()) {
			continue
		}
		setName(thread.GetThreadKey(), thread.GetThreadName(), true)
	}
	for _, thread := range tbl.LSUpdateOrInsertThread {
		if thread == nil || !isGroupThread(thread.GetThreadType()) {
			continue
		}
		setName(thread.GetThreadKey(), thread.GetThreadName(), true)
	}
	for _, thread := range tbl.LSSyncUpdateThreadName {
		if thread == nil {
			continue
		}
		setName(thread.GetThreadKey(), thread.ThreadName, false)
	}
	for _, row := range tbl.LSRemoveAllParticipantsForThread {
		if row == nil {
			continue
		}
		if item := bucket(row.ThreadKey); item != nil {
			item.isGroup = true
			item.clear = true
		}
	}
	for _, row := range tbl.LSAddParticipantIdToGroupThread {
		if row == nil || row.ContactId == 0 {
			continue
		}
		item := bucket(row.ThreadKey)
		if item == nil {
			continue
		}
		item.isGroup = true
		item.added[row.ContactId] = lsMember{id: row.ContactId, admin: row.IsAdmin || row.IsSuperAdmin}
	}
	for _, row := range tbl.LSRemoveParticipantFromThread {
		if row == nil || row.ParticipantId == 0 {
			continue
		}
		item := bucket(row.GetThreadKey())
		if item == nil {
			continue
		}
		item.isGroup = true
		item.removed = append(item.removed, row.ParticipantId)
	}
	for _, row := range tbl.LSUpdateThreadParticipantAdminStatus {
		if row == nil || row.ContactId == 0 {
			continue
		}
		item := bucket(row.ThreadKey)
		if item == nil {
			continue
		}
		item.isGroup = true
		item.admin[row.ContactId] = row.IsAdmin
	}
	for _, row := range tbl.LSOverwriteAllThreadParticipantsAdminStatus {
		if row == nil {
			continue
		}
		item := bucket(row.ThreadKey)
		if item == nil {
			continue
		}
		item.isGroup = true
		admin := row.IsAdmin
		item.adminAll = &admin
	}

	out := make([]lsGroup, 0, len(byKey))
	for key, group := range byKey {
		if group.jid == 0 {
			continue
		}
		// A one-to-one thread is not a group, whatever participant rows
		// came with it. Storing it as "<id>@g.us" split one conversation in
		// two.
		if oneToOne[key] && !group.typed {
			continue
		}
		out = append(out, *group)
	}
	return out
}

func isGroupThread(kind table.ThreadType) bool {
	switch kind {
	case table.GROUP_THREAD,
		table.TINCAN_GROUP_DISAPPEARING,
		table.CARRIER_MESSAGING_GROUP,
		table.ENCRYPTED_OVER_WA_GROUP,
		table.COMMUNITY_GROUP,
		table.COMMUNITY_GROUP_UNJOINED,
		table.COMMUNITY_PRIVATE_HIDDEN_JOINED_THREAD,
		table.COMMUNITY_PRIVATE_HIDDEN_UNJOINED_THREAD,
		table.COMMUNITY_BROADCAST_JOINED_THREAD,
		table.COMMUNITY_BROADCAST_UNJOINED_THREAD,
		table.COMMUNITY_GROUP_INVITED_UNJOINED,
		table.DISCOVERABLE_PUBLIC_CHAT,
		table.DISCOVERABLE_PUBLIC_CHAT_UNJOINED,
		table.DISCOVERABLE_PUBLIC_BROADCAST_CHAT,
		table.DISCOVERABLE_PUBLIC_BROADCAST_CHAT_UNJOINED,
		table.DISCOVERABLE_PUBLIC_CHAT_V2,
		table.DISCOVERABLE_PUBLIC_CHAT_V2_UNJOINED,
		table.XAC_GROUP:
		return true
	default:
		return false
	}
}

// isIndividualChat reports a stored one-to-one chat. A roster is never
// written onto one.
func (s *Syncer) isIndividualChat(ctx context.Context, chatID string) bool {
	chat, err := s.store.Chat(ctx, chatID)
	return err == nil && chat != nil && chat.Kind == "individual"
}
