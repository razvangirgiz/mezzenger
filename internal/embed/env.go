package embed

import (
	"os"
	"strings"
)

// FromEnv selects the embedder from the environment.
//
// MEZZENGER_EMBED=off disables vectors. Otherwise MEZZENGER_EMBED_CMD wins
// over MEZZENGER_EMBED_URL. When neither is set, the offline hash embedder is
// used. The bool is true when embeddings are disabled.
func FromEnv() (Embedder, bool) {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MEZZENGER_EMBED"))) {
	case "off", "0", "false", "fts":
		return nil, true
	}
	if cmd := strings.TrimSpace(os.Getenv("MEZZENGER_EMBED_CMD")); cmd != "" {
		return &CommandEmbedder{Command: cmd}, false
	}
	if rawURL := strings.TrimSpace(os.Getenv("MEZZENGER_EMBED_URL")); rawURL != "" {
		return &HTTPEmbedder{
			URL:    rawURL,
			Model:  strings.TrimSpace(os.Getenv("MEZZENGER_EMBED_MODEL")),
			APIKey: strings.TrimSpace(os.Getenv("MEZZENGER_EMBED_API_KEY")),
		}, false
	}
	return Hash(), false
}
