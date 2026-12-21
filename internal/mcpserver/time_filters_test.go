package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestCalendarDayFilters(t *testing.T) {
	for _, tc := range []struct{ day, start, end string }{
		{"2024-03-31", "2024-03-30T23:00:00Z", "2024-03-31T22:00:00Z"},
		{"2024-10-27", "2024-10-26T22:00:00Z", "2024-10-27T23:00:00Z"},
	} {
		t.Run(tc.day, func(t *testing.T) {
			ctx := context.Background()
			f := newFixtureWithOptions(t, Options{EmbeddingsDisabled: true})
			start, _ := time.Parse(time.RFC3339, tc.start)
			end, _ := time.Parse(time.RFC3339, tc.end)
			if err := f.store.UpsertChat(ctx, store.Chat{ID: "scope", Kind: "group"}); err != nil {
				t.Fatal(err)
			}
			for id, ts := range map[string]int64{"beforeday": start.UnixMilli() - 1, "firstminute": start.UnixMilli(), "lastminute": end.UnixMilli() - 1, "nextday": end.UnixMilli()} {
				if err := f.store.UpsertMessages(ctx, []store.Message{{ChatID: "scope", ID: id, SenderID: "s", Kind: "text", Text: "marker " + id, TS: ts}}); err != nil {
					t.Fatal(err)
				}
			}
			vectors := connectNamedClient(t, New(f.store, Options{Location: time.UTC}), "test-client")
			for _, variant := range []string{"read_messages", "search", "search_messages", "semantic_search", "search/hybrid", "semantic_search/vectors"} {
				t.Run(variant, func(t *testing.T) {
					tool, _, active := strings.Cut(variant, "/")
					session := f.session
					if active {
						session = vectors
					}
					args := map[string]any{"chat_id": "scope", "since": tc.day, "until": tc.day, "timezone": "Europe/Berlin"}
					if tool != "read_messages" {
						args["query"] = "marker"
					}
					if tool == "search" {
						args["match"] = "words"
						if active {
							args["match"] = "hybrid"
						}
					}
					check := func(wantLast bool) {
						t.Helper()
						r := call(t, session, tool, args)
						if r.IsError {
							t.Fatal(resultText(t, r))
						}
						b, _ := json.Marshal(r.StructuredContent)
						for _, out := range []string{string(b), resultText(t, r)} {
							if !strings.Contains(out, "firstminute") || strings.Contains(out, "lastminute") != wantLast || strings.Contains(out, "beforeday") || strings.Contains(out, "nextday") {
								t.Fatalf("window %+v: %s", args, out)
							}
						}
					}
					check(true)
					args["until"] = end.Add(-time.Millisecond).Format(time.RFC3339Nano)
					check(false)
					args["until"] = tc.start
					if r := call(t, session, tool, args); !r.IsError || !strings.Contains(resultText(t, r), "later than since") {
						t.Fatal("empty explicit interval accepted")
					}
					args["timezone"] = "Not/A_Zone"
					if r := call(t, session, tool, args); !r.IsError || !strings.Contains(resultText(t, r), "timezone") {
						t.Fatal("unknown zone silently accepted")
					}
				})
			}
		})
	}
}

func TestDateUntilDefaultLocationAndSchema(t *testing.T) {
	f := newFixtureWithOptions(t, Options{Location: time.FixedZone("server", 3*3600)})
	f.seed(t)
	r := call(t, f.session, "read_messages", map[string]any{"chat_id": "200", "since": "2026-10-20", "until": "2026-10-20"})
	if r.IsError || len(items(t, structured(t, r), "messages")) != 2 {
		t.Fatal(resultText(t, r))
	}
	if got := int64(number(t, structured(t, r), "since_ms")); got != time.Date(2026, 10, 19, 21, 0, 0, 0, time.UTC).UnixMilli() {
		t.Fatalf("server location ignored: %d", got)
	}
	seen := 0
	for tool, err := range f.session.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		props, _ := tool.InputSchema.(map[string]any)["properties"].(map[string]any)
		if props["until"] == nil {
			continue
		}
		seen++
		for name, words := range map[string][]string{"since": {"inclusive"}, "until": {"YYYY-MM-DD", "inclusive", "exclusive", "RFC3339"}, "timezone": {"IANA"}} {
			b, _ := json.Marshal(props[name])
			for _, word := range words {
				if !strings.Contains(string(b), word) {
					t.Errorf("%s.%s missing %s: %s", tool.Name, name, word, b)
				}
			}
		}
	}
	if seen != 5 {
		t.Fatalf("saw %d tools with until", seen)
	}
}

func TestLocalDateBoundaries(t *testing.T) {
	for _, tc := range []struct{ zone, day, start, end string }{
		{"Asia/Amman", "2021-10-29", "2021-10-28T21:00:00Z", "2021-10-29T22:00:00Z"},
		{"America/Santiago", "2024-09-08", "2024-09-08T04:00:00Z", "2024-09-09T03:00:00Z"},
		{"Atlantic/Azores", "2024-10-27", "2024-10-27T00:00:00Z", "2024-10-28T01:00:00Z"},
		{"America/Havana", "2024-11-03", "2024-11-03T04:00:00Z", "2024-11-04T05:00:00Z"},
	} {
		lo, hi, err := (&server{loc: time.UTC}).timeRange(timeFilters{Since: tc.day, Until: tc.day, Timezone: tc.zone})
		start, end := time.UnixMilli(lo).UTC().Format(time.RFC3339), time.UnixMilli(hi).UTC().Format(time.RFC3339)
		if err != nil || start != tc.start || end != tc.end {
			t.Errorf("%s %s: %s to %s, %v", tc.zone, tc.day, start, end, err)
		}
	}
}

func TestSinceTimezoneOnRelatedTools(t *testing.T) {
	f := newFixture(t)
	f.seed(t)
	const zone = "Asia/Tokyo"
	for _, tool := range []string{"read_messages", "summarize_chat", "catch_up"} {
		args := map[string]any{"timezone": zone, "since": "2026-10-20"}
		if tool != "catch_up" {
			args["chat_id"] = "200"
		}
		if tool == "read_messages" {
			delete(args, "since")
			args["after"] = "2026-10-20"
		}
		r := call(t, f.session, tool, args)
		if r.IsError {
			t.Fatal(resultText(t, r))
		}
		out := structured(t, r)
		if out["since"] != "2026-10-19T15:00:00Z" {
			t.Errorf("%s window %v", tool, out["since"])
		}
		args["timezone"] = "../zone"
		if r := call(t, f.session, tool, args); !r.IsError {
			t.Errorf("%s accepted invalid timezone", tool)
		}
	}
}
