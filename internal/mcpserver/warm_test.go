package mcpserver

import (
	"context"
	"testing"
	"time"
)

type countingEmbedder struct{ calls chan []string }

func (countingEmbedder) Name() string { return "counting" }
func (countingEmbedder) Dims() int    { return 1 }
func (c countingEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	c.calls <- texts
	<-ctx.Done() // A model that is still loading must not delay the tool call.
	return nil, ctx.Err()
}

func TestToolCallsWarmTheLocalModelOnce(t *testing.T) {
	emb := countingEmbedder{calls: make(chan []string, 8)}
	f := newFixtureWithOptions(t, Options{WarmEmbedder: emb})
	f.seed(t)
	call(t, f.session, "get_status", map[string]any{})
	call(t, f.session, "feed", map[string]any{})
	select {
	case texts := <-emb.calls:
		t.Fatalf("a polled tool woke the model: %q", texts)
	case <-time.After(50 * time.Millisecond):
	}
	call(t, f.session, "list_chats", map[string]any{})
	select {
	case texts := <-emb.calls:
		if len(texts) != 1 || texts[0] != warmText {
			t.Fatalf("warm-up must not send archive text: %q", texts)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first tool call did not wake the model")
	}
	call(t, f.session, "list_chats", map[string]any{})
	call(t, f.session, "catch_up", map[string]any{})
	select {
	case texts := <-emb.calls:
		t.Fatalf("woke the model twice: %q", texts)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestWarmerWaitsBetweenWakeUps(t *testing.T) {
	var w embedWarmer
	start := time.Now()
	if !w.due(start) || w.due(start.Add(warmAfter-time.Second)) || !w.due(start.Add(warmAfter)) {
		t.Fatal("the model should be woken once per interval")
	}
}
