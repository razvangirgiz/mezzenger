package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

const maxLabelLen = 32

// NormalizeLabel folds a tag to lowercase, turns spaces into hyphens, and
// keeps ASCII letters, digits, hyphens and underscores. The stored form is
// what list_chats matches. Letters with diacritics are rejected so a Romanian
// word is not stored as a different tag than the ASCII form.
func NormalizeLabel(raw string) (string, error) {
	raw = strings.ToLower(strings.TrimSpace(raw))
	raw = strings.Join(strings.Fields(raw), "-")
	raw = strings.Trim(raw, "-")
	if raw == "" {
		return "", errors.New("label is empty; pass a short tag such as adopters, leads or personal")
	}
	for _, r := range raw {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '-':
		default:
			return "", fmt.Errorf("label %q: use ASCII letters, digits, hyphens and underscores, for example adopters", raw)
		}
	}
	if len(raw) > maxLabelLen {
		return "", fmt.Errorf("label %q is longer than %d characters", raw, maxLabelLen)
	}
	return raw, nil
}

// SetChatLabel adds a label to a chat. Adding it again changes nothing.
// The returned list is every label on the chat, sorted.
func (s *Store) SetChatLabel(ctx context.Context, chatID, label string) ([]string, error) {
	label, err := NormalizeLabel(label)
	if err != nil {
		return nil, err
	}
	if _, err = s.Chat(ctx, chatID); err != nil {
		return nil, err
	}
	if _, err = s.db.ExecContext(ctx, `INSERT OR IGNORE INTO chat_labels (chat_id, label) VALUES (?, ?)`, chatID, label); err != nil {
		return nil, err
	}
	return s.ChatLabels(ctx, chatID)
}

// RemoveChatLabel drops a label. Removing a label that is not set is a no-op
// when the chat exists.
func (s *Store) RemoveChatLabel(ctx context.Context, chatID, label string) ([]string, error) {
	label, err := NormalizeLabel(label)
	if err != nil {
		return nil, err
	}
	if _, err = s.Chat(ctx, chatID); err != nil {
		return nil, err
	}
	if _, err = s.db.ExecContext(ctx, `DELETE FROM chat_labels WHERE chat_id = ? AND label = ?`, chatID, label); err != nil {
		return nil, err
	}
	return s.ChatLabels(ctx, chatID)
}

// ChatLabels returns the chat's labels, sorted. A chat with none returns an
// empty slice.
func (s *Store) ChatLabels(ctx context.Context, chatID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT label FROM chat_labels WHERE chat_id = ? ORDER BY label`, chatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var label string
		if err = rows.Scan(&label); err != nil {
			return nil, err
		}
		out = append(out, label)
	}
	return out, rows.Err()
}

func (s *Store) attachLabels(ctx context.Context, chats []Chat) error {
	if len(chats) == 0 {
		return nil
	}
	args := make([]any, len(chats))
	placeholders := make([]string, len(chats))
	index := make(map[string]int, len(chats))
	for i, c := range chats {
		args[i] = c.ID
		placeholders[i] = "?"
		index[c.ID] = i
	}
	rows, err := s.db.QueryContext(ctx, `SELECT chat_id, label FROM chat_labels WHERE chat_id IN (`+strings.Join(placeholders, ",")+`) ORDER BY label`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var chatID, label string
		if err = rows.Scan(&chatID, &label); err != nil {
			return err
		}
		i, ok := index[chatID]
		if !ok {
			continue
		}
		chats[i].Labels = append(chats[i].Labels, label)
	}
	return rows.Err()
}
