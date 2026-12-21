package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// HTTPEmbedder calls an OpenAI-compatible embeddings endpoint, for example a
// local model server. The API key is optional. Nothing is sent when URL is empty.
type HTTPEmbedder struct {
	URL    string
	Model  string
	APIKey string
	Client *http.Client

	mu   sync.Mutex
	dims int
}

func (h *HTTPEmbedder) Name() string {
	model := strings.TrimSpace(h.Model)
	if model == "" {
		model = "local"
	}
	host := h.URL
	if parsed, err := url.Parse(h.URL); err == nil && parsed.Host != "" {
		host = parsed.Host
	}
	return "http:" + model + "@" + host
}

func (h *HTTPEmbedder) Dims() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.dims
}

type httpEmbedRequest struct {
	Model string   `json:"model,omitempty"`
	Input []string `json:"input"`
}

type httpEmbedResponse struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float64 `json:"embedding"`
	} `json:"data"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (h *HTTPEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if strings.TrimSpace(h.URL) == "" {
		return nil, fmt.Errorf("embed url is empty")
	}
	model := strings.TrimSpace(h.Model)
	if model == "" {
		model = "local"
	}
	payload, err := json.Marshal(httpEmbedRequest{Model: model, Input: texts})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.URL, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if key := strings.TrimSpace(h.APIKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	client := h.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embed endpoint: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("embed endpoint returned HTTP %d", resp.StatusCode)
	}
	var parsed httpEmbedResponse
	if err = json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("embed endpoint output: %w", err)
	}
	if parsed.Error != nil && parsed.Error.Message != "" {
		return nil, fmt.Errorf("embed endpoint: %s", parsed.Error.Message)
	}
	if len(parsed.Data) != len(texts) {
		return nil, fmt.Errorf("embed endpoint returned %d vectors for %d texts", len(parsed.Data), len(texts))
	}
	out := make([][]float32, len(texts))
	dims := 0
	for _, item := range parsed.Data {
		if item.Index < 0 || item.Index >= len(out) {
			return nil, fmt.Errorf("embed endpoint returned index %d", item.Index)
		}
		if len(item.Embedding) == 0 {
			return nil, fmt.Errorf("embed endpoint returned an empty vector")
		}
		if dims == 0 {
			dims = len(item.Embedding)
		}
		if len(item.Embedding) != dims {
			return nil, fmt.Errorf("embed endpoint returned mixed vector lengths")
		}
		vec := make([]float32, len(item.Embedding))
		for i, x := range item.Embedding {
			vec[i] = float32(x)
		}
		out[item.Index] = vec
	}
	for i, vec := range out {
		if vec == nil {
			return nil, fmt.Errorf("embed endpoint omitted index %d", i)
		}
	}
	h.mu.Lock()
	h.dims = dims
	h.mu.Unlock()
	return out, nil
}
