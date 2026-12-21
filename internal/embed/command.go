package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// CommandEmbedder runs a local program. The program reads JSON
// {"texts":["..."]} on stdin and writes JSON {"vectors":[[...]]} on stdout.
// The value is an executable and arguments split on spaces, not a shell line.
type CommandEmbedder struct {
	Command string

	mu   sync.Mutex
	dims int
}

func (c *CommandEmbedder) Name() string { return "cmd:" + strings.TrimSpace(c.Command) }

func (c *CommandEmbedder) Dims() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dims
}

type commandRequest struct {
	Texts []string `json:"texts"`
}

type commandResponse struct {
	Vectors [][]float64 `json:"vectors"`
}

func (c *CommandEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	fields := strings.Fields(c.Command)
	if len(fields) == 0 {
		return nil, errors.New("embed command is empty")
	}
	payload, err := json.Marshal(commandRequest{Texts: texts})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, fields[0], fields[1:]...)
	cmd.Stdin = bytes.NewReader(payload)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err = cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return nil, fmt.Errorf("embed command: %s", msg)
	}
	var resp commandResponse
	if err = json.Unmarshal(stdout.Bytes(), &resp); err != nil {
		return nil, fmt.Errorf("embed command output: %w", err)
	}
	if len(resp.Vectors) != len(texts) {
		return nil, fmt.Errorf("embed command returned %d vectors for %d texts", len(resp.Vectors), len(texts))
	}
	out := make([][]float32, len(resp.Vectors))
	dims := 0
	for i, vec := range resp.Vectors {
		if len(vec) == 0 {
			return nil, fmt.Errorf("embed command returned an empty vector at %d", i)
		}
		if dims == 0 {
			dims = len(vec)
		}
		if len(vec) != dims {
			return nil, fmt.Errorf("embed command returned mixed vector lengths")
		}
		out[i] = make([]float32, len(vec))
		for j, x := range vec {
			out[i][j] = float32(x)
		}
	}
	c.mu.Lock()
	c.dims = dims
	c.mu.Unlock()
	return out, nil
}
