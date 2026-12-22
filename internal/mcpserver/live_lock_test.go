package mcpserver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/razvangirgiz/mezzenger/internal/live"
	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestTwoServersOneLiveThenFailover(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "archive.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	slotA := &LiveSlot{}
	slotB := &LiveSlot{}
	sessionA := connectServer(t, st, path, slotA)
	sessionB := connectServer(t, st, path, slotB)
	slots := []*LiveSlot{slotA, slotB}
	sessions := []*mcp.ClientSession{sessionA, sessionB}

	ctxA, cancelA := context.WithCancel(context.Background())
	ctxB, cancelB := context.WithCancel(context.Background())
	t.Cleanup(cancelA)
	t.Cleanup(cancelB)
	cancels := []context.CancelFunc{cancelA, cancelB}

	hold := func(slot *LiveSlot) func(context.Context) (func(), error) {
		return func(context.Context) (func(), error) {
			tracker := live.NewStatusTracker(live.StatusPath(path))
			tracker.Set(live.StatusConnected, "")
			slot.Set(&statusLive{
				fakeLive:  fakeLive{ready: true},
				connected: true,
				since:     time.Date(2026, 10, 26, 7, 0, 0, 0, time.UTC),
			})
			return func() { slot.Set(nil) }, nil
		}
	}
	go live.MaintainLive(ctxA, dir, 15*time.Millisecond, hold(slotA), nil)
	go live.MaintainLive(ctxB, dir, 15*time.Millisecond, hold(slotB), nil)

	owner := waitLiveOwner(t, slots)
	follower := 1 - owner
	res := call(t, sessions[follower], "archive_overview", map[string]any{})
	if res.IsError {
		t.Fatalf("follower overview: %s", resultText(t, res))
	}
	text := resultText(t, res)
	wantOwner := fmt.Sprintf("live owned by pid %d", os.Getpid())
	if !strings.Contains(text, wantOwner) || !strings.Contains(text, "live: connected") {
		t.Fatalf("follower overview:\n%s", text)
	}
	out := structured(t, res)
	if out["live_connected"] != true || out["live_expired"] != false {
		t.Fatalf("follower flags: %#v", out)
	}
	if int(number(t, out, "live_owner_pid")) != os.Getpid() {
		t.Fatalf("owner pid: %#v", out["live_owner_pid"])
	}

	own := call(t, sessions[owner], "archive_overview", map[string]any{})
	if own.IsError {
		t.Fatalf("owner overview: %s", resultText(t, own))
	}
	if strings.Contains(resultText(t, own), "live owned by pid") {
		t.Fatalf("owner used the follower line:\n%s", resultText(t, own))
	}
	if structured(t, own)["live_connected"] != true {
		t.Fatalf("owner flags: %#v", structured(t, own))
	}

	cancels[owner]()
	waitOtherOwner(t, slots, owner)
}

func TestArchiveOverviewFollowerReadsOwner(t *testing.T) {
	f := newFixture(t)
	lock, err := live.TryLock(filepath.Dir(f.path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Release() })
	tracker := live.NewStatusTracker(live.StatusPath(f.path))
	tracker.Set(live.StatusConnected, "")

	res := call(t, f.session, "archive_overview", map[string]any{})
	if res.IsError {
		t.Fatalf("overview: %s", resultText(t, res))
	}
	text := resultText(t, res)
	want := fmt.Sprintf("live owned by pid %d", os.Getpid())
	if !strings.Contains(text, "live: connected") || !strings.Contains(text, want) {
		t.Fatalf("overview:\n%s", text)
	}
	out := structured(t, res)
	if out["live_connected"] != true || out["live_expired"] != false {
		t.Fatalf("flags: %#v", out)
	}
	if int(number(t, out, "live_owner_pid")) != os.Getpid() {
		t.Fatalf("pid: %#v", out["live_owner_pid"])
	}
	if out["live_status_path"] != live.StatusPath(f.path) {
		t.Fatalf("path: %#v", out["live_status_path"])
	}
}

func connectServer(t *testing.T, st *store.Store, path string, client Live) *mcp.ClientSession {
	t.Helper()
	srv := New(st, Options{Version: "test", DBPath: path, Location: time.UTC, Live: client})
	left, right := mcp.NewInMemoryTransports()
	ctx := context.Background()
	serverSession, err := srv.Connect(ctx, left, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, nil)
	session, err := mcpClient.Connect(ctx, right, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func waitLiveOwner(t *testing.T, slots []*LiveSlot) int {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		hit := -1
		for i, slot := range slots {
			if !slot.OwnsLive() {
				continue
			}
			if hit >= 0 {
				t.Fatal("two servers own live")
			}
			hit = i
		}
		if hit >= 0 {
			return hit
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("no server took live")
	return -1
}

func waitOtherOwner(t *testing.T, slots []*LiveSlot, prev int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	other := 1 - prev
	for time.Now().Before(deadline) {
		if slots[0].OwnsLive() && slots[1].OwnsLive() {
			t.Fatal("two servers own live after release")
		}
		if slots[other].OwnsLive() && !slots[prev].OwnsLive() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("follower did not take over live")
}
