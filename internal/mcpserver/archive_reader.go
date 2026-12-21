package mcpserver

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

// NewArchiveReader is deliberately separate from New. No live session,
// background tasks, tools inherited from the catalog, or environment policy.
func NewArchiveReader(path, version string) (*mcp.Server, error) {
	reader, err := store.NewArchiveReader(context.Background(), path)
	if err != nil {
		return nil, err
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: serverName, Version: version}, nil)
	local := &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)}
	a := archiveTools{reader}
	mcp.AddTool(srv, &mcp.Tool{Name: "search", Description: "Search the visible local archive using auto, hybrid (lexical fallback), or words.", Annotations: local}, a.search)
	mcp.AddTool(srv, &mcp.Tool{Name: "find_contact", Description: "Resolve a name to visible direct chat IDs.", Annotations: local}, a.findContact)
	return srv, nil
}

type archiveTools struct{ reader *store.ArchiveReader }

// Keep broad search unconditional. Explicit chat, sender or tag filters can
// change the normal server's visibility rules and are intentionally absent.
type archiveSearchInput struct {
	Concepts       [][]string `json:"concepts,omitempty" jsonschema:"Only with match=words. Supply at most 18 concepts from the question, each with 1 to 16 alphanumeric spellings (up to 40 characters each). Ranks visible direct text messages without context."`
	Query          string     `json:"query"`
	Match          string     `json:"match,omitempty"`
	IncludeContext *bool      `json:"include_context,omitempty"`
	FullText       bool       `json:"full_text,omitempty"`
	Limit          int        `json:"limit,omitempty"`
	timeFilters
}

func (a archiveTools) search(ctx context.Context, req *mcp.CallToolRequest, in archiveSearchInput) (*mcp.CallToolResult, unifiedSearchOutput, error) {
	switch in.Match {
	case "", "auto", "hybrid", "words":
	default:
		return nil, unifiedSearchOutput{}, errors.New("match must be auto, hybrid or words")
	}
	if len(in.Query) > 4096 || strings.IndexByte(in.Query, 0) >= 0 || in.Limit < 0 || in.Limit > 50 {
		return nil, unifiedSearchOutput{}, errors.New("invalid search query or limit")
	}
	if len(in.Concepts) > 0 && (in.Match != "words" || strings.TrimSpace(in.Query) == "") {
		return nil, unifiedSearchOutput{}, errors.New("concepts require the original question and match=words")
	}
	var out unifiedSearchOutput
	err := a.reader.Read(ctx, func(st *store.Store) error {
		s := server{store: st, loc: time.Local, opts: Options{EmbeddingsDisabled: true}, archiveReader: true}
		if len(in.Concepts) > 0 {
			since, until, err := s.timeRange(in.timeFilters)
			if err != nil {
				return err
			}
			res, more, err := st.ArchiveConcepts(ctx, in.Concepts, since, until, clampInt(in.Limit, 20, 50))
			if err != nil {
				return err
			}
			_, out, err = s.buildUnifiedSearchResult(ctx, in.Query, in.Query, "words", "", 0, 0, res.Hits, nil, nil, since, until, false, in.FullText, res.LexicalCapped, more, "", 0, 0, nil, searchScope{broad: true}, "")
			return err
		}
		var err error
		_, out, err = s.unifiedSearch(ctx, req, unifiedSearchInput{Query: in.Query, Match: in.Match, IncludeContext: in.IncludeContext, FullText: in.FullText, Limit: in.Limit, timeFilters: in.timeFilters})
		return err
	})
	if err != nil {
		return nil, unifiedSearchOutput{}, err
	}
	// The ordinary UI includes tips and counts about hidden results.
	out.Notes, out.NoCatchupNames = nil, nil
	out.PrivateOmitted, out.NoCatchupOmitted = 0, 0
	summary := out
	if len(in.Concepts) > 0 {
		summary.Mode = "concepts"
	}
	return textResult(renderUnifiedSearch(summary)), out, nil
}

type archiveContactInput struct {
	Name  string `json:"name"`
	Kind  string `json:"kind,omitempty"`
	Limit int    `json:"limit,omitempty"`
}

type archiveContact struct {
	ChatID string `json:"chat_id"`
	Kind   string `json:"kind"`
}

type archiveContactOutput struct {
	Matches []archiveContact `json:"matches"`
	HasMore bool             `json:"has_more"`
}

func (a archiveTools) findContact(ctx context.Context, _ *mcp.CallToolRequest, in archiveContactInput) (*mcp.CallToolResult, archiveContactOutput, error) {
	if (in.Kind != "" && in.Kind != "person") || len(in.Name) > 512 || strings.IndexByte(in.Name, 0) >= 0 || in.Limit < 0 || in.Limit > 25 {
		return nil, archiveContactOutput{}, errors.New("expected a person name and a limit up to 25")
	}
	out := archiveContactOutput{Matches: []archiveContact{}}
	err := a.reader.Read(ctx, func(st *store.Store) error {
		ids, more, err := st.ArchiveDirectChats(ctx, strings.TrimSpace(in.Name), clampInt(in.Limit, 5, 25))
		if err != nil {
			return err
		}
		out.HasMore = more
		for _, id := range ids {
			out.Matches = append(out.Matches, archiveContact{ChatID: id, Kind: "contact"})
		}
		return nil
	})
	if err != nil {
		return nil, archiveContactOutput{}, err
	}
	return nil, out, nil
}
