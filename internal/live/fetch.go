package live

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix/useragent"
)

// FileFetcher reads one remote media file. limit is the most bytes the caller
// will keep. An implementation returns an error instead of a larger body.
type FileFetcher interface {
	Fetch(ctx context.Context, rawURL string, limit int64) ([]byte, error)
}

// HTTPFetcher downloads a Messenger media URL. It accepts http and https only.
type HTTPFetcher struct {
	Client *http.Client
}

var defaultMediaClient = &http.Client{
	Timeout: 60 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return fmt.Errorf("too many redirects")
		}
		if req.URL.Scheme != "https" && req.URL.Scheme != "http" {
			return fmt.Errorf("unsupported media url")
		}
		return nil
	},
}

// Fetch downloads rawURL and refuses a body larger than limit.
func (f HTTPFetcher) Fetch(ctx context.Context, rawURL string, limit int64) ([]byte, error) {
	if limit <= 0 {
		limit = maxMediaBytes
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("media url: %w", err)
	}
	if (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
		return nil, fmt.Errorf("unsupported media url")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "*/*")
	req.Header.Set("User-Agent", useragent.UserAgent)
	client := f.Client
	if client == nil {
		client = defaultMediaClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("media download returned %s", resp.Status)
	}
	if resp.ContentLength > limit {
		return nil, fmt.Errorf("media is larger than %d bytes", limit)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("media is larger than %d bytes", limit)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("media is empty")
	}
	return data, nil
}
