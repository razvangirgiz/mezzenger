package mcpserver

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestCompactToolDiscovery(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.seed(t)
	for _, compact := range []bool{false, true} {
		for _, allowSend := range []bool{false, true} {
			srv := New(f.store, Options{CompactTools: compact, AllowSend: allowSend})
			for _, name := range []string{"codex", "legacy-script"} {
				cs := connectNamedClient(t, srv, name)
				instructions := cs.InitializeResult().Instructions
				if !strings.Contains(instructions, "read receipt") || strings.Contains(instructions, "Every write to Messenger") {
					t.Errorf("inconsistent receipt instructions for %s, allowSend=%t", name, allowSend)
				}
				listed := map[string]bool{}
				for tool, err := range cs.Tools(ctx, nil) {
					if err != nil {
						t.Fatal(err)
					}
					listed[tool.Name] = true
					if tool.Name == "mark_read" {
						a := tool.Annotations
						if a == nil || a.OpenWorldHint == nil || !*a.OpenWorldHint || a.ReadOnlyHint || a.IdempotentHint {
							t.Errorf("mark_read can send a receipt on every call: %+v", a)
						}
						if !strings.Contains(tool.Description, "read receipt") || !strings.Contains(tool.Description, "without -allow-send") {
							t.Errorf("missing receipt warning: %s", tool.Description)
						}
					}
					if (tool.OutputSchema == nil) != (name == "codex") {
						t.Errorf("%s unexpected output schema for %s", name, tool.Name)
					}
				}
				for _, tool := range []string{"search", "search_by_image", "read_messages", "mark_read", "get_media", "find_contacts", "get_status", "catch_up", "save_reply_draft", "link_chat"} {
					if !listed[tool] {
						t.Errorf("missing primary tool %s", tool)
					}
				}
				for _, tool := range []string{"get_attachment", "search_messages", "semantic_search", "archive_overview", "accept_fact_proposal", "set_chat_label"} {
					if listed[tool] == compact {
						t.Errorf("compact=%t discovery for %s", compact, tool)
					}
				}
				for _, tool := range []string{"send_message", "edit_message", "react_to_message", "unsend_message"} {
					if listed[tool] != allowSend {
						t.Errorf("allowSend=%t discovery for %s", allowSend, tool)
					}
				}
				if !allowSend {
					if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "send_message", Arguments: map[string]any{}}); err == nil {
						t.Fatal("unregistered send handler reachable")
					}
				}
				r := call(t, cs, "search_messages", map[string]any{"query": "factura"})
				if r.IsError || (r.StructuredContent == nil) != (name == "codex") {
					t.Errorf("legacy call failed: %+v", r)
				}
			}
		}
	}
}

func TestCompactToolsCLI(t *testing.T) {
	bin := buildTestBinary(t)
	for _, tc := range []struct {
		env, flag string
		compact   bool
	}{{"", "-compact-output", true}, {"1", "", true}, {"0", "", false}, {"false", "", false}, {"", "-compact-tools=false", false}, {"0", "-compact-tools", true}} {
		t.Setenv("MEZZENGER_COMPACT_TOOLS", tc.env)
		flags := []string{"-archive-only"}
		if tc.flag != "" {
			flags = append(flags, tc.flag)
		}
		c := startStdio(t, bin, filepath.Join(t.TempDir(), "empty.db"), flags...)
		tools := c.toolNames(t)
		if !slices.Contains(tools, "search_by_image") || slices.Contains(tools, "get_attachment") == tc.compact || slices.Contains(tools, "send_message") {
			t.Errorf("args=%+v tools=%v", tc, tools)
		}
		if _, bad := c.callTool(t, "archive_overview", map[string]any{}); bad {
			t.Error("legacy alias rejected")
		}
		c.close(t)
	}
}
