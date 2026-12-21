package fbexport

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func BenchmarkImport(b *testing.B) {
	root := b.TempDir()
	const threads, perThread = 25, 400
	for c := range threads {
		dir := filepath.Join(root, "messages", "inbox", fmt.Sprintf("ana_%d", c))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			b.Fatal(err)
		}
		payload := threadJSON{Title: "Ana", Participants: []participantJSON{{Name: "Ana"}, {Name: "Owner"}}}
		for i := range perThread {
			m := messageJSON{
				SenderName:  []string{"Ana", "Owner"}[i%2],
				TimestampMS: 1700000000000 + int64(c*perThread+i)*1000,
				Content:     fmt.Sprintf("Mai vorbim despre factură și proiectul %d mâine la Brașov.", i),
			}
			if i%4 == 0 {
				m.Reactions = []reactionJSON{{Actor: "Owner", Reaction: "👍"}}
			}
			payload.Messages = append(payload.Messages, m)
		}
		data, err := json.Marshal(payload)
		if err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "message_1.json"), data, 0o600); err != nil {
			b.Fatal(err)
		}
	}
	ctx := context.Background()
	opts := Options{Root: root, Me: "Owner"}
	for _, tc := range []struct {
		name   string
		replay bool
	}{{"Fresh", false}, {"Replay", true}} {
		b.Run(tc.name, func(b *testing.B) {
			path := filepath.Join(b.TempDir(), "archive.db")
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				st, err := store.Open(path)
				if err != nil {
					b.Fatal(err)
				}
				if tc.replay {
					if _, err := Import(ctx, st, opts); err != nil {
						b.Fatal(err)
					}
				}
				b.StartTimer()
				stats, err := Import(ctx, st, opts)
				b.StopTimer()
				if err != nil || stats.Messages != threads*perThread {
					b.Fatalf("import: %+v, %v", stats, err)
				}
				if err := st.Close(); err != nil {
					b.Fatal(err)
				}
				if err := os.Remove(path); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
