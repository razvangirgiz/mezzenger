package mcpserver

import (
	"strings"
	"time"
)

// inboxSource tells the client how to interpret results from the local archive.
type inboxSource struct {
	LiveState string `json:"live_state"`
	LastSync  string `json:"last_live_sync,omitempty"`
	// Missing says which messages the archive does not have, so that their
	// absence is not read as silence.
	Missing []string `json:"missing,omitempty"`
}

func (s *server) inboxSource() inboxSource {
	view := s.liveOverview()
	return inboxSource{LiveState: view.label, LastSync: s.when(view.lastSync.UnixMilli()), Missing: s.missingNotes(view, time.Now())}
}

func (v inboxSource) text() string {
	var b strings.Builder
	if v.LiveState == "connected" {
		b.WriteString("Source: local archive. Messenger live connected.")
	} else {
		b.WriteString("Source: local archive only. Messenger live " + v.LiveState + ".")
	}
	if v.LastSync != "" {
		b.WriteString(" Last live data recorded: " + v.LastSync + ".")
	}
	for _, note := range v.Missing {
		b.WriteString(" " + note)
	}
	return b.String()
}
