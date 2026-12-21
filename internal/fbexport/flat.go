package fbexport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

// flatThread is the shape of a folder of per-conversation JSON files, the kind
// produced by Messenger export tools that write one file per thread. It is not
// the official Download Your Information layout.
type flatThread struct {
	ThreadName   string        `json:"threadName"`
	Participants []string      `json:"participants"`
	Messages     []flatMessage `json:"messages"`
}

type flatMessage struct {
	SenderName string         `json:"senderName"`
	Text       string         `json:"text"`
	Timestamp  int64          `json:"timestamp"`
	Type       string         `json:"type"`
	IsUnsent   bool           `json:"isUnsent"`
	Media      []flatMedia    `json:"media"`
	Reactions  []reactionJSON `json:"reactions"`
}

type flatMedia struct {
	URI string `json:"uri"`
}

var archiveIDRE = regexp.MustCompile(`_(\d+)$`)

// findFlatArchive returns a folder of per-conversation JSON files and the files
// in it. The folder itself or a single subfolder may hold them.
func findFlatArchive(root string) (string, []string, error) {
	if files, ok := flatFilesIn(root); ok {
		return root, files, nil
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", nil, err
	}
	var dirs []string
	var files []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(root, e.Name())
		if f, ok := flatFilesIn(dir); ok {
			dirs = append(dirs, dir)
			files = f
		}
	}
	if len(dirs) == 1 {
		return dirs[0], files, nil
	}
	return "", nil, errors.New("no per-conversation JSON files")
}

func flatFilesIn(dir string) ([]string, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		files = append(files, filepath.Join(dir, e.Name()))
	}
	sort.Strings(files)
	for _, file := range files {
		if looksLikeFlatThread(file) {
			return files, true
		}
	}
	return nil, false
}

// looksLikeFlatThread peeks at the start of a file. The flat format puts
// participants before messages and uses camelCase field names, so the first
// few kilobytes are enough to tell it apart from other JSON.
func looksLikeFlatThread(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 8192)
	n, _ := f.Read(buf)
	head := string(buf[:n])
	return strings.Contains(head, `"participants"`) &&
		(strings.Contains(head, `"threadName"`) || strings.Contains(head, `"senderName"`))
}

func readFlatParticipants(path string) ([]string, error) {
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
			var names []string
			if err := dec.Decode(&names); err != nil {
				return nil, err
			}
			out := make([]string, 0, len(names))
			for _, n := range names {
				if name := strings.TrimSpace(fixEncoding(n)); name != "" {
					out = append(out, name)
				}
			}
			return out, nil
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func importFlat(ctx context.Context, st *store.Store, dir string, files []string, me string,
	logf func(string, ...any)) (Stats, error) {
	var stats Stats
	stats.Threads = len(files)
	if len(files) == 0 {
		return stats, fmt.Errorf("no per-conversation JSON files in %s", dir)
	}

	var names []string
	for _, file := range files {
		if info, err := os.Stat(file); err == nil && info.Size() == 0 {
			continue
		}
		ps, err := readFlatParticipants(file)
		if err != nil {
			return stats, fmt.Errorf("%s: %w", filepath.Base(file), err)
		}
		names = append(names, ps...)
	}
	if !containsName(names, me) {
		return stats, fmt.Errorf("no participant named %q in %s; names in the archive: %s",
			me, dir, sampleNames(names))
	}

	contacts := map[string]bool{}
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		if info, err := os.Stat(file); err == nil && info.Size() == 0 {
			logf("skip %s: empty file", filepath.Base(file))
			continue
		}
		data, skipped, err := loadFlatThread(file, me)
		if err != nil {
			return stats, fmt.Errorf("%s: %w", filepath.Base(file), err)
		}
		stats.Skipped += skipped
		if len(data.Messages) == 0 {
			logf("skip %s: no messages", filepath.Base(file))
			continue
		}
		w, err := writeThread(ctx, st, data, me, contacts, logf)
		if err != nil {
			return stats, fmt.Errorf("%s: %w", filepath.Base(file), err)
		}
		stats.Chats++
		stats.Messages += w.Messages
		stats.FromMe += w.FromMe
		stats.Participants += w.Participants
	}
	stats.Contacts = len(contacts)
	if stats.FromMe == 0 {
		return stats, fmt.Errorf("no message was sent by %q; check -me against the names in the archive", me)
	}
	return stats, nil
}

func loadFlatThread(file, me string) (threadData, int, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return threadData{}, 0, err
	}
	var payload flatThread
	if err = json.Unmarshal(data, &payload); err != nil {
		return threadData{}, 0, fmt.Errorf("parse: %w", err)
	}
	payload.ThreadName = fixEncoding(payload.ThreadName)

	seen := map[string]bool{}
	participants := make([]string, 0, len(payload.Participants))
	for _, p := range payload.Participants {
		name := strings.TrimSpace(fixEncoding(p))
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		participants = append(participants, name)
	}

	skipped := 0
	msgs := make([]message, 0, len(payload.Messages))
	for _, m := range payload.Messages {
		if m.Timestamp <= 0 {
			skipped++
			continue
		}
		sender := strings.TrimSpace(fixEncoding(m.SenderName))
		if sender == "" {
			sender = "Facebook User"
		}
		kind := flatMessageKind(m)
		text := strings.TrimSpace(fixEncoding(m.Text))
		if kind == "unsent" {
			text = ""
		}
		reactions := make([]reaction, 0, len(m.Reactions))
		for _, r := range m.Reactions {
			actor := strings.TrimSpace(fixEncoding(r.Actor))
			emoji := strings.TrimSpace(fixEncoding(r.Reaction))
			if actor != "" && emoji != "" {
				reactions = append(reactions, reaction{Actor: actor, Emoji: emoji})
			}
		}
		msgs = append(msgs, message{Sender: sender, TS: m.Timestamp, Text: text, Kind: kind, Reactions: reactions})
	}
	if len(participants) == 0 {
		for _, m := range msgs {
			if !seen[m.Sender] {
				seen[m.Sender] = true
				participants = append(participants, m.Sender)
			}
		}
	}
	assignIDs(msgs)

	base := strings.TrimSuffix(filepath.Base(file), ".json")
	chatID := "fb:archive:" + slug(base)
	if match := archiveIDRE.FindStringSubmatch(base); match != nil {
		chatID = "fb:archive:" + match[1]
	}
	others := make([]string, 0, len(participants))
	for _, p := range participants {
		if p != me {
			others = append(others, p)
		}
	}
	group := len(participants) > 2
	kind := "individual"
	if group {
		kind = "group"
	}
	name := strings.TrimSpace(payload.ThreadName)
	if !group {
		switch {
		case len(others) > 0:
			name = others[0]
		case len(participants) > 0:
			name = participants[0]
		case name == "":
			name = "Unknown"
		}
	} else if name == "" || name == base {
		name = strings.Join(others, ", ")
		if name == "" {
			name = "Group chat"
		}
	}
	return threadData{
		ChatID:       chatID,
		Name:         name,
		Kind:         kind,
		Participants: participants,
		Messages:     msgs,
	}, skipped, nil
}

func flatMessageKind(m flatMessage) string {
	if m.IsUnsent || strings.EqualFold(strings.TrimSpace(m.Type), "placeholder") {
		return "unsent"
	}
	switch strings.ToLower(strings.TrimSpace(m.Type)) {
	case "", "text":
		return "text"
	case "link":
		return "link"
	case "media", "image", "photo", "video":
		return "media"
	case "sticker":
		return "sticker"
	case "call":
		return "call"
	}
	return "other"
}
