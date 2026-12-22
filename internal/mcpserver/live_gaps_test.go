package mcpserver

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/razvangirgiz/mezzenger/internal/live"
)

func TestInboxToolsSayWhatIsMissing(t *testing.T) {
	now := time.Now().UTC()
	ago := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }
	gap := func(from, to time.Duration, newDevice bool) map[string]any {
		return map[string]any{"from": ago(from), "to": ago(to), "new_device": newDevice}
	}
	const lost, down = "Encrypted messages from", "Live has been off"
	for _, tc := range []struct {
		name            string
		status          map[string]any
		inbox, notInbox []string
		listed          int
	}{
		{"new login after an expiry",
			map[string]any{"state": "connected", "heartbeat": ago(0), "last_connected": ago(0), "gaps": []any{gap(26*time.Hour, 25*time.Hour, true)}},
			[]string{lost}, []string{down}, 1},
		{"server was off, same device",
			map[string]any{"state": "connected", "heartbeat": ago(0), "last_connected": ago(0), "gaps": []any{gap(26*time.Hour, 20*time.Hour, false)}},
			nil, []string{lost, down}, 1},
		{"old losses",
			map[string]any{"state": "connected", "heartbeat": ago(0), "last_connected": ago(0), "gaps": []any{gap(3000*time.Hour, 2990*time.Hour, true), gap(260*time.Hour, 250*time.Hour, true)}},
			nil, []string{lost, down}, 1},
		{"expired now",
			map[string]any{"state": "expired", "detail": "cookies rejected", "last_connected": ago(2 * time.Minute)},
			[]string{down + " since ", "mezzenger login"}, []string{lost}, 0},
		{"stopped for a while",
			map[string]any{"state": "disconnected", "last_connected": ago(time.Hour)},
			[]string{down + " since "}, []string{"mezzenger login"}, 0},
		{"short reconnect",
			map[string]any{"state": "disconnected", "last_connected": ago(time.Minute)},
			nil, []string{down}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			lock, err := live.TryLock(strings.TrimSuffix(live.StatusPath(f.path), "/live-status.json"))
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Release()
			tc.status["pid"], tc.status["since"] = os.Getpid(), ago(time.Hour)
			body, err := json.Marshal(tc.status)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(live.StatusPath(f.path), body, 0o600); err != nil {
				t.Fatal(err)
			}
			for _, tool := range []string{"catch_up", "work_inbox", "feed"} {
				text := resultText(t, call(t, f.session, tool, map[string]any{}))
				for _, want := range tc.inbox {
					if !strings.Contains(text, want) {
						t.Errorf("%s does not say %q:\n%s", tool, want, text)
					}
				}
				for _, not := range tc.notInbox {
					if strings.Contains(text, not) {
						t.Errorf("%s says %q:\n%s", tool, not, text)
					}
				}
			}
			res := call(t, f.session, "get_status", map[string]any{})
			listed, _ := structured(t, res)["live_gaps"].([]any)
			if len(listed) != tc.listed {
				t.Errorf("get_status lists %d gaps, want %d:\n%s", len(listed), tc.listed, resultText(t, res))
			}
			text := resultText(t, res)
			if n := strings.Count(text, "\nmissing: ") + strings.Count(text, "\nlive was off: "); n != tc.listed {
				t.Errorf("get_status text:\n%s", text)
			}
		})
	}
}

func TestArchiveWithoutLiveHasNoNotes(t *testing.T) {
	f := newFixture(t)
	if text := resultText(t, call(t, f.session, "catch_up", map[string]any{})); strings.Contains(text, "missing") || strings.Contains(text, "has been off") {
		t.Fatalf("catch_up:\n%s", text)
	}
}
