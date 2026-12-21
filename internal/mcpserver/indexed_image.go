package mcpserver

import (
	"context"
	"errors"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/mediaproc"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

type imageSource struct {
	ImageChatID  string `json:"image_chat_id,omitempty" jsonschema:"Exact source chat id for an ambiguous image message id. Does not scope results. A private source also requires chat_id restricted to that chat alone."`
	ImageOrdinal *int   `json:"image_ordinal,omitempty" jsonschema:"Zero-based attachment ordinal within the source message. Omit for its first photo."`
}

// Keep the existing search input and output contracts, including for clients
// whose catalog only knows query and match. Never interpret query as a path.
func (s *server) searchWithImage(ctx context.Context, req *mcp.CallToolRequest, in unifiedSearchInput) (*mcp.CallToolResult, unifiedSearchOutput, error) {
	if !strings.EqualFold(strings.TrimSpace(in.Match), "image") {
		if in.ImageChatID != "" || in.ImageOrdinal != nil || in.ImageMode != "" {
			return nil, unifiedSearchOutput{}, errors.New("image options require match=image")
		}
		return s.unifiedSearch(ctx, req, in)
	}
	if strings.TrimSpace(in.Query) == "" {
		return nil, unifiedSearchOutput{}, errors.New("match=image requires an indexed message_id as query")
	}
	if in.Before != "" || in.Cursor != "" || in.Intent != "" {
		return nil, unifiedSearchOutput{}, errors.New("match=image does not support before, cursor or intent")
	}
	result, images, err := s.searchByImage(ctx, req, visualSearchInput{
		MessageID: in.Query, imageSource: in.imageSource, Mode: in.ImageMode,
		IncludeContext: in.IncludeContext, ChatID: in.ChatID, From: in.From, SenderID: in.SenderID,
		Tag: in.Tag, timeFilters: in.timeFilters, Limit: in.Limit, FullText: in.FullText,
	})
	if err != nil {
		return nil, unifiedSearchOutput{}, err
	}
	out := unifiedSearchOutput{
		Query: in.Query, Mode: "image", Model: images.Model, Indexed: images.Indexed, Pending: images.Pending,
		Count: images.Count, Matches: make([]unifiedSearchHit, 0, images.Count), Contexts: images.Contexts,
		PrivateOmitted: images.PrivateOmitted, NoCatchupOmitted: images.NoCatchupOmitted,
		NoCatchupNames: images.NoCatchupNames, Notes: images.Notes,
	}
	for _, h := range images.Matches {
		out.Matches = append(out.Matches, unifiedSearchHit{
			ChatID: h.ChatID, ChatName: h.ChatName, ChatKind: h.ChatKind, Score: h.Score,
			Similarity: h.FullSim, Matched: h.MatchKind, Message: h.Message, Ordinal: &h.Ordinal,
		})
	}
	return result, out, nil
}

// Use one error for missing, ambiguous, private and unindexed sources. In
// particular never list chat IDs to disambiguate a possibly private source.
var errImageSource = errors.New("indexed photo unavailable: check message_id, image_chat_id, image_ordinal and get_status. A #private source requires chat_id limited to its own conversation")

func (s *server) indexedQuery(ctx context.Context, in visualSearchInput, chats []string, rules store.ChatTagRules) (*mediaproc.VisualExtract, store.MessageKey, error) {
	var key store.MessageKey
	id := strings.TrimSpace(in.MessageID)
	chat := strings.TrimSpace(in.ImageChatID)
	var msg *store.Message
	if chat != "" {
		m, err := s.store.Message(ctx, chat, id)
		if err != nil {
			return nil, key, errImageSource
		}
		msg = m
	} else {
		messages, err := s.store.MessagesByID(ctx, id)
		if err != nil || len(messages) != 1 {
			return nil, key, errImageSource
		}
		msg = &messages[0]
	}
	private := rules.PrivateChats[msg.ChatID] || (!msg.FromMe && rules.PrivateContacts[msg.SenderID])
	if private && (len(chats) != 1 || chats[0] != msg.ChatID) {
		return nil, key, errImageSource
	}
	key = store.MessageKey{ChatID: msg.ChatID, MessageID: msg.ID}
	f, err := s.store.IndexedImage(ctx, key, in.ImageOrdinal)
	if err != nil {
		return nil, key, errImageSource
	}
	return &mediaproc.VisualExtract{OK: true, Model: f.Model, DHash: f.DHash, FullVec: f.FullVec, AnimalVec: f.AnimalVec}, key, nil
}
