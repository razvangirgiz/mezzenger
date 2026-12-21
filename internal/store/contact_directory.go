package store

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// A directory is a read-time view. It never writes aliases or changes a chat's
// live address. A p: slug is derived from display text and can have homonyms.
type contactDirectory struct {
	people      map[string]Contact
	aliases     map[string][]ContactEvidence
	tags        map[string][]string
	blocked     map[string]bool
	hiddenChats map[string]bool
	linked      map[string][]string // chat -> visible direct chats of the same stable peer
}

func (s *Store) readDirectory(ctx context.Context) (*contactDirectory, error) {
	rules, err := s.TagChatRules(ctx)
	if err != nil {
		return nil, err
	}
	own, err := ownContactIDs(ctx, s.db)
	if err != nil {
		return nil, err
	}
	d := &contactDirectory{
		people: map[string]Contact{}, aliases: map[string][]ContactEvidence{}, tags: map[string][]string{},
		blocked: rules.PrivateContacts, hiddenChats: rules.PrivateChats, linked: map[string][]string{},
	}
	for id := range rules.NoCatchupChats {
		d.hiddenChats[id] = true
	}
	for id := range own {
		d.blocked[s.CanonicalContactID(id)] = true
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.id,c.name,COALESCE(t.tag,'') FROM contacts c
		LEFT JOIN contact_tags t ON t.contact_id=c.id ORDER BY c.id,t.tag`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name, tag string
		if err := rows.Scan(&id, &name, &tag); err != nil {
			return nil, err
		}
		d.people[id] = Contact{ID: id, Name: name, Kind: "contact"}
		if tag != "" {
			d.tags[id] = append(d.tags[id], tag)
		}
		if tag == "no-catchup" || tag == "no_catchup" || tag == "private" {
			d.blocked[id] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.readDirectoryChats(ctx, d, own); err != nil {
		return nil, err
	}
	rows, err = s.db.QueryContext(ctx, `SELECT alias_id,contact_id FROM contact_aliases ORDER BY alias_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var alias, id string
		if err := rows.Scan(&alias, &id); err != nil {
			return nil, err
		}
		if _, ok := d.people[id]; ok {
			d.aliases[id] = append(d.aliases[id], ContactEvidence{Kind: "alias", Text: alias})
		}
	}
	return d, rows.Err()
}

func (s *Store) readDirectoryChats(ctx context.Context, d *contactDirectory, own map[string]bool) error {
	// Check every incoming author even if this import has a roster. A
	// single participant row or the first message can hide a conflict.
	rows, err := s.db.QueryContext(ctx, `
		WITH peers(chat_id,person) AS (
			SELECT cp.chat_id,cp.contact_id FROM chat_participants cp
				JOIN chats ch ON ch.id=cp.chat_id AND ch.kind='individual'
			UNION
			SELECT m.chat_id,m.sender_id FROM messages m
				JOIN chats ch ON ch.id=m.chat_id AND ch.kind='individual'
				WHERE m.from_me=0 AND m.sender_id!='' AND m.kind NOT IN ('system','unsent')
		)
		SELECT c.id,c.name,c.kind,c.fb_thread_key,COALESCE(p.person,'')
		FROM chats c LEFT JOIN peers p ON p.chat_id=c.id
		ORDER BY c.last_activity DESC,c.id,p.person`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var id, name, kind string
	var key int64
	var peers []string
	byPeer := map[string][]string{}
	hidden := map[string]bool{}
	add := func(p string) {
		p = s.CanonicalContactID(p)
		if p != "" && !own[p] && !slices.Contains(peers, p) {
			peers = append(peers, p)
		}
	}
	finish := func() {
		if id == "" {
			return
		}
		if kind == "group" {
			delete(d.people, id)
			if !d.hiddenChats[id] && name != "" {
				d.people[id] = Contact{ID: id, Name: name, ChatID: id, Kind: "group"}
			}
			return
		}
		if kind != "individual" {
			return
		}
		if _, ok := d.people[id]; ok {
			add(id)
		}
		if live := chatNumericID(id, 0); live != "" {
			add("fbp:" + live)
		}
		if key > 0 {
			add("fbp:" + strconv.FormatInt(key, 10))
		}
		for _, p := range peers {
			if d.blocked[p] {
				d.hiddenChats[id] = true
			}
		}
		// In old name-only exports without outgoing messages, the roster
		// can still contain the owner. Never guess through conflicting
		// numeric identities.
		conflict := len(peers) > 1 && slices.ContainsFunc(peers, func(id string) bool { return contactNumericID(id) != "" })
		for _, p := range peers {
			if d.hiddenChats[id] {
				hidden[p] = true
				continue
			}
			c, ok := d.people[p]
			if conflict {
				continue
			}
			if ok && (c.ChatID == "" || p == id) {
				c.ChatID = id
				d.people[p] = c
			}
			// A shared roster or conflicting live key proves no identity.
			if len(peers) != 1 {
				continue
			}
			if !strings.HasPrefix(p, "p:") && !PlaceholderPersonName(name, contactNumericID(p)) && name != c.Name {
				d.aliases[p] = append(d.aliases[p], ContactEvidence{Kind: "alias", Text: name, SourceChatID: id})
			}
			if n, err := strconv.ParseInt(contactNumericID(p), 10, 64); err == nil && n > 0 {
				byPeer[p] = append(byPeer[p], id)
			}
		}
	}
	for rows.Next() {
		var next, title, k, participant string
		var thread int64
		if err := rows.Scan(&next, &title, &k, &thread, &participant); err != nil {
			return err
		}
		if next != id {
			finish()
			id, name, kind, key = next, title, k, thread
			peers = nil
		}
		add(participant)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	finish()
	for p, c := range d.people {
		if d.blocked[p] || (hidden[p] && c.ChatID == "") {
			delete(d.people, p)
			d.blocked[p] = true
		}
	}
	for _, ids := range byPeer {
		if len(ids) > 1 {
			for _, chat := range ids {
				d.linked[chat] = ids
			}
		}
	}
	return nil
}

// ExpandSearchChats only adds visible, confirmed sibling threads to the
// caller's exact selection. Even a hidden chat explicitly read stays isolated.
func (s *Store) ExpandSearchChats(ctx context.Context, ids []string) ([]string, error) {
	d, err := s.readDirectory(ctx)
	if err != nil {
		return nil, err
	}
	all := slices.Clone(ids)
	for _, id := range ids {
		all = append(all, d.linked[id]...)
	}
	return uniqueNonEmpty(all), nil
}

type nameQuery struct {
	needle string
	forms  [][]string
}

func newNameQuery(name string) nameQuery {
	q := nameQuery{needle: Fold(strings.TrimSpace(name))}
	words := NameWords(name)
	for _, w := range words {
		if w == "lui" && len(words) > 1 {
			continue
		}
		forms := InflectionForms(w)
		for _, f := range forms {
			forms = append(forms, DiminutivesOf(f)...)
		}
		q.forms = append(q.forms, forms)
	}
	return q
}

func (q nameQuery) matchesWords(text string) bool {
	return q.containsTerms(NameWords(text))
}

func (q nameQuery) containsTerms(words []string) bool {
	if len(q.forms) == 0 {
		return false
	}
	for _, alts := range q.forms {
		if !slices.ContainsFunc(alts, func(a string) bool { return slices.Contains(words, a) }) {
			return false
		}
	}
	return true
}

func (d *contactDirectory) named(name, kind, tag string) ([]Contact, map[string]ContactEvidence) {
	q := newNameQuery(name)
	var direct, fuzzy []Contact
	evidence := map[string]ContactEvidence{}
	for _, id := range slices.Sorted(maps.Keys(d.people)) {
		c := d.people[id]
		if (kind != "" && c.Kind != kind) || (tag != "" && (c.Kind == "group" || !slices.Contains(d.tags[id], tag))) {
			continue
		}
		e := ContactEvidence{Kind: "name", Text: c.Name}
		switch {
		case name == "":
			e = ContactEvidence{Kind: "tag", Text: tag}
		case strings.Contains(Fold(c.Name), q.needle):
		case id == name:
			e = ContactEvidence{Kind: "id", Text: id}
		case q.matchesWords(c.Name):
			fuzzy = append(fuzzy, c)
			evidence[id] = e
			continue
		default:
			e = ContactEvidence{}
			for _, a := range d.aliases[id] {
				label := strings.TrimPrefix(a.Text, "p:")
				if a.Text == name || strings.Contains(Fold(label), q.needle) || q.matchesWords(label) {
					e = a
					break
				}
			}
			if e.Kind == "" {
				continue
			}
		}
		direct = append(direct, c)
		evidence[id] = e
	}
	sortContacts(direct)
	sortContacts(fuzzy)
	return append(direct, fuzzy...), evidence
}
