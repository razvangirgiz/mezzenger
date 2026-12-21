package mcpserver

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/mediaproc"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

const (
	maxVisualQueryFileBytes          = 25 * 1024 * 1024
	maxVisualQueryInlineBytes        = 5 * 1024 * 1024
	maxVisualQueryInlineEncodedBytes = (maxVisualQueryInlineBytes*4/3 + 4) + 512*1024
	visualDefaultLimit               = 10
	visualMaxLimit                   = 30
)

func (s *server) addVisualSearchTool(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:  "search_by_image",
		Title: "Search Messenger photos by image",
		Description: "Find Messenger messages containing the same photo (exact, resized, recompressed, thumbnail, rotated, or mirrored) or a visually similar photo (including another angle of the same animal), with nearby conversation context. " +
			"Use one indexed message_id, data_base64 up to 5 MB, or file_path (trusted local connections only). Requires local visual indexing (MEZZENGER_VISUAL_INDEX=local).",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)},
	}, s.searchByImage)
}

type visualSearchInput struct {
	imageSource
	MessageID      string `json:"message_id,omitempty" jsonschema:"Message containing an indexed photo. Searches for other messages without opening files. Use exactly one image source."`
	FilePath       string `json:"file_path,omitempty" jsonschema:"Absolute path to a local query image (JPEG, PNG, WebP, HEIC, GIF)."`
	DataBase64     string `json:"data_base64,omitempty" jsonschema:"Base64-encoded query image (up to 5 MB)."`
	Mode           string `json:"mode,omitempty" jsonschema:"auto (default: exact matches first, then similar >= 0.78), exact (same photo across resize/recompress/rotation), or similar (broader visual similarity >= 0.72)."`
	IncludeContext *bool  `json:"include_context,omitempty" jsonschema:"Include nearby conversation context around the top 5 hits. Default true."`
	ChatID         any    `json:"chat_id,omitempty" jsonschema:"Chat id, contact/group name, or array of up to 10 chat ids/names."`
	From           string `json:"from,omitempty" jsonschema:"Only messages from this sender: 'me', a contact_id, or an unambiguous person name."`
	SenderID       string `json:"sender_id,omitempty" jsonschema:"Alias for from: contact_id from find_contacts."`
	Tag            string `json:"tag,omitempty" jsonschema:"Only conversations with a contact tag or chat label matching this tag."`
	timeFilters
	Limit    int  `json:"limit,omitempty" jsonschema:"How many matches to return, 1-30. Default 10."`
	FullText bool `json:"full_text,omitempty" jsonschema:"Return full uncut message, OCR, and context text instead of compact excerpts."`
}

type visualSearchHit struct {
	ChatID    string     `json:"chat_id"`
	ChatName  string     `json:"chat_name"`
	ChatKind  string     `json:"chat_kind"`
	MatchKind string     `json:"match_kind"` // "exact" | "similar"
	Score     float64    `json:"score"`
	FullSim   float64    `json:"full_similarity"`
	AnimalSim float64    `json:"animal_similarity,omitempty"`
	Hamming   int        `json:"hamming"`
	Ordinal   int        `json:"ordinal,omitempty"`
	Filename  string     `json:"filename,omitempty"`
	Message   messageRef `json:"message"`
}

type visualSearchOutput struct {
	Mode             string                `json:"mode"`
	Model            string                `json:"model,omitempty"`
	Indexed          int                   `json:"indexed"`
	Pending          int                   `json:"pending"`
	TotalImages      int                   `json:"total_images"`
	QueryAnimal      string                `json:"query_animal,omitempty"`
	Count            int                   `json:"count"`
	Matches          []visualSearchHit     `json:"matches"`
	Contexts         []searchContextWindow `json:"contexts,omitempty"`
	PrivateOmitted   int                   `json:"private_omitted,omitempty"`
	NoCatchupOmitted int                   `json:"no_catchup_omitted,omitempty"`
	NoCatchupNames   []string              `json:"no_catchup_names,omitempty"`
	Notes            []string              `json:"notes,omitempty"`
}

func (s *server) searchByImage(ctx context.Context, req *mcp.CallToolRequest, in visualSearchInput) (*mcp.CallToolResult, visualSearchOutput, error) {
	filePath := strings.TrimSpace(in.FilePath)
	rawB64 := strings.TrimSpace(in.DataBase64)
	indexed := strings.TrimSpace(in.MessageID) != ""
	if indexed {
		if filePath != "" || rawB64 != "" {
			return nil, visualSearchOutput{}, errors.New("message_id cannot be combined with file_path or data_base64")
		}
		if in.ImageOrdinal != nil && *in.ImageOrdinal < 0 {
			return nil, visualSearchOutput{}, errors.New("image_ordinal must be nonnegative")
		}
	} else if (filePath == "") == (rawB64 == "") || in.ImageOrdinal != nil || in.ImageChatID != "" {
		return nil, visualSearchOutput{}, errors.New("pass one of message_id, file_path or data_base64. Image source options require message_id")
	}
	remote := isRemoteClient(req)
	if filePath != "" && remote {
		return nil, visualSearchOutput{}, errors.New("file_path is not available over remote connections. Use message_id or data_base64 (up to 5 MB)")
	}

	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	if mode == "" {
		mode = "auto"
	}
	switch mode {
	case "auto", "exact", "similar":
	default:
		return nil, visualSearchOutput{}, fmt.Errorf("invalid mode %q: use auto, exact, or similar", in.Mode)
	}

	if in.From != "" && in.SenderID != "" && strings.TrimSpace(in.From) != strings.TrimSpace(in.SenderID) {
		return nil, visualSearchOutput{}, errors.New("from and sender_id name the same thing and differ; pass only one")
	}
	rawSender := strings.TrimSpace(in.From)
	if rawSender == "" {
		rawSender = strings.TrimSpace(in.SenderID)
	}
	senderID, err := s.resolveSenderInput(ctx, rawSender)
	if err != nil {
		return nil, visualSearchOutput{}, err
	}
	chatIDs, err := s.resolveChatListInput(ctx, in.ChatID)
	if err != nil {
		return nil, visualSearchOutput{}, err
	}
	tag, err := optionalSearchTag(in.Tag)
	if err != nil {
		return nil, visualSearchOutput{}, err
	}
	since, until, err := s.timeRange(in.timeFilters)
	if err != nil {
		return nil, visualSearchOutput{}, err
	}
	limit := clampInt(in.Limit, visualDefaultLimit, visualMaxLimit)
	includeContext := true
	if in.IncludeContext != nil {
		includeContext = *in.IncludeContext
	}

	var extracted *mediaproc.VisualExtract
	var source store.MessageKey
	if !indexed {
		extracted, err = s.externalImage(ctx, filePath, rawB64)
		if err != nil {
			if remote {
				return nil, visualSearchOutput{}, errors.New("cannot process data_base64 image. Check encoding, size (5 MB), format and the visual backend")
			}
			return nil, visualSearchOutput{}, err
		}
	}
	rules, err := s.store.TagChatRules(ctx)
	if err != nil {
		return nil, visualSearchOutput{}, fmt.Errorf("read privacy rules: %w", err)
	}
	if indexed {
		extracted, source, err = s.indexedQuery(ctx, in, chatIDs, rules)
		if err != nil {
			return nil, visualSearchOutput{}, err
		}
	}
	withoutFiles := indexed || remote
	stats, _ := s.store.VisualIndexCounts(ctx, extracted.Model)

	scoped := len(chatIDs) > 0
	broad := !scoped && senderID == "" && tag == ""
	var excludePrivateChats, excludePrivateContacts map[string]bool
	if !scoped {
		excludePrivateChats = rules.PrivateChats
		excludePrivateContacts = rules.PrivateContacts
	}
	privOmitted, ncOmitted := 0, 0
	ncChatSet := map[string]bool{}
	visible := func(m store.Message) bool {
		if excludePrivateChats[m.ChatID] || (!m.FromMe && excludePrivateContacts[m.SenderID] && m.SenderID != senderID) {
			privOmitted++
			return false
		}
		if broad && rules.NoCatchupChats[m.ChatID] {
			ncOmitted++
			ncChatSet[m.ChatID] = true
			return false
		}
		return true
	}
	kept, err := s.store.SearchVisual(ctx, store.VisualQuery{
		Model:        extracted.Model,
		Exclude:      source,
		Accept:       visible,
		WithoutFiles: withoutFiles,
		Mode:         mode,
		DHash:        extracted.DHash,
		DHashRot:     extracted.DHashRot,
		FullVec:      extracted.FullVec,
		AnimalVec:    extracted.AnimalVec,
		ChatIDs:      chatIDs,
		SenderID:     senderID,
		ContactTag:   tag,
		Since:        since,
		Until:        until,
		Limit:        limit,
	})
	if err != nil {
		return nil, visualSearchOutput{}, fmt.Errorf("search visual index: %w", err)
	}

	var ncNames []string
	if ncOmitted > 0 {
		for cid := range ncChatSet {
			if rules.PrivateChats[cid] {
				continue
			}
			if name := rules.NoCatchupChatNames[cid]; name != "" {
				ncNames = append(ncNames, name)
			}
		}
		sort.Strings(ncNames)
	}

	out := visualSearchOutput{
		Mode:             mode,
		Model:            extracted.Model,
		Indexed:          stats.Indexed,
		Pending:          stats.Pending,
		TotalImages:      stats.TotalImages,
		QueryAnimal:      extracted.AnimalLabel,
		Count:            len(kept),
		Matches:          make([]visualSearchHit, 0, len(kept)),
		PrivateOmitted:   privOmitted,
		NoCatchupOmitted: ncOmitted,
		NoCatchupNames:   ncNames,
	}

	if len(kept) > 0 {
		msgs := make([]store.Message, len(kept))
		keys := make([]store.MessageKey, len(kept))
		cIDs := make([]string, len(kept))
		for i, h := range kept {
			msgs[i] = h.Message
			keys[i] = store.MessageKey{ChatID: h.Message.ChatID, MessageID: h.Message.ID}
			cIDs[i] = h.Message.ChatID
		}
		chats, err := s.store.ChatsByID(ctx, cIDs)
		if err != nil {
			return nil, visualSearchOutput{}, fmt.Errorf("read chats: %w", err)
		}
		names, err := s.senderNames(ctx, msgs)
		if err != nil {
			return nil, visualSearchOutput{}, fmt.Errorf("read sender names: %w", err)
		}
		mtMap, _ := s.store.MediaTextForMessages(ctx, keys)

		maxRunes := searchRunes
		if in.FullText {
			maxRunes = 0
		}
		views := make([]messageRef, len(kept))
		for i, h := range kept {
			if in.FullText {
				views[i] = s.fullView(h.Message, names, 0)
			} else {
				views[i] = s.snippetView(h.Message, names, maxRunes)
			}
			applyMediaTextToView(&views[i], mtMap[keys[i]], in.FullText)
		}
		if !withoutFiles {
			_ = s.attachMedia(ctx, views)
		}

		for i, h := range kept {
			chat := chats[h.Message.ChatID]
			hit := visualSearchHit{
				ChatID:    h.Message.ChatID,
				ChatName:  chat.Name,
				ChatKind:  chat.Kind,
				MatchKind: h.MatchKind,
				Score:     h.Score,
				FullSim:   h.FullSim,
				Hamming:   h.Hamming,
				Ordinal:   h.Ordinal,
				Filename:  h.Attachment.Filename,
				Message:   views[i],
			}
			if h.HasAnimalSim {
				hit.AnimalSim = h.AnimalSim
			}
			out.Matches = append(out.Matches, hit)
		}

		if includeContext {
			topN := min(contextShown, len(kept))
			ctxRows := map[store.MessageKey][]store.Message{}
			var extraMsgs []store.Message
			var extraKeys []store.MessageKey
			for _, h := range kept[:topN] {
				k := store.MessageKey{ChatID: h.Message.ChatID, MessageID: h.Message.ID}
				around, _ := s.store.MessagesAround(ctx, h.Message.ChatID, h.Message.ID, h.Message.TS, 2, 2, since, until)
				filtered := filterPrivateContext(around, excludePrivateChats, excludePrivateContacts, senderID)
				if len(filtered) == 0 {
					filtered = []store.Message{h.Message}
				}
				ctxRows[k] = filtered
				for _, m := range filtered {
					extraMsgs = append(extraMsgs, m)
					extraKeys = append(extraKeys, store.MessageKey{ChatID: m.ChatID, MessageID: m.ID})
				}
			}
			ctxNames, _ := s.senderNames(ctx, extraMsgs)
			ctxMT, _ := s.store.MediaTextForMessages(ctx, extraKeys)
			for _, h := range kept[:topN] {
				k := store.MessageKey{ChatID: h.Message.ChatID, MessageID: h.Message.ID}
				windowMsgs := ctxRows[k]
				if len(windowMsgs) == 0 {
					continue
				}
				out.Contexts = append(out.Contexts, searchContextWindow{
					AnchorID: h.Message.ID,
					ChatID:   h.Message.ChatID,
					ChatName: chats[h.Message.ChatID].Name,
					Messages: s.renderContextViews(windowMsgs, ctxNames, ctxMT, "", in.FullText),
					Bounded:  true,
				})
			}
		}
	}

	if stats.Indexed == 0 && stats.TotalImages > 0 {
		if s.indexer != nil && s.indexer.VisualEnabled() {
			out.Notes = append(out.Notes, fmt.Sprintf("Visual index is still warming up (0/%d images indexed); retry shortly.", stats.TotalImages))
		} else {
			out.Notes = append(out.Notes, fmt.Sprintf("Visual index is empty (0/%d images indexed). Enable MEZZENGER_VISUAL_INDEX=local and restart mezzenger to index photos.", stats.TotalImages))
		}
	} else if stats.Pending > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("Visual index: %d indexed, %d pending (indexing in background).", stats.Indexed, stats.Pending))
	}
	if privOmitted > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("%s from #private chats left out: pass chat_id to search them.", count(privOmitted, "match", "matches")))
	}
	if ncOmitted > 0 {
		who := ""
		if len(ncNames) > 0 {
			who = " (" + strings.Join(ncNames, ", ") + ")"
		}
		out.Notes = append(out.Notes, fmt.Sprintf("%s from #no-catchup chats%s left out: pass chat_id to search them.", count(ncOmitted, "match", "matches"), who))
	}

	return textResult(renderVisualSearch(out)), out, nil
}

func (s *server) externalImage(ctx context.Context, filePath, rawB64 string) (*mediaproc.VisualExtract, error) {
	// Materialize the query image path (validating local path or writing base64 to temp file).
	queryPath := filePath
	if rawB64 != "" {
		decoded, derr := decodeVisualInlineBase64(rawB64)
		if derr != nil {
			return nil, derr
		}
		tmp, terr := os.CreateTemp("", "mezzenger-vquery-*.img")
		if terr != nil {
			return nil, fmt.Errorf("create temp query image: %w", terr)
		}
		tmpPath := tmp.Name()
		defer os.Remove(tmpPath)
		if _, werr := tmp.Write(decoded); werr != nil {
			tmp.Close()
			return nil, fmt.Errorf("write temp query image: %w", werr)
		}
		if cerr := tmp.Close(); cerr != nil {
			return nil, fmt.Errorf("close temp query image: %w", cerr)
		}
		queryPath = tmpPath
	} else {
		validated, verr := validateQueryImagePath(queryPath, s.dataDir())
		if verr != nil {
			return nil, verr
		}
		queryPath = validated
	}

	dataDir := ""
	if s.indexer != nil {
		dataDir = s.indexer.DataDir()
	} else if s.opts.DBPath != "" && s.opts.DBPath != ":memory:" {
		dataDir = filepath.Dir(s.opts.DBPath)
	}

	extractFn := s.opts.VisualExtractor
	if extractFn == nil {
		extractFn = mediaproc.ExtractVisualQuery
	}
	extracted, err := extractFn(ctx, dataDir, queryPath)
	if err != nil {
		return nil, fmt.Errorf("extract query image features: %w", err)
	}
	if extracted == nil || !extracted.OK || len(extracted.FullVec) == 0 {
		msg := "empty visual features"
		if extracted != nil && extracted.Error != "" {
			msg = extracted.Error
		}
		return nil, fmt.Errorf("cannot analyze query image: %s", msg)
	}

	return extracted, nil
}

func renderVisualSearch(out visualSearchOutput) string {
	var b strings.Builder
	if len(out.Matches) == 0 {
		fmt.Fprintf(&b, "No image matches (%s, %d indexed", out.Mode, out.Indexed)
		if out.Pending > 0 {
			fmt.Fprintf(&b, ", %d pending", out.Pending)
		}
		b.WriteString(").")
	} else {
		fmt.Fprintf(&b, "%s by image (%s, model=%s, %d indexed", count(len(out.Matches), "match", "matches"), out.Mode, out.Model, out.Indexed)
		if out.Pending > 0 {
			fmt.Fprintf(&b, ", %d pending", out.Pending)
		}
		b.WriteString(").")
		for _, h := range out.Matches {
			detail := fmt.Sprintf("%s score=%.3f full=%.3f ham=%d ordinal=%d", h.MatchKind, h.Score, h.FullSim, h.Hamming, h.Ordinal)
			if h.AnimalSim > 0 {
				detail += fmt.Sprintf(" animal=%.3f", h.AnimalSim)
			}
			fmt.Fprintf(&b, "\n\n- %s  %s [%s]  [%s]", h.Message.Time, displayName(h.ChatName), h.ChatID, detail)
			if h.ChatKind == "group" || h.Message.FromMe {
				fmt.Fprintf(&b, "  %s:", senderLabel(h.Message))
			}
			fmt.Fprintf(&b, " %s  (id %s)", displaySnippet(h.Message), h.Message.ID)
		}
	}
	if len(out.Contexts) > 0 {
		b.WriteString("\n\n## Nearby context")
		for _, w := range out.Contexts {
			fmt.Fprintf(&b, "\n\n### %s [%s] around %s", displayName(w.ChatName), w.ChatID, w.AnchorID)
			for _, m := range w.Messages {
				marker := " "
				if m.ID == w.AnchorID {
					marker = ">"
				}
				fmt.Fprintf(&b, "\n%s %s  %s: %s  (id %s)", marker, m.Time, senderLabel(m), displaySnippet(m), m.ID)
			}
		}
	}
	for _, note := range out.Notes {
		fmt.Fprintf(&b, "\n\nNote: %s", note)
	}
	return b.String()
}

// decodeVisualInlineBase64 enforces the 5 MB raw limit before decoding, accepts
// data: URLs, whitespace-wrapped base64, and both standard and URL-safe alphabets.
func decodeVisualInlineBase64(raw string) ([]byte, error) {
	body := raw
	if strings.HasPrefix(strings.ToLower(body), "data:") {
		idx := strings.IndexByte(body, ',')
		if idx <= 0 {
			return nil, errors.New("invalid data_base64 data URL")
		}
		body = body[idx+1:]
	}
	if len(body) > maxVisualQueryInlineEncodedBytes {
		return nil, fmt.Errorf("data_base64 exceeds %d MB limit", maxVisualQueryInlineBytes/(1024*1024))
	}
	var b strings.Builder
	b.Grow(len(body))
	for i := 0; i < len(body); i++ {
		c := body[i]
		switch c {
		case ' ', '\t', '\n', '\r':
			continue
		case '-':
			b.WriteByte('+')
		case '_':
			b.WriteByte('/')
		default:
			b.WriteByte(c)
		}
	}
	stripped := b.String()
	if stripped == "" {
		return nil, errors.New("data_base64 is empty")
	}
	unpadded := strings.TrimRight(stripped, "=")
	if len(unpadded)%4 == 1 {
		return nil, errors.New("invalid data_base64: malformed length")
	}
	if base64.RawStdEncoding.DecodedLen(len(unpadded)) > maxVisualQueryInlineBytes {
		return nil, fmt.Errorf("data_base64 exceeds %d MB limit", maxVisualQueryInlineBytes/(1024*1024))
	}
	var decoded []byte
	var err error
	if strings.HasSuffix(stripped, "=") || len(stripped)%4 == 0 {
		decoded, err = base64.StdEncoding.DecodeString(stripped)
	} else {
		decoded, err = base64.RawStdEncoding.DecodeString(unpadded)
	}
	if err != nil {
		return nil, fmt.Errorf("invalid data_base64: %w", err)
	}
	if len(decoded) == 0 {
		return nil, errors.New("data_base64 is empty")
	}
	if len(decoded) > maxVisualQueryInlineBytes {
		return nil, fmt.Errorf("data_base64 exceeds %d MB limit", maxVisualQueryInlineBytes/(1024*1024))
	}
	return decoded, nil
}

// validateQueryImagePath checks that a local query image path is absolute,
// resolves symlinks, stays outside sensitive credential directories, points to
// a non-empty regular image file <= 25 MB, and does not leak raw OS errors.
func validateQueryImagePath(rawPath, dataDir string) (string, error) {
	if !filepath.IsAbs(rawPath) {
		return "", errors.New("file_path must be an absolute path")
	}
	clean := filepath.Clean(rawPath)
	real, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", errors.New("query image file is not accessible")
	}
	if err := checkQueryImageDir(real, dataDir); err != nil {
		return "", err
	}
	info, err := os.Stat(real)
	if err != nil {
		return "", errors.New("query image file is not accessible")
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("file_path must point to a regular image file")
	}
	if info.Size() == 0 {
		return "", errors.New("query image file is empty")
	}
	if info.Size() > maxVisualQueryFileBytes {
		return "", fmt.Errorf("query image exceeds %d MB limit", maxVisualQueryFileBytes/(1024*1024))
	}
	f, err := os.Open(real)
	if err != nil {
		return "", errors.New("query image file is not accessible")
	}
	defer f.Close()
	var head [512]byte
	n, rerr := io.ReadFull(f, head[:])
	if rerr != nil && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
		return "", errors.New("query image file is not accessible")
	}
	if !looksLikeImageHeader(head[:n]) {
		return "", errors.New("file_path is not a supported image (JPEG, PNG, WebP, HEIC, GIF, BMP, TIFF)")
	}
	return real, nil
}

func checkQueryImageDir(path, dataDir string) error {
	var blocked []string
	if dataDir != "" {
		if real, err := filepath.EvalSymlinks(dataDir); err == nil {
			blocked = append(blocked, real)
		}
		blocked = append(blocked, dataDir)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		for _, sub := range [][]string{
			{"Library", "Keychains"},
			{"Library", "Application Support", "mezzenger"},
			{".ssh"},
			{".aws"},
			{".gnupg"},
		} {
			p := filepath.Join(append([]string{home}, sub...)...)
			if real, err := filepath.EvalSymlinks(p); err == nil {
				blocked = append(blocked, real)
			}
			blocked = append(blocked, p)
		}
	}
	for _, dir := range blocked {
		if dir == "" {
			continue
		}
		// A symlink-resolved path can still use a different spelling of
		// the same directory on case-insensitive filesystems.
		rel, err := filepath.Rel(strings.ToLower(dir), strings.ToLower(path))
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		// Use a message ID for archived photos so #private rules apply.
		return errors.New("file_path points inside a restricted directory")
	}
	return nil
}

func looksLikeImageHeader(b []byte) bool {
	if len(b) < 4 {
		return false
	}
	mime := http.DetectContentType(b)
	if strings.HasPrefix(mime, "image/") {
		return true
	}
	// ISO BMFF containers (HEIC/HEIF/AVIF): bytes 4..8 are "ftyp".
	if len(b) >= 12 && string(b[4:8]) == "ftyp" {
		return true
	}
	// TIFF little/big endian headers.
	if (b[0] == 'I' && b[1] == 'I' && b[2] == 42 && b[3] == 0) ||
		(b[0] == 'M' && b[1] == 'M' && b[2] == 0 && b[3] == 42) {
		return true
	}
	return false
}
