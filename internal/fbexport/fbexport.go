// Package fbexport imports a Facebook "Download Your Information" archive of
// Messenger conversations into the local store. It also reads the flatter
// per-conversation JSON format used by several Messenger export tools.
//
// The archive has no message ids and no thread ids, so both are derived here.
// A chat is identified by its thread_path (for example inbox/ana_123), and a
// message by its timestamp plus its sender, with a numeric suffix when one
// sender wrote several messages in the same millisecond. Re-importing the same
// archive updates messages in place instead of duplicating them.
package fbexport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

// Options configures an import.
type Options struct {
	// Root is the export root, its messages directory, or the directory that
	// contains messages.
	Root string
	// Me is the Facebook display name of the archive owner. It is required:
	// the export does not mark which messages the owner sent.
	Me string
	// Log receives progress lines. Optional.
	Log func(format string, args ...any)
}

// Stats describes what an import wrote.
type Stats struct {
	Threads      int
	Chats        int
	Messages     int
	FromMe       int
	Contacts     int
	Participants int
	Skipped      int
}

type threadDir struct {
	dir  string
	path string // slash separated, relative to the messages directory
}

// Import reads the archive under opts.Root and writes it to st. It accepts the
// official Download Your Information layout and a folder of per-conversation
// JSON files.
func Import(ctx context.Context, st *store.Store, opts Options) (Stats, error) {
	me := strings.TrimSpace(opts.Me)
	if me == "" {
		return Stats{}, errors.New("the archive owner's name is required: pass -me \"Your Facebook name\"")
	}
	info, err := os.Stat(opts.Root)
	if err != nil {
		return Stats{}, fmt.Errorf("open archive %s: %w", opts.Root, err)
	}
	if !info.IsDir() {
		return Stats{}, fmt.Errorf("%s is not a directory", opts.Root)
	}
	logf := opts.Log
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if dir, err := findMessagesDir(opts.Root); err == nil {
		return importOfficial(ctx, st, dir, me, logf)
	}
	if dir, files, err := findFlatArchive(opts.Root); err == nil {
		return importFlat(ctx, st, dir, files, me, logf)
	}
	return Stats{}, fmt.Errorf("no supported Messenger archive under %s: expected a messages directory or per-conversation JSON files", opts.Root)
}

func importOfficial(ctx context.Context, st *store.Store, root, me string, logf func(string, ...any)) (Stats, error) {
	var stats Stats
	threads, err := findThreads(root)
	if err != nil {
		return stats, err
	}
	stats.Threads = len(threads)
	if len(threads) == 0 {
		return stats, fmt.Errorf("no Messenger threads with message files found under %s", root)
	}

	// Reject a wrong owner name before writing anything, so a typo cannot
	// import the archive with every message marked as received.
	names, err := scanParticipants(threads)
	if err != nil {
		return stats, err
	}
	if !containsName(names, me) {
		return stats, fmt.Errorf("no participant named %q in %s; names in the archive: %s",
			me, root, sampleNames(names))
	}

	contacts := map[string]bool{}
	for _, td := range threads {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		th, skipped, err := loadThread(td)
		if err != nil {
			return stats, fmt.Errorf("%s: %w", td.path, err)
		}
		stats.Skipped += skipped
		if len(th.Messages) == 0 {
			logf("skip %s: no messages", td.path)
			continue
		}
		data := officialThreadData(td, th, me)
		written, err := writeThread(ctx, st, data, me, contacts, logf)
		if err != nil {
			return stats, fmt.Errorf("%s: %w", td.path, err)
		}
		stats.Chats++
		stats.Messages += written.Messages
		stats.FromMe += written.FromMe
		stats.Participants += written.Participants
	}
	stats.Contacts = len(contacts)
	if stats.FromMe == 0 {
		return stats, fmt.Errorf("no message was sent by %q; check -me against the names in the archive", me)
	}
	return stats, nil
}

// DetectMe counts how many threads each participant appears in. The owner is
// usually the name in every thread, so a unique maximum is a good suggestion.
// The name is empty when the maximum is shared by several people or when the
// archive has no participants.
func DetectMe(root string) (name string, counts map[string]int, threads int, err error) {
	info, statErr := os.Stat(root)
	if statErr != nil {
		return "", nil, 0, fmt.Errorf("open archive %s: %w", root, statErr)
	}
	if !info.IsDir() {
		return "", nil, 0, fmt.Errorf("%s is not a directory", root)
	}
	if dir, err := findMessagesDir(root); err == nil {
		dirs, err := findThreads(dir)
		if err != nil {
			return "", nil, 0, err
		}
		counts = map[string]int{}
		for _, td := range dirs {
			names, err := participantsOf(td)
			if err != nil {
				return "", nil, 0, err
			}
			addNames(counts, names)
		}
		return pickOwner(counts, len(dirs))
	}
	if _, files, err := findFlatArchive(root); err == nil {
		counts = map[string]int{}
		for _, file := range files {
			names, err := readFlatParticipants(file)
			if err != nil {
				return "", nil, 0, fmt.Errorf("%s: %w", filepath.Base(file), err)
			}
			addNames(counts, names)
		}
		return pickOwner(counts, len(files))
	}
	return "", nil, 0, fmt.Errorf("no supported Messenger archive under %s", root)
}

func addNames(counts map[string]int, names []string) {
	seen := map[string]bool{}
	for _, n := range names {
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		counts[n]++
	}
}

func pickOwner(counts map[string]int, threads int) (string, map[string]int, int, error) {
	name := ""
	best := 0
	for n, c := range counts {
		switch {
		case c > best:
			best, name = c, n
		case c == best && n != name:
			name = "" // ambiguous
		}
	}
	return name, counts, threads, nil
}

func findMessagesDir(root string) (string, error) {
	root = filepath.Clean(root)
	info, err := os.Stat(root)
	if err != nil {
		return "", fmt.Errorf("open export %s: %w", root, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", root)
	}
	candidates := []string{
		root,
		filepath.Join(root, "messages"),
		filepath.Join(root, "your_activity_across_facebook", "messages"),
	}
	for _, c := range candidates {
		if looksLikeMessagesDir(c) {
			return c, nil
		}
	}
	// Some exports nest the folder deeper. Walk a short distance, skipping the
	// media directories that can hold hundreds of thousands of files.
	var found string
	rootDepth := strings.Count(filepath.ToSlash(root), "/")
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		name := d.Name()
		if p != root && (name == "photos" || name == "videos" || name == "files" ||
			name == "audio" || name == "gifs" || name == "stickers") {
			return fs.SkipDir
		}
		if strings.Count(filepath.ToSlash(p), "/")-rootDepth > 3 {
			return fs.SkipDir
		}
		if looksLikeMessagesDir(p) {
			found = p
			return fs.SkipAll
		}
		return nil
	})
	if found != "" {
		return found, nil
	}
	return "", fmt.Errorf("no messages folder under %s; pass the export root or its messages directory", root)
}

func looksLikeMessagesDir(dir string) bool {
	for _, cat := range []string{"inbox", "archived_threads", "message_requests", "filtered_threads"} {
		if info, err := os.Stat(filepath.Join(dir, cat)); err == nil && info.IsDir() {
			return true
		}
	}
	return false
}

var messageFileRE = regexp.MustCompile(`^message_(\d+)\.json$`)

func findThreads(messagesDir string) ([]threadDir, error) {
	entries, err := os.ReadDir(messagesDir)
	if err != nil {
		return nil, err
	}
	var out []threadDir
	for _, cat := range entries {
		if !cat.IsDir() {
			continue
		}
		switch cat.Name() {
		case "photos", "videos", "files", "audio", "gifs", "stickers":
			continue
		}
		catDir := filepath.Join(messagesDir, cat.Name())
		if hasMessageFiles(catDir) {
			out = append(out, threadDir{dir: catDir, path: cat.Name()})
			continue
		}
		subs, err := os.ReadDir(catDir)
		if err != nil {
			continue
		}
		for _, sub := range subs {
			if !sub.IsDir() {
				continue
			}
			dir := filepath.Join(catDir, sub.Name())
			if hasMessageFiles(dir) {
				out = append(out, threadDir{dir: dir, path: cat.Name() + "/" + sub.Name()})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].path < out[j].path })
	return out, nil
}

func hasMessageFiles(dir string) bool {
	files, err := messageFiles(dir)
	return err == nil && len(files) > 0
}

func messageFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	type numbered struct {
		n int
		p string
	}
	var numberedFiles []numbered
	plain := ""
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if name == "message.json" {
			plain = filepath.Join(dir, name)
			continue
		}
		m := messageFileRE.FindStringSubmatch(name)
		if m == nil {
			continue
		}
		n, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		numberedFiles = append(numberedFiles, numbered{n: n, p: filepath.Join(dir, name)})
	}
	if len(numberedFiles) == 0 {
		if plain == "" {
			return nil, nil
		}
		return []string{plain}, nil
	}
	sort.Slice(numberedFiles, func(i, j int) bool { return numberedFiles[i].n < numberedFiles[j].n })
	out := make([]string, len(numberedFiles))
	for i, f := range numberedFiles {
		out[i] = f.p
	}
	return out, nil
}

func participantsOf(td threadDir) ([]string, error) {
	files, err := messageFiles(td.dir)
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		names, err := readParticipants(file)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", filepath.Base(file), err)
		}
		if len(names) > 0 {
			return names, nil
		}
	}
	return nil, nil
}

// readParticipants streams the top level object until it finds "participants",
// so the messages do not have to be decoded for the pre-scan.
func readParticipants(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("not a JSON object")
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := keyTok.(string)
		if key == "participants" {
			var ps []participantJSON
			if err := dec.Decode(&ps); err != nil {
				return nil, err
			}
			names := make([]string, 0, len(ps))
			for _, p := range ps {
				if name := strings.TrimSpace(fixEncoding(p.Name)); name != "" {
					names = append(names, name)
				}
			}
			return names, nil
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func scanParticipants(threads []threadDir) ([]string, error) {
	var all []string
	for _, td := range threads {
		names, err := participantsOf(td)
		if err != nil {
			return nil, err
		}
		all = append(all, names...)
	}
	return all, nil
}

func containsName(names []string, want string) bool {
	for _, n := range names {
		if n == want {
			return true
		}
	}
	return false
}

func sampleNames(names []string) string {
	seen := map[string]bool{}
	var out []string
	for _, n := range names {
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	sort.Strings(out)
	if len(out) > 8 {
		out = out[:8]
		out = append(out, "...")
	}
	if len(out) == 0 {
		return "(none)"
	}
	return strings.Join(out, ", ")
}

type participantJSON struct {
	Name string `json:"name"`
}

type mediaJSON struct {
	URI               string `json:"uri"`
	CreationTimestamp int64  `json:"creation_timestamp"`
}

type shareJSON struct {
	Link                 string `json:"link"`
	ShareText            string `json:"share_text"`
	OriginalContentOwner string `json:"original_content_owner"`
}

type reactionJSON struct {
	Reaction string `json:"reaction"`
	Actor    string `json:"actor"`
}

type messageJSON struct {
	SenderName  string         `json:"sender_name"`
	TimestampMS int64          `json:"timestamp_ms"`
	Content     string         `json:"content"`
	Type        string         `json:"type"`
	IsUnsent    bool           `json:"is_unsent"`
	Photos      []mediaJSON    `json:"photos"`
	Videos      []mediaJSON    `json:"videos"`
	AudioFiles  []mediaJSON    `json:"audio_files"`
	Files       []mediaJSON    `json:"files"`
	Gifs        []mediaJSON    `json:"gifs"`
	Sticker     *mediaJSON     `json:"sticker"`
	Reactions   []reactionJSON `json:"reactions"`
	Share       *shareJSON     `json:"share"`
}

type threadJSON struct {
	Participants       []participantJSON `json:"participants"`
	Messages           []messageJSON     `json:"messages"`
	Title              string            `json:"title"`
	IsStillParticipant bool              `json:"is_still_participant"`
	ThreadPath         string            `json:"thread_path"`
	ThreadType         string            `json:"thread_type"`
}

type reaction struct {
	Actor string
	Emoji string
}

type message struct {
	ID        string
	Sender    string
	TS        int64
	Text      string
	Kind      string
	Reactions []reaction
}

type thread struct {
	Participants []string
	Title        string
	ThreadPath   string
	ThreadType   string
	Messages     []message
}

func loadThread(td threadDir) (*thread, int, error) {
	files, err := messageFiles(td.dir)
	if err != nil {
		return nil, 0, err
	}
	out := &thread{}
	seen := map[string]bool{}
	skipped := 0
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, 0, err
		}
		var payload threadJSON
		if err = json.Unmarshal(data, &payload); err != nil {
			return nil, 0, fmt.Errorf("%s: %w", filepath.Base(file), err)
		}
		fixThreadEncoding(&payload)
		if out.ThreadPath == "" {
			out.ThreadPath = strings.TrimSpace(payload.ThreadPath)
		}
		if out.Title == "" {
			out.Title = strings.TrimSpace(payload.Title)
		}
		if out.ThreadType == "" {
			out.ThreadType = strings.TrimSpace(payload.ThreadType)
		}
		for _, p := range payload.Participants {
			name := strings.TrimSpace(p.Name)
			if name != "" && !seen[name] {
				seen[name] = true
				out.Participants = append(out.Participants, name)
			}
		}
		for _, m := range payload.Messages {
			if m.TimestampMS <= 0 {
				skipped++
				continue
			}
			sender := strings.TrimSpace(m.SenderName)
			if sender == "" {
				sender = "Facebook User"
			}
			text := strings.TrimSpace(m.Content)
			kind := messageKind(m)
			if kind == "unsent" {
				text = ""
			} else if text == "" && m.Share != nil {
				text = strings.TrimSpace(m.Share.Link)
				if text == "" {
					text = strings.TrimSpace(m.Share.ShareText)
				}
			}
			reactions := make([]reaction, 0, len(m.Reactions))
			for _, r := range m.Reactions {
				actor := strings.TrimSpace(fixEncoding(r.Actor))
				emoji := strings.TrimSpace(fixEncoding(r.Reaction))
				if actor != "" && emoji != "" {
					reactions = append(reactions, reaction{Actor: actor, Emoji: emoji})
				}
			}
			out.Messages = append(out.Messages, message{
				Sender:    sender,
				TS:        m.TimestampMS,
				Text:      text,
				Kind:      kind,
				Reactions: reactions,
			})
		}
	}
	if len(out.Participants) == 0 {
		seen = map[string]bool{}
		for _, m := range out.Messages {
			if !seen[m.Sender] {
				seen[m.Sender] = true
				out.Participants = append(out.Participants, m.Sender)
			}
		}
	}
	assignIDs(out.Messages)
	return out, skipped, nil
}

// assignIDs orders messages by time and derives a stable id from the timestamp
// and sender, with a numeric suffix for messages sent in the same millisecond.
// The suffix is the same string another sender can have as their whole id
// ("Ana" twice and "Ana 2" once, both at the same millisecond, both want
// 1000-ana-2). The later message keeps the historical id, because that is the
// row a previous import left behind. The earlier one gets a '#' marker, which
// slug() never produces, so the two messages both survive a re-import.
func assignIDs(msgs []message) {
	sort.SliceStable(msgs, func(i, j int) bool {
		a, b := msgs[i], msgs[j]
		switch {
		case a.TS != b.TS:
			return a.TS < b.TS
		case a.Sender != b.Sender:
			return a.Sender < b.Sender
		case a.Text != b.Text:
			return a.Text < b.Text
		default:
			return a.Kind < b.Kind
		}
	})
	provisional := make([]string, len(msgs))
	seen := map[string]int{}
	slugs := map[string]string{}
	for i := range msgs {
		sender := msgs[i].Sender
		slugged, ok := slugs[sender]
		if !ok {
			slugged = slug(sender)
			slugs[sender] = slugged
		}
		base := strconv.FormatInt(msgs[i].TS, 10) + "-" + slugged
		seen[base]++
		id := base
		if seen[base] > 1 {
			id = fmt.Sprintf("%s-%d", base, seen[base])
		}
		provisional[i] = id
	}
	owner := make(map[string]int, len(msgs))
	for i, id := range provisional {
		owner[id] = i
	}
	used := make(map[string]bool, len(msgs))
	for id := range owner {
		used[id] = true
	}
	for i := range msgs {
		id := provisional[i]
		if owner[id] == i {
			msgs[i].ID = id
			continue
		}
		alt := disambiguateID(id, used)
		msgs[i].ID = alt
		used[alt] = true
	}
}

func disambiguateID(id string, used map[string]bool) string {
	for n := 2; ; n++ {
		cand := fmt.Sprintf("%s#%d", id, n)
		if !used[cand] {
			return cand
		}
	}
}

func messageKind(m messageJSON) string {
	switch {
	case m.IsUnsent:
		return "unsent"
	case len(m.Photos) > 0:
		return "photo"
	case len(m.Videos) > 0:
		return "video"
	case len(m.AudioFiles) > 0:
		return "audio"
	case len(m.Gifs) > 0:
		return "gif"
	case m.Sticker != nil:
		return "sticker"
	case len(m.Files) > 0:
		return "file"
	case m.Share != nil:
		return "link"
	}
	switch strings.ToLower(m.Type) {
	case "share":
		return "link"
	case "call":
		return "call"
	case "subscribe", "unsubscribe":
		return "system"
	}
	return "text"
}

type written struct {
	Messages     int
	FromMe       int
	Participants int
}

type threadData struct {
	ChatID       string
	Name         string
	Kind         string
	Participants []string
	Messages     []message
}

func officialThreadData(td threadDir, th *thread, me string) threadData {
	threadPath := strings.Trim(strings.TrimSpace(th.ThreadPath), "/")
	if threadPath == "" {
		threadPath = td.path
	}
	group := strings.Contains(strings.ToLower(th.ThreadType), "group") || len(th.Participants) > 2
	kind := "individual"
	if group {
		kind = "group"
	}
	others := make([]string, 0, len(th.Participants))
	for _, p := range th.Participants {
		if p != me {
			others = append(others, p)
		}
	}
	name := strings.TrimSpace(th.Title)
	if !group {
		switch {
		case len(others) > 0:
			name = others[0]
		case len(th.Participants) > 0:
			name = th.Participants[0]
		case name == "":
			name = "Unknown"
		}
	} else if name == "" {
		name = strings.Join(others, ", ")
		if name == "" {
			name = "Group chat"
		}
	}
	return threadData{
		ChatID:       "fb:" + threadPath,
		Name:         name,
		Kind:         kind,
		Participants: th.Participants,
		Messages:     th.Messages,
	}
}

func writeThread(ctx context.Context, st *store.Store, data threadData, me string,
	contacts map[string]bool, logf func(string, ...any)) (written, error) {
	var w written
	last := data.Messages[len(data.Messages)-1].TS
	// The archive carries no read state. Treat imported history as read so the
	// first catch_up shows real new work instead of years of old messages.
	if err := st.UpsertChat(ctx, store.Chat{
		ID:           data.ChatID,
		Kind:         data.Kind,
		Name:         data.Name,
		LastActivity: last,
		LastRead:     last,
	}); err != nil {
		return w, err
	}

	for _, p := range data.Participants {
		id, display := contactFor(p)
		if err := st.UpsertContact(ctx, id, display); err != nil {
			return w, err
		}
		contacts[id] = true
	}
	participantContacts := make([]store.Contact, 0, len(data.Participants))
	seen := map[string]bool{}
	for _, p := range data.Participants {
		id, display := contactFor(p)
		if seen[id] {
			continue
		}
		seen[id] = true
		participantContacts = append(participantContacts, store.Contact{ID: id, Name: display, Kind: "contact"})
	}
	if err := st.UpsertParticipants(ctx, data.ChatID, participantContacts); err != nil {
		return w, err
	}
	w.Participants = len(participantContacts)

	batch := make([]store.Message, 0, 500)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if err := st.UpsertMessages(ctx, batch); err != nil {
			return err
		}
		batch = batch[:0]
		return nil
	}
	senderIDs := map[string]string{}
	senderIDFor := func(name string) string {
		id, ok := senderIDs[name]
		if !ok {
			id, _ = contactFor(name)
			senderIDs[name] = id
		}
		return id
	}
	for _, m := range data.Messages {
		senderID := senderIDFor(m.Sender)
		if senderID != "" && !contacts[senderID] {
			if err := st.UpsertContact(ctx, senderID, m.Sender); err != nil {
				return w, err
			}
			contacts[senderID] = true
		}
		fromMe := m.Sender == me
		batch = append(batch, store.Message{
			ChatID:   data.ChatID,
			ID:       m.ID,
			SenderID: senderID,
			FromMe:   fromMe,
			TS:       m.TS,
			Text:     m.Text,
			Kind:     m.Kind,
		})
		w.Messages++
		if fromMe {
			w.FromMe++
		}
		if len(batch) == cap(batch) {
			if err := flush(); err != nil {
				return w, err
			}
		}
	}
	if err := flush(); err != nil {
		return w, err
	}
	reactions := make([]store.Reaction, 0, 500)
	for _, m := range data.Messages {
		for _, r := range m.Reactions {
			reactions = append(reactions, store.Reaction{
				ChatID: data.ChatID, MessageID: m.ID, SenderID: senderIDFor(r.Actor), Emoji: r.Emoji, TS: m.TS,
			})
			if len(reactions) == cap(reactions) {
				if err := st.UpsertReactions(ctx, reactions); err != nil {
					return w, err
				}
				reactions = reactions[:0]
			}
		}
	}
	if err := st.UpsertReactions(ctx, reactions); err != nil {
		return w, err
	}
	logf("import %s: %s, %d messages (%d from you)", data.ChatID, data.Name, w.Messages, w.FromMe)
	return w, nil
}

func contactFor(name string) (id, display string) {
	display = strings.TrimSpace(name)
	if display == "" {
		display = "Facebook User"
	}
	return "p:" + slug(display), display
}

func slug(name string) string {
	f := store.Fold(name)
	var b strings.Builder
	lastDash := false
	for _, r := range f {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			lastDash = false
		case b.Len() > 0 && !lastDash:
			b.WriteByte('-')
			lastDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		out = "unknown"
	}
	if r := []rune(out); len(r) > 48 {
		out = string(r[:48])
	}
	return out
}

// fixEncoding repairs the double encoding used by Facebook export files: each
// UTF-8 byte is stored as its own Latin-1 code point, so "Bună" arrives as
// "Bun\u00c4\u0083". Strings that are already valid UTF-8 are left alone.
func fixEncoding(s string) string {
	if s == "" {
		return s
	}
	ascii := true
	for _, r := range s {
		if r > 0xFF {
			return s
		}
		if r > 0x7F {
			ascii = false
		}
	}
	if ascii {
		return s
	}
	raw := make([]byte, 0, len(s))
	for _, r := range s {
		raw = append(raw, byte(r))
	}
	if !utf8.Valid(raw) {
		return s
	}
	return string(raw)
}

func fixThreadEncoding(t *threadJSON) {
	t.Title = fixEncoding(t.Title)
	t.ThreadPath = fixEncoding(t.ThreadPath)
	for i := range t.Participants {
		t.Participants[i].Name = fixEncoding(t.Participants[i].Name)
	}
	for i := range t.Messages {
		m := &t.Messages[i]
		m.SenderName = fixEncoding(m.SenderName)
		m.Content = fixEncoding(m.Content)
		if m.Share != nil {
			m.Share.Link = fixEncoding(m.Share.Link)
			m.Share.ShareText = fixEncoding(m.Share.ShareText)
		}
		for j := range m.Reactions {
			m.Reactions[j].Reaction = fixEncoding(m.Reactions[j].Reaction)
			m.Reactions[j].Actor = fixEncoding(m.Reactions[j].Actor)
		}
	}
}
