package store

import (
	"context"
	"database/sql"
	"image"
	_ "image/gif"  // register the GIF header decoder
	_ "image/jpeg" // register the JPEG header decoder
	_ "image/png"  // register the PNG header decoder
	"io"
	"os"
	"strings"
)

const attachmentColumns = `chat_id, message_id, ordinal, path, mime, filename, size, kind, width, height`

func scanAttachment(sc scanner) (Attachment, error) {
	var a Attachment
	err := sc.Scan(&a.ChatID, &a.MessageID, &a.Ordinal, &a.Path, &a.Mime, &a.Filename, &a.Size, &a.Kind, &a.Width, &a.Height)
	return a, err
}

func addAttachmentDimensions(tx *sql.Tx) error {
	for _, col := range []string{"width", "height"} {
		has, err := hasColumnTx(tx, "attachments", col)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		if _, err = tx.Exec(`ALTER TABLE attachments ADD COLUMN ` + col + ` INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	return nil
}

func hasColumnTx(tx *sql.Tx, table, column string) (bool, error) {
	var n int
	err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&n)
	return n > 0, err
}

// ImageDimensions reads an image header and returns its size in pixels. It
// reads only the header, not the pixels. Formats other than JPEG, PNG and GIF
// return zeros.
func ImageDimensions(r io.Reader) (width, height int) {
	cfg, _, err := image.DecodeConfig(r)
	if err != nil {
		return 0, 0
	}
	return cfg.Width, cfg.Height
}

// fileImageDimensions is ImageDimensions for a stored file. It is used when a
// file was saved before dimensions were recorded.
func fileImageDimensions(path, mime string) (int, int) {
	if path == "" || !strings.HasPrefix(mime, "image/") {
		return 0, 0
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	return ImageDimensions(f)
}

// MessageKey names one message.
type MessageKey struct {
	ChatID    string
	MessageID string
}

// AttachmentsForMessages returns the stored files for a set of messages,
// keyed by message, each list in album order. Messages with no stored file
// are absent. An image saved before dimensions were recorded gets them from
// its file header, without a write.
func (s *Store) AttachmentsForMessages(ctx context.Context, keys []MessageKey) (map[MessageKey][]Attachment, error) {
	out := map[MessageKey][]Attachment{}
	byChat := map[string][]string{}
	seen := map[MessageKey]bool{}
	for _, k := range keys {
		if k.ChatID == "" || k.MessageID == "" || seen[k] {
			continue
		}
		seen[k] = true
		byChat[k.ChatID] = append(byChat[k.ChatID], k.MessageID)
	}
	for chatID, ids := range byChat {
		for start := 0; start < len(ids); start += 400 {
			end := min(start+400, len(ids))
			part := ids[start:end]
			args := make([]any, 0, len(part)+1)
			args = append(args, chatID)
			for _, id := range part {
				args = append(args, id)
			}
			rows, err := s.db.QueryContext(ctx, `
				SELECT `+attachmentColumns+` FROM attachments
				WHERE chat_id = ? AND message_id IN (`+placeholders(len(part))+`)
				ORDER BY message_id, ordinal`, args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				a, err := scanAttachment(rows)
				if err != nil {
					rows.Close()
					return nil, err
				}
				if a.Width == 0 && a.Height == 0 {
					a.Width, a.Height = fileImageDimensions(a.Path, a.Mime)
				}
				k := MessageKey{ChatID: a.ChatID, MessageID: a.MessageID}
				out[k] = append(out[k], a)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}
