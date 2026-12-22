package mcpserver

import (
	"time"

	"github.com/razvangirgiz/mezzenger/internal/live"
)

const (
	// gapNoteAge is how long an inbox answer keeps mentioning a loss, and
	// gapListAge how long get_status lists a pause.
	gapNoteAge = 7 * 24 * time.Hour
	gapListAge = 90 * 24 * time.Hour
	gapListMax = 5
	// offNoteAfter keeps a short reconnect out of the inbox answers.
	offNoteAfter = 10 * time.Minute
)

type liveGap struct {
	From   string `json:"from"`
	To     string `json:"to"`
	FromMS int64  `json:"from_ms"`
	ToMS   int64  `json:"to_ms"`
	// EncryptedMissing means encrypted messages from then were not received.
	// Otherwise only older messages of plain groups can be missing.
	EncryptedMissing bool `json:"encrypted_missing"`
}

// gapViews lists the newest pauses, oldest first.
func (s *server) gapViews(gaps []live.Gap, now time.Time) []liveGap {
	var out []liveGap
	for _, g := range gaps {
		if now.Sub(g.To) > gapListAge {
			continue
		}
		from, to := g.From.UnixMilli(), g.To.UnixMilli()
		out = append(out, liveGap{From: s.when(from), To: s.when(to), FromMS: from, ToMS: to, EncryptedMissing: g.NewDevice})
	}
	if len(out) > gapListMax {
		out = out[len(out)-gapListMax:]
	}
	return out
}

// missingNotes says in words what the archive does not have: everything since
// live went off, and the encrypted messages lost to a new login.
func (s *server) missingNotes(view liveView, now time.Time) []string {
	var out []string
	for _, g := range view.gaps {
		if g.NewDevice && now.Sub(g.To) <= gapNoteAge {
			out = append(out, "Encrypted messages from "+s.when(g.From.UnixMilli())+" to "+s.when(g.To.UnixMilli())+" are missing here: live was off until a new login.")
		}
	}
	since := ""
	if !view.lastUp.IsZero() {
		since = " since " + s.when(view.lastUp.UnixMilli())
	}
	switch {
	case view.connected:
	case view.expired:
		out = append(out, "Live has been off"+since+": newer messages are missing here until the owner runs `mezzenger login`.")
	case since != "" && now.Sub(view.lastUp) >= offNoteAfter:
		out = append(out, "Live has been off"+since+": newer messages are not here yet.")
	}
	return out
}
