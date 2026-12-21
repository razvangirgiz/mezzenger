package mcpserver

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/razvangirgiz/mezzenger/internal/live"
)

func TestArchiveOverviewReadsExpiredStatusFile(t *testing.T) {
	f := newFixture(t)
	lock, err := live.TryLock(filepath.Dir(f.path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Release() })
	tracker := live.NewStatusTracker(live.StatusPath(f.path))
	tracker.Set(live.StatusExpired, "cookies rejected")

	res := call(t, f.session, "archive_overview", map[string]any{})
	if res.IsError {
		t.Fatalf("overview: %s", resultText(t, res))
	}
	out := structured(t, res)
	if out["live_connected"] != false || out["live_expired"] != true {
		t.Fatalf("status: %#v", out)
	}
	if out["live_detail"] != "cookies rejected" || out["live_status_path"] != live.StatusPath(f.path) {
		t.Fatalf("detail: %#v", out)
	}
	if out["live_stale"] != false {
		t.Fatalf("held lock reported stale: %#v", out)
	}
	text := resultText(t, res)
	if !strings.Contains(text, "live: expired") || !strings.Contains(text, "cookies rejected") {
		t.Fatalf("overview text:\n%s", text)
	}
}

func TestArchiveOverviewUsesLiveReporter(t *testing.T) {
	reporter := &statusLive{fakeLive: fakeLive{ready: true}, connected: true}
	f := newFixtureWithOptions(t, Options{Live: reporter})
	stale := live.NewStatusTracker(live.StatusPath(f.path))
	stale.Set(live.StatusExpired, "stale file")

	res := call(t, f.session, "archive_overview", map[string]any{})
	if res.IsError {
		t.Fatalf("overview: %s", resultText(t, res))
	}
	out := structured(t, res)
	if out["live_connected"] != true || out["live_expired"] != false {
		t.Fatalf("reporter ignored: %#v", out)
	}
	if strings.Contains(resultText(t, res), "stale file") {
		t.Fatalf("stale file leaked:\n%s", resultText(t, res))
	}
}

func TestArchiveOverviewStaleWhenProcessIsGone(t *testing.T) {
	f := newFixture(t)
	body := []byte("{\n  \"state\": \"connected\",\n  \"since\": \"2026-10-27T12:00:00Z\",\n  \"pid\": 99999999\n}\n")
	if err := os.WriteFile(live.StatusPath(f.path), body, 0o600); err != nil {
		t.Fatal(err)
	}
	res := call(t, f.session, "archive_overview", map[string]any{})
	if res.IsError {
		t.Fatalf("overview: %s", resultText(t, res))
	}
	out := structured(t, res)
	if out["live_connected"] != false || out["live_expired"] != false || out["live_stale"] != true {
		t.Fatalf("flags: %#v", out)
	}
	text := resultText(t, res)
	if !strings.Contains(text, "live: stale") || !strings.Contains(text, "99999999") || !strings.Contains(text, "not running") {
		t.Fatalf("overview text:\n%s", text)
	}
}

func TestArchiveOverviewExpiredProcessIsStillExpired(t *testing.T) {
	f := newFixture(t)
	body := []byte("{\n  \"state\": \"expired\",\n  \"detail\": \"cookies rejected\",\n  \"since\": \"2026-10-27T12:00:00Z\",\n  \"pid\": 99999999\n}\n")
	if err := os.WriteFile(live.StatusPath(f.path), body, 0o600); err != nil {
		t.Fatal(err)
	}
	res := call(t, f.session, "archive_overview", map[string]any{})
	if res.IsError {
		t.Fatalf("overview: %s", resultText(t, res))
	}
	out := structured(t, res)
	if out["live_connected"] != false || out["live_expired"] != true || out["live_stale"] != true {
		t.Fatalf("flags: %#v", out)
	}
	detail, _ := out["live_detail"].(string)
	if !strings.Contains(detail, "cookies rejected") || !strings.Contains(detail, "not running") {
		t.Fatalf("detail: %q", detail)
	}
	if !strings.Contains(resultText(t, res), "live: expired") {
		t.Fatalf("overview text:\n%s", resultText(t, res))
	}
}

func TestArchiveOverviewStaleWithoutLock(t *testing.T) {
	f := newFixture(t)
	tracker := live.NewStatusTracker(live.StatusPath(f.path))
	tracker.Set(live.StatusConnected, "")
	res := call(t, f.session, "archive_overview", map[string]any{})
	if res.IsError {
		t.Fatalf("overview: %s", resultText(t, res))
	}
	out := structured(t, res)
	if out["live_connected"] != false || out["live_stale"] != true {
		t.Fatalf("flags: %#v", out)
	}
	text := resultText(t, res)
	if !strings.Contains(text, "live: stale") || !strings.Contains(text, "not holding the live lock") {
		t.Fatalf("overview text:\n%s", text)
	}
}

func TestArchiveOverviewStaleWhenHeartbeatIsOld(t *testing.T) {
	f := newFixture(t)
	lock, err := live.TryLock(filepath.Dir(f.path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Release() })
	fresh := fmt.Sprintf("{\n  \"state\": \"connected\",\n  \"since\": \"2026-10-27T12:00:00Z\",\n  \"heartbeat\": %q,\n  \"pid\": %d\n}\n",
		time.Now().UTC().Format(time.RFC3339Nano), os.Getpid())
	if err = os.WriteFile(live.StatusPath(f.path), []byte(fresh), 0o600); err != nil {
		t.Fatal(err)
	}
	res := call(t, f.session, "archive_overview", map[string]any{})
	if res.IsError {
		t.Fatalf("overview: %s", resultText(t, res))
	}
	out := structured(t, res)
	if out["live_connected"] != true || out["live_stale"] != false {
		t.Fatalf("fresh heartbeat: %#v", out)
	}

	stale := fmt.Sprintf("{\n  \"state\": \"connected\",\n  \"since\": \"2026-10-27T12:00:00Z\",\n  \"heartbeat\": \"2020-01-01T00:00:00Z\",\n  \"pid\": %d\n}\n", os.Getpid())
	if err = os.WriteFile(live.StatusPath(f.path), []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}
	res = call(t, f.session, "archive_overview", map[string]any{})
	if res.IsError {
		t.Fatalf("overview: %s", resultText(t, res))
	}
	out = structured(t, res)
	if out["live_connected"] != false || out["live_expired"] != false || out["live_stale"] != true {
		t.Fatalf("old heartbeat flags: %#v", out)
	}
	text := resultText(t, res)
	if !strings.Contains(text, "live: stale") || !strings.Contains(text, "no heartbeat") {
		t.Fatalf("overview text:\n%s", text)
	}
}

func TestArchiveOverviewUnreadableStatus(t *testing.T) {
	f := newFixture(t)
	if err := os.WriteFile(live.StatusPath(f.path), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := call(t, f.session, "archive_overview", map[string]any{})
	if res.IsError {
		t.Fatalf("overview: %s", resultText(t, res))
	}
	out := structured(t, res)
	if out["live_connected"] != false || out["live_stale"] != true {
		t.Fatalf("flags: %#v", out)
	}
	if !strings.Contains(resultText(t, res), "live: unreadable") {
		t.Fatalf("overview text:\n%s", resultText(t, res))
	}
}

func TestMessageAge(t *testing.T) {
	now := time.Date(2026, 10, 27, 15, 0, 0, 0, time.UTC)
	cases := []struct {
		at   time.Time
		want string
	}{
		{now.Add(-30 * time.Second), "just now"},
		{now.Add(-5 * time.Minute), "5 minutes ago"},
		{now.Add(-1 * time.Minute), "1 minute ago"},
		{now.Add(-3 * time.Hour), "3 hours ago"},
		{now.Add(-10*24*time.Hour - time.Hour), "10 days ago"},
		{now.Add(time.Hour), "in the future"},
	}
	for _, tc := range cases {
		if got := messageAge(now, tc.at.UnixMilli()); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.at, got, tc.want)
		}
	}
	if messageAge(now, 0) != "" {
		t.Fatal("zero timestamp has an age")
	}
}
