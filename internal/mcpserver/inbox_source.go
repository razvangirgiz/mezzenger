package mcpserver

import "strings"

// inboxSource tells the client how to interpret results from the local archive.
type inboxSource struct {
	LiveState string `json:"live_state"`
	LastSync  string `json:"last_live_sync,omitempty"`
}

func (s *server) inboxSource() inboxSource {
	view := s.liveOverview()
	return inboxSource{LiveState: view.label, LastSync: s.when(view.lastSync.UnixMilli())}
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
	return b.String()
}
