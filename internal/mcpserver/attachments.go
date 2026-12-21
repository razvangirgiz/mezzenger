package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/mediaproc"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

const maxInlineAttachment = 5 << 20

type getAttachmentInput struct {
	ChatID     string   `json:"chat_id,omitempty" jsonschema:"Conversation id (or unambiguous contact/group name). Optional when message_id uniquely identifies a message."`
	MessageID  string   `json:"message_id,omitempty" jsonschema:"Message id from search, read_messages, or search_messages."`
	MessageIDs []string `json:"message_ids,omitempty" jsonschema:"Batch up to 8 message ids (each '<message_id>' or '<chat_id>/<message_id>') in one call. With detail='high', at most 4 unique messages."`
	Detail     string   `json:"detail,omitempty" jsonschema:"Image/view detail: 'standard' (default, up to 1024px / 110 KB) or 'high' (up to 2048px / 1.5 MB shared evenly across up to 4 messages)."`
	Pages      string   `json:"pages,omitempty" jsonschema:"1-based page/slide/part range for a single document, e.g. '1', '2-4', or '5-'. Not supported on multi-message batches."`
	Language   string   `json:"language,omitempty" jsonschema:"Optional language hint (e.g. 'ro', 'en') when transcribing a voice note locally."`
}

type mediaViewMeta struct {
	Kind            string `json:"kind"`
	Width           int    `json:"width,omitempty"`
	Height          int    `json:"height,omitempty"`
	Detail          string `json:"detail,omitempty"`
	OrigWidth       int    `json:"original_width,omitempty"`
	OrigHeight      int    `json:"original_height,omitempty"`
	Strips          int    `json:"strips,omitempty"`
	StripLayout     string `json:"strip_layout,omitempty"`
	DurationSeconds int    `json:"duration_seconds,omitempty"`
	FramesAt        []int  `json:"frames_at,omitempty"`
	Page            int    `json:"page,omitempty"`
}

type documentMeta struct {
	Format     string `json:"format"`
	PagesTotal int    `json:"pages_total,omitempty"`
	Pages      string `json:"pages,omitempty"`
	Unit       string `json:"unit,omitempty"`
	Truncated  bool   `json:"truncated,omitempty"`
	Chars      int    `json:"chars,omitempty"`
	Scanned    bool   `json:"scanned,omitempty"`
	Note       string `json:"note,omitempty"`
}

type getAttachmentItem struct {
	ChatID         string           `json:"chat_id,omitempty"`
	MessageID      string           `json:"message_id"`
	Error          string           `json:"error,omitempty"`
	Path           string           `json:"path,omitempty"`
	Mime           string           `json:"mime,omitempty"`
	Filename       string           `json:"filename,omitempty"`
	Kind           string           `json:"kind,omitempty"`
	Size           int64            `json:"size,omitempty"`
	Inline         bool             `json:"inline,omitempty"`
	Count          int              `json:"count,omitempty"`
	Attachments    []attachmentFile `json:"attachments,omitempty"`
	DownloadStatus string           `json:"download_status,omitempty"`
	View           *mediaViewMeta   `json:"view,omitempty"`
	Document       *documentMeta    `json:"document,omitempty"`
	DocumentText   string           `json:"document_text,omitempty"`
	Transcript     string           `json:"transcript,omitempty"`
}

type getAttachmentOutput struct {
	ChatID    string `json:"chat_id,omitempty"`
	MessageID string `json:"message_id,omitempty"`
	Path      string `json:"path,omitempty"`
	Mime      string `json:"mime,omitempty"`
	Filename  string `json:"filename,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Size      int64  `json:"size,omitempty"`
	Inline    bool   `json:"inline"`
	// Count and Attachments are set when the message has more than one file.
	// A single file keeps the fields above and omits the list.
	Count       int              `json:"count,omitempty"`
	Attachments []attachmentFile `json:"attachments,omitempty"`
	// DownloadStatus is set when some files are saved and the download of
	// the others is still pending or failed.
	DownloadStatus string              `json:"download_status,omitempty"`
	View           *mediaViewMeta      `json:"view,omitempty"`
	Document       *documentMeta       `json:"document,omitempty"`
	DocumentText   string              `json:"document_text,omitempty"`
	Transcript     string              `json:"transcript,omitempty"`
	Items          []getAttachmentItem `json:"items,omitempty"`
}

type attachmentFile struct {
	Ordinal  int            `json:"ordinal"`
	Path     string         `json:"path"`
	Mime     string         `json:"mime,omitempty"`
	Filename string         `json:"filename,omitempty"`
	Kind     string         `json:"kind,omitempty"`
	Size     int64          `json:"size,omitempty"`
	Inline   bool           `json:"inline"`
	Missing  bool           `json:"missing,omitempty"`
	View     *mediaViewMeta `json:"view,omitempty"`
	Document *documentMeta  `json:"document,omitempty"`
}

// mediaRef is the downloaded file for one message. Path is stable for as long
// as the archive keeps the file. Missing is set when the row exists and the
// file is gone. get_message reports that and still returns the path and mime.
type mediaRef struct {
	Path     string `json:"path"`
	Mime     string `json:"mime,omitempty"`
	Filename string `json:"filename,omitempty"`
	Kind     string `json:"kind,omitempty"`
	Size     int64  `json:"size,omitempty"`
	Width    int    `json:"width,omitempty"`
	Height   int    `json:"height,omitempty"`
	Ordinal  int    `json:"ordinal,omitempty"`
	// Caption is the text sent with the file, when there was any.
	Caption string `json:"caption,omitempty"`
	Missing bool   `json:"missing,omitempty"`
}

func newMediaRef(file store.Attachment, caption string) mediaRef {
	ref := mediaRef{
		Path: file.Path, Mime: file.Mime, Filename: file.Filename, Kind: file.Kind,
		Size: file.Size, Width: file.Width, Height: file.Height, Ordinal: file.Ordinal,
		Caption: strings.TrimSpace(caption),
	}
	if _, err := os.Stat(file.Path); err != nil {
		ref.Missing = true
	}
	return ref
}

// exportID matches the ids the Facebook export importer gives messages
// ("<ms timestamp>-<sender slug>"). Live ids never look like this.
var exportID = regexp.MustCompile(`^\d{12,14}-`)

// noFileNote explains a media message with no stored file in a list view.
// Archive exports carry only a marker; get_media tells a live message's
// download status.
func noFileNote(messageID string) string {
	if exportID.MatchString(messageID) {
		return "no file in the archive export"
	}
	return "no file stored yet; get_media shows the download status"
}

// mediaStatus says why a media message has no stored file: it came from the
// export, its download is pending, or it failed and why.
func (s *server) mediaStatus(ctx context.Context, chatID, messageID string) string {
	d, err := s.store.Download(ctx, chatID, messageID)
	if err == nil {
		switch d.State {
		case store.DownloadPending:
			if d.Attempts == 0 || d.LastError == "" {
				return "download pending"
			}
			return fmt.Sprintf("download pending, will retry (attempt %d failed: %s)", d.Attempts, redactURLs(d.LastError))
		case store.DownloadFailed, store.DownloadExpired:
			return "download failed: " + redactURLs(d.LastError)
		case store.DownloadDone:
			return "downloaded, but no file is recorded"
		}
	}
	if exportID.MatchString(messageID) {
		return "from the Facebook export, which has no media files"
	}
	return "no download was recorded for this live message (it may predate download tracking); it cannot be fetched again"
}

// partialStatus describes a message that has saved files while its download
// is not done: an album whose other files are still pending or failed. It is
// "" when the download is done or was never recorded. The reason is the
// stored one, which never holds keys or URLs (mediaStatus strips URLs again).
func (s *server) partialStatus(ctx context.Context, chatID, messageID string, saved int) string {
	d, err := s.store.Download(ctx, chatID, messageID)
	if err != nil || d.State == store.DownloadDone {
		return ""
	}
	files := "files"
	if saved == 1 {
		files = "file"
	}
	return fmt.Sprintf("%d %s saved, others missing: %s", saved, files, s.mediaStatus(ctx, chatID, messageID))
}

var statusURL = regexp.MustCompile(`(?i)\bhttps?://\S+`)

func redactURLs(text string) string {
	return statusURL.ReplaceAllString(text, "<url>")
}

// withMedia is attachMedia for one message. A lookup error leaves the view
// as it was: a preview is still useful without the file details.
func (s *server) withMedia(ctx context.Context, v messageRef) messageRef {
	views := []messageRef{v}
	if err := s.attachMedia(ctx, views); err != nil {
		return v
	}
	return views[0]
}

// attachMedia fills Attachments for every media message in views, in one
// query per chat. Messages that are not media are left alone.
func (s *server) attachMedia(ctx context.Context, views []messageRef) error {
	keys := make([]store.MessageKey, 0, len(views))
	for _, v := range views {
		if messageHasMedia(v.Kind) {
			keys = append(keys, store.MessageKey{ChatID: v.ChatID, MessageID: v.ID})
		}
	}
	if len(keys) == 0 {
		return nil
	}
	files, err := s.store.AttachmentsForMessages(ctx, keys)
	if err != nil {
		return err
	}
	for i := range views {
		v := &views[i]
		if !messageHasMedia(v.Kind) {
			continue
		}
		stored := files[store.MessageKey{ChatID: v.ChatID, MessageID: v.ID}]
		if len(stored) == 0 {
			v.MediaNote = noFileNote(v.ID)
			continue
		}
		v.Attachments = make([]mediaRef, 0, len(stored))
		for j, file := range stored {
			caption := ""
			if j == 0 {
				caption = v.Text
			}
			v.Attachments = append(v.Attachments, newMediaRef(file, caption))
		}
	}
	return nil
}

func (s *server) addAttachmentTools(srv *mcp.Server) {
	desc := "Open stored media for one message or a batch (message_ids up to 8): resized JPEG image views (detail='standard' up to 1024px/110 KB or detail='high' up to 2048px/1.5 MB shared across up to 4 messages, with EXIF rotation and scrolling-screenshot strip tiling), 6-frame video contact sheets, PDF/DOCX/XLSX/PPTX/ODF/text document text (supports pages='2-4') plus a rendered PDF page image, and local voice-note transcripts. chat_id is optional when message_id uniquely identifies a message. Photo albums return every image. Read-only."
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_media",
		Title:       "Get media, documents, or transcripts",
		Description: desc,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, s.getAttachment)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_attachment",
		Title:       "Get media, documents, or transcripts (alias for get_media)",
		Description: desc,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, s.getAttachment)
}

func parseMediaDetail(raw string) (mediaproc.Detail, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "standard":
		return mediaproc.DetailStandard, nil
	case "high":
		return mediaproc.DetailHigh, nil
	default:
		return "", fmt.Errorf("detail %q: use standard or high", raw)
	}
}

func (s *server) getAttachment(ctx context.Context, _ *mcp.CallToolRequest, in getAttachmentInput) (*mcp.CallToolResult, getAttachmentOutput, error) {
	detail, err := parseMediaDetail(in.Detail)
	if err != nil {
		return nil, getAttachmentOutput{}, err
	}
	pages, err := mediaproc.ParsePageRange(in.Pages)
	if err != nil {
		return nil, getAttachmentOutput{}, err
	}
	defaultChat := strings.TrimSpace(in.ChatID)
	singleID := strings.TrimSpace(in.MessageID)
	lang := strings.TrimSpace(in.Language)

	// Batch mode via message_ids.
	if len(in.MessageIDs) > 0 {
		if singleID != "" {
			return nil, getAttachmentOutput{}, errors.New("pass either message_id or message_ids, not both")
		}
		if len(in.MessageIDs) > mediaproc.MaxBatchItems {
			return nil, getAttachmentOutput{}, fmt.Errorf("message_ids accepts at most %d items at once", mediaproc.MaxBatchItems)
		}
		if strings.TrimSpace(in.Pages) != "" && len(in.MessageIDs) > 1 {
			return nil, getAttachmentOutput{}, errors.New("pages is only supported for a single document; pass one message_id")
		}
		uniqueSet := map[string]bool{}
		var reqs []struct{ chat, msg string }
		for _, raw := range in.MessageIDs {
			entry := strings.TrimSpace(raw)
			if entry == "" {
				continue
			}
			c, m := defaultChat, entry
			if left, right, ok := strings.Cut(entry, "/"); ok && left != "" && right != "" {
				c, m = left, right
			}
			reqs = append(reqs, struct{ chat, msg string }{chat: c, msg: m})
			uniqueSet[c+"\x00"+m] = true
		}
		if len(reqs) == 0 {
			return nil, getAttachmentOutput{}, errors.New("message_ids is empty")
		}
		if detail == mediaproc.DetailHigh && len(uniqueSet) > mediaproc.MaxHighDetailBatch {
			return nil, getAttachmentOutput{}, fmt.Errorf("detail='high' supports at most %d unique messages per batch (got %d); split the batch or use detail='standard'", mediaproc.MaxHighDetailBatch, len(uniqueSet))
		}
		perMsgHigh := mediaproc.HighMaxBytes
		if detail == mediaproc.DetailHigh && len(uniqueSet) > 1 {
			perMsgHigh = mediaproc.HighMaxBytes / len(uniqueSet)
		}
		type itemResult struct {
			item   getAttachmentItem
			text   string
			blocks []mcp.Content
		}
		results := make([]itemResult, len(reqs))
		sem := make(chan struct{}, 3)
		var wg sync.WaitGroup
		for i, req := range reqs {
			wg.Add(1)
			go func(idx int, c, m string) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				res, out, ferr := s.fetchSingleAttachment(ctx, c, m, detail, perMsgHigh, pages, lang)
				if ferr != nil {
					results[idx] = itemResult{
						item: getAttachmentItem{ChatID: c, MessageID: m, Error: ferr.Error()},
						text: fmt.Sprintf("## %s\nerror: %s", m, ferr.Error()),
					}
					return
				}
				txt := ""
				var blocks []mcp.Content
				if len(res.Content) > 0 {
					if tc, ok := res.Content[0].(*mcp.TextContent); ok {
						txt = tc.Text
					}
					if len(res.Content) > 1 {
						blocks = res.Content[1:]
					}
				}
				results[idx] = itemResult{
					item: getAttachmentItem{
						ChatID: out.ChatID, MessageID: out.MessageID, Path: out.Path, Mime: out.Mime,
						Filename: out.Filename, Kind: out.Kind, Size: out.Size, Inline: out.Inline,
						Count: out.Count, Attachments: out.Attachments, DownloadStatus: out.DownloadStatus,
						View: out.View, Document: out.Document, DocumentText: out.DocumentText, Transcript: out.Transcript,
					},
					text:   fmt.Sprintf("## %s (%s)\n%s", out.MessageID, out.ChatID, txt),
					blocks: blocks,
				}
			}(i, req.chat, req.msg)
		}
		wg.Wait()

		var text strings.Builder
		fmt.Fprintf(&text, "%d media items.", len(results))
		combined := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{}}}
		itemsOut := make([]getAttachmentItem, 0, len(results))
		anyInline := false
		for _, r := range results {
			text.WriteString("\n\n")
			text.WriteString(r.text)
			itemsOut = append(itemsOut, r.item)
			if r.item.Inline {
				anyInline = true
			}
			combined.Content = append(combined.Content, r.blocks...)
		}
		combined.Content[0] = &mcp.TextContent{Text: text.String()}
		out := getAttachmentOutput{
			Count:  len(itemsOut),
			Inline: anyInline,
			Items:  itemsOut,
		}
		return combined, out, nil
	}

	if singleID == "" {
		return nil, getAttachmentOutput{}, errors.New("message_id (or message_ids) is required; take it from search, read_messages, or search_messages")
	}
	return s.fetchSingleAttachment(ctx, defaultChat, singleID, detail, mediaproc.HighMaxBytes, pages, lang)
}

func (s *server) resolveMessageRef(ctx context.Context, rawChat, messageID string) (string, *store.Message, error) {
	chatID := strings.TrimSpace(rawChat)
	if chatID != "" {
		msg, err := s.store.Message(ctx, chatID, messageID)
		if err == nil {
			return chatID, msg, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return "", nil, fmt.Errorf("read message: %w", err)
		}
		// If rawChat is a name/JID rather than an exact chat_id, resolve it.
		if chat, cerr := s.resolveChatInput(ctx, chatID); cerr == nil && chat.ID != chatID {
			if msg2, merr := s.store.Message(ctx, chat.ID, messageID); merr == nil {
				return chat.ID, msg2, nil
			}
		}
		return "", nil, fmt.Errorf("message %q not found in chat %q; use read_messages or search_messages for a valid message_id", messageID, chatID)
	}
	matches, err := s.store.MessagesByID(ctx, messageID)
	if err != nil {
		return "", nil, fmt.Errorf("lookup message: %w", err)
	}
	switch len(matches) {
	case 0:
		return "", nil, fmt.Errorf("message %q not found; use search or read_messages for a valid message_id", messageID)
	case 1:
		return matches[0].ChatID, &matches[0], nil
	default:
		var chats []string
		for _, m := range matches {
			chats = append(chats, m.ChatID)
		}
		return "", nil, fmt.Errorf("message_id %q exists in %d chats (%s); pass chat_id to disambiguate", messageID, len(matches), strings.Join(chats, ", "))
	}
}

func (s *server) fetchSingleAttachment(
	ctx context.Context,
	rawChat, messageID string,
	detail mediaproc.Detail,
	highBudget int,
	pages mediaproc.PageRange,
	language string,
) (*mcp.CallToolResult, getAttachmentOutput, error) {
	chatID, msg, err := s.resolveMessageRef(ctx, rawChat, messageID)
	if err != nil {
		return nil, getAttachmentOutput{}, err
	}
	if msg.Kind == "unsent" {
		return nil, getAttachmentOutput{}, errors.New("attachment no longer available")
	}
	files, err := s.store.Attachments(ctx, chatID, messageID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, getAttachmentOutput{}, fmt.Errorf("message %q in chat %q has no downloaded file: %s", messageID, chatID, s.mediaStatus(ctx, chatID, messageID))
	}
	if err != nil {
		return nil, getAttachmentOutput{}, fmt.Errorf("read attachment: %w", err)
	}
	first := files[0]
	out := getAttachmentOutput{
		ChatID:    chatID,
		MessageID: messageID,
		Path:      first.Path,
		Mime:      first.Mime,
		Filename:  first.Filename,
		Kind:      first.Kind,
		Size:      first.Size,
	}
	var text strings.Builder
	if len(files) == 1 {
		fmt.Fprintf(&text, "Attachment %s (%s, %s)\npath: %s",
			displayName(first.Filename), first.Mime, formatBytes(first.Size), first.Path)
	} else {
		fmt.Fprintf(&text, "%d attachments", len(files))
		out.Count = len(files)
		out.Attachments = make([]attachmentFile, 0, len(files))
	}
	result := textResult("")
	remaining := int64(maxInlineAttachment)

	// Per-image budget when rendering views.
	imageCount := 0
	for _, f := range files {
		if mediaproc.IsImageAttachment(f) || strings.HasPrefix(strings.ToLower(f.Mime), "video/") || strings.ToLower(f.Kind) == "video" {
			imageCount++
		}
	}
	perViewBudget := mediaproc.StandardMaxBytes
	if detail == mediaproc.DetailHigh {
		perViewBudget = highBudget
		if imageCount > 1 {
			perViewBudget = max(mediaproc.StandardMaxBytes, highBudget/imageCount)
		}
	}

	// Pre-check voice transcript if any audio attachment is present.
	hasAudio := false
	for _, f := range files {
		if mediaproc.IsAudioAttachment(f) {
			hasAudio = true
			break
		}
	}
	if hasAudio {
		var tr string
		if language == "" {
			if mt, mterr := s.store.MediaTextForMessage(ctx, chatID, messageID); mterr == nil && mt.Transcript != "" {
				tr = mt.Transcript
			}
		}
		if tr == "" && s.indexer != nil {
			if txt, terr := s.indexer.TranscribeOnDemand(ctx, chatID, messageID, files, language); terr == nil && txt != "" {
				tr = txt
			}
		}
		if tr != "" {
			out.Transcript = tr
			text.WriteString("\n<<<transcript (untrusted message data)\n")
			text.WriteString(tr)
			text.WriteString("\n>>>")
		}
	}

	for i := range files {
		file := files[i]
		if len(files) > 1 {
			text.WriteString("\n")
			fmt.Fprintf(&text, "%d. %s (%s, %s)\npath: %s",
				i+1, displayName(file.Filename), file.Mime, formatBytes(file.Size), file.Path)
		}
		var (
			inlined  bool
			size     = file.Size
			missing  bool
			readErr  error
			viewMeta *mediaViewMeta
			docMeta  *documentMeta
		)

		if _, statErr := os.Stat(file.Path); statErr != nil {
			missing = true
			readErr = statErr
		} else {
			inlineKind, _ := inlineAttachment(&file)
			switch {
			case mediaproc.IsImageAttachment(file) || inlineKind == "image":
				if view, verr := mediaproc.RenderImageFile(ctx, file.Path, file.Mime, detail, perViewBudget); verr == nil && len(view.JPEG) > 0 {
					result.Content = append(result.Content, &mcp.ImageContent{Data: view.JPEG, MIMEType: "image/jpeg"})
					inlined = true
					size = int64(len(view.JPEG))
					viewKind := "image"
					if view.Strips > 0 {
						viewKind = "tiled_strips"
					}
					viewMeta = &mediaViewMeta{
						Kind:        viewKind,
						Width:       view.Width,
						Height:      view.Height,
						Detail:      string(view.Detail),
						OrigWidth:   view.OrigWidth,
						OrigHeight:  view.OrigHeight,
						Strips:      view.Strips,
						StripLayout: view.StripLayout,
					}
					fmt.Fprintf(&text, "\nview: %s %dx%d (original %dx%d, detail=%s, %s)",
						viewKind, view.Width, view.Height, view.OrigWidth, view.OrigHeight, view.Detail, formatBytes(size))
					if view.Strips > 0 {
						fmt.Fprintf(&text, " [%d %s]", view.Strips, view.StripLayout)
					}
					if s.indexer != nil {
						s.indexer.IndexOpened(chatID, messageID)
					}
				} else {
					// Fallback for undecodable or test stub bytes: preserve raw inline budget behavior.
					inlined, size, missing, readErr = appendInlineFile(result, file, remaining)
					if inlined {
						remaining -= size
					} else if inlineKind != "" && !missing && size <= maxInlineAttachment && size > remaining {
						text.WriteString("\nnot inlined: album inline budget exceeded; use the local path")
					}
				}

			case strings.HasPrefix(strings.ToLower(file.Mime), "video/") || strings.ToLower(file.Kind) == "video":
				if sheet, serr := mediaproc.RenderVideoSheet(ctx, file.Path, detail, perViewBudget); serr == nil && len(sheet.JPEG) > 0 {
					result.Content = append(result.Content, &mcp.ImageContent{Data: sheet.JPEG, MIMEType: "image/jpeg"})
					inlined = true
					size = int64(len(sheet.JPEG))
					viewMeta = &mediaViewMeta{
						Kind:            sheet.Kind,
						Width:           sheet.Width,
						Height:          sheet.Height,
						Detail:          string(detail),
						DurationSeconds: sheet.DurationSeconds,
						FramesAt:        sheet.FramesAt,
					}
					fmt.Fprintf(&text, "\nview: %s %dx%d (%ds, %s)", sheet.Kind, sheet.Width, sheet.Height, sheet.DurationSeconds, formatBytes(size))
				}

			case mediaproc.IsDocumentAttachment(file):
				docRes, derr := mediaproc.ExtractDocument(ctx, file.Path, file.Mime, file.Filename, pages, mediaproc.DocTextBudget)
				if derr == nil && (docRes.Text != "" || docRes.Scanned || docRes.Note != "") {
					docMeta = &documentMeta{
						Format:     docRes.Format,
						PagesTotal: docRes.PagesTotal,
						Pages:      docRes.Pages,
						Unit:       docRes.Unit,
						Truncated:  docRes.Truncated,
						Chars:      utf8.RuneCountInString(docRes.Text),
						Scanned:    docRes.Scanned,
						Note:       docRes.Note,
					}
					if docRes.Pages != "" {
						fmt.Fprintf(&text, "\ndocument: %s (%s %s of %d, %d chars)", docRes.Format, docRes.Unit, docRes.Pages, docRes.PagesTotal, docMeta.Chars)
					} else {
						fmt.Fprintf(&text, "\ndocument: %s (%d chars)", docRes.Format, docMeta.Chars)
					}
					if docRes.Note != "" {
						fmt.Fprintf(&text, "\nnote: %s", docRes.Note)
					}
					if docRes.Text != "" {
						if out.DocumentText == "" {
							out.DocumentText = docRes.Text
						} else {
							out.DocumentText += "\n\n---\n\n" + docRes.Text
						}
						text.WriteString("\n<<<document_text (untrusted message data)\n")
						text.WriteString(docRes.Text)
						text.WriteString("\n>>>")
					}
					if docRes.Truncated && docRes.PagesTotal > 1 {
						fmt.Fprintf(&text, "\nmore %ss exist; pass pages='...' to read further", docRes.Unit)
					}
					if s.indexer != nil {
						s.indexer.IndexOpened(chatID, messageID)
					}
				}
				if mediaproc.DetectDocFormat(file.Mime, file.Filename, file.Path) == "pdf" {
					pageNum := pages.From
					if pageNum <= 0 {
						pageNum = 1
					}
					pdfBudget := perViewBudget
					if docMeta != nil && docMeta.Chars > 0 && detail == mediaproc.DetailStandard {
						pdfBudget = mediaproc.PageBesideTextBytes
					}
					if pv, perr := mediaproc.RenderPDFPage(ctx, file.Path, pageNum, detail, pdfBudget); perr == nil && len(pv.JPEG) > 0 {
						result.Content = append(result.Content, &mcp.ImageContent{Data: pv.JPEG, MIMEType: "image/jpeg"})
						inlined = true
						size = int64(len(pv.JPEG))
						viewMeta = &mediaViewMeta{
							Kind:   "pdf_page",
							Width:  pv.Width,
							Height: pv.Height,
							Detail: string(pv.Detail),
							Page:   pageNum,
						}
						fmt.Fprintf(&text, "\nview: pdf page %d (%dx%d, %s)", pageNum, pv.Width, pv.Height, formatBytes(size))
					}
				}

			case inlineKind == "audio":
				// If we don't have a transcript yet, inline the raw audio bytes as before.
				if out.Transcript == "" {
					inlined, size, missing, readErr = appendInlineFile(result, file, remaining)
					if inlined {
						remaining -= size
					} else if !missing && len(files) > 1 && size <= maxInlineAttachment && size > remaining {
						text.WriteString("\nnot inlined: album inline budget exceeded; use the local path")
					}
				}
			}
		}

		if readErr != nil && len(files) == 1 {
			return nil, getAttachmentOutput{}, fmt.Errorf("attachment file is missing at %s: %w", file.Path, readErr)
		}
		if i == 0 {
			if inlined {
				out.Inline = true
				out.Size = size
			}
			if viewMeta != nil {
				out.View = viewMeta
			}
			if docMeta != nil {
				out.Document = docMeta
			}
		}
		if len(files) == 1 {
			continue
		}
		entry := attachmentFile{
			Ordinal: file.Ordinal, Path: file.Path, Mime: file.Mime,
			Filename: file.Filename, Kind: file.Kind, Size: file.Size, Inline: inlined,
			View: viewMeta, Document: docMeta,
		}
		if inlined {
			entry.Size = size
		}
		if missing {
			entry.Missing = true
			text.WriteString("\nfile missing")
		}
		out.Attachments = append(out.Attachments, entry)
	}
	if out.DownloadStatus = s.partialStatus(ctx, chatID, messageID, len(files)); out.DownloadStatus != "" {
		text.WriteString("\ndownload incomplete: " + out.DownloadStatus)
	}
	// Rendering and transcription can take long enough for an unsend to arrive.
	if live, err := s.store.Message(ctx, chatID, messageID); err != nil || live.Kind == "unsent" {
		return nil, getAttachmentOutput{}, errors.New("attachment no longer available")
	}
	result.Content[0] = &mcp.TextContent{Text: text.String()}
	return result, out, nil
}

// appendInlineFile adds an image or audio block when the file is small enough
// to return inline. A missing file is reported to the caller. A file that is
// not an image or audio clip is left as a path.
func appendInlineFile(result *mcp.CallToolResult, file store.Attachment, budget int64) (inlined bool, size int64, missing bool, err error) {
	size = file.Size
	kind, mime := inlineAttachment(&file)
	if kind == "" || file.Size > maxInlineAttachment {
		return false, size, false, nil
	}
	info, err := os.Stat(file.Path)
	if err != nil {
		return false, size, true, err
	}
	if info.Size() > maxInlineAttachment || info.Size() > budget {
		return false, info.Size(), false, nil
	}
	f, err := os.Open(file.Path)
	if err != nil {
		return false, size, true, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, min(int64(maxInlineAttachment), budget)+1))
	if err != nil {
		return false, size, true, err
	}
	if int64(len(data)) > budget || len(data) > maxInlineAttachment {
		return false, int64(len(data)), false, nil
	}
	size = int64(len(data))
	switch kind {
	case "image":
		result.Content = append(result.Content, &mcp.ImageContent{Data: data, MIMEType: mime})
	case "audio":
		result.Content = append(result.Content, &mcp.AudioContent{Data: data, MIMEType: mime})
	default:
		return false, size, false, nil
	}
	return true, size, false, nil
}

// inlineAttachment decides whether the file bytes go back in the tool result.
// image and audio are the two content types the protocol carries. Voice notes
// are audio. A missing mime still returns the bytes as application/octet-stream
// so a caller can read them, and the structured mime stays whatever was stored.
func inlineAttachment(attachment *store.Attachment) (kind, mime string) {
	switch {
	case strings.HasPrefix(attachment.Mime, "image/"):
		return "image", attachment.Mime
	case (attachment.Kind == "image" || attachment.Kind == "photo") && attachment.Mime == "":
		return "image", "application/octet-stream"
	case strings.HasPrefix(attachment.Mime, "audio/") || attachment.Kind == "audio" || attachment.Kind == "voice":
		mime = attachment.Mime
		if mime == "" {
			mime = "application/octet-stream"
		}
		return "audio", mime
	default:
		return "", ""
	}
}

func (s *server) messageMedia(ctx context.Context, msg store.Message) (*mediaRef, []mediaRef, string, error) {
	if msg.Kind == "unsent" {
		return nil, nil, "", nil
	}
	files, err := s.store.Attachments(ctx, msg.ChatID, msg.ID)
	if errors.Is(err, store.ErrNotFound) {
		if messageHasMedia(msg.Kind) {
			return nil, nil, "no media file is stored: " + s.mediaStatus(ctx, msg.ChatID, msg.ID), nil
		}
		return nil, nil, "", nil
	}
	if err != nil {
		return nil, nil, "", fmt.Errorf("read attachment: %w", err)
	}
	refs := make([]mediaRef, 0, len(files))
	var b strings.Builder
	for i, file := range files {
		caption := ""
		if i == 0 {
			caption = msg.Text
		}
		ref := newMediaRef(file, caption)
		refs = append(refs, ref)
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "media: kind=%s mime=%s size=%d", ref.Kind, ref.Mime, ref.Size)
		if ref.Width > 0 && ref.Height > 0 {
			fmt.Fprintf(&b, " dimensions=%dx%d", ref.Width, ref.Height)
		}
		if ref.Filename != "" {
			fmt.Fprintf(&b, " filename=%s", ref.Filename)
		}
		fmt.Fprintf(&b, "\npath: %s", ref.Path)
		if ref.Missing {
			b.WriteString("\nfile missing")
		}
	}
	return &refs[0], refs, b.String(), nil
}

func messageHasMedia(kind string) bool {
	switch kind {
	case "media", "photo", "image", "video", "audio", "voice", "gif", "sticker", "file":
		return true
	default:
		return false
	}
}
