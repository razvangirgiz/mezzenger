package mediaproc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	visualQueryTimeout   = 30 * time.Second
	visualBatchTimeout   = 180 * time.Second
	visualBatchSize      = 32
	visualMaxStdoutBytes = 16 * 1024 * 1024
	visualMaxStderrBytes = 64 * 1024
)

type limitedBuffer struct {
	buf      bytes.Buffer
	max      int
	overflow bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.buf.Len()+len(p) > l.max {
		l.overflow = true
		return 0, fmt.Errorf("output exceeded %d bytes", l.max)
	}
	return l.buf.Write(p)
}

// VisualInfo describes the installed vision-embed helper.
type VisualInfo struct {
	Version string `json:"version"`
	Backend string `json:"backend"`
	Model   string `json:"model"`
	Dims    int    `json:"dims"`
	Quant   string `json:"quant"`
	PHash   string `json:"phash"`
	Animals bool   `json:"animals"`
}

// VisualExtract holds one image's decoded output from vision-embed.
type VisualExtract struct {
	Path        string
	OK          bool
	Error       string
	Width       int
	Height      int
	DHash       string
	DHashRot    []string
	Model       string
	Dims        int
	FullVec     []byte
	AnimalVec   []byte
	AnimalLabel string
	AnimalConf  float64
}

type rawVisualExtract struct {
	Path        string   `json:"path"`
	OK          bool     `json:"ok"`
	Error       string   `json:"error"`
	Width       int      `json:"width"`
	Height      int      `json:"height"`
	DHash       string   `json:"dhash"`
	DHashRot    []string `json:"dhash_rot"`
	Model       string   `json:"model"`
	Dims        int      `json:"dims"`
	Vec         string   `json:"vec"`
	AnimalVec   string   `json:"animal_vec"`
	AnimalLabel string   `json:"animal_label"`
	AnimalConf  float64  `json:"animal_conf"`
}

var (
	visualInfoMu    sync.Mutex
	visualInfoCache = map[string]VisualInfo{}

	// Test seams; production always runs the real vision-embed binary.
	extractVisualQueryFn = extractVisualQueryExec
	extractVisualBatchFn = extractVisualBatchExec
	visualInfoFn         = visualInfoExec
)

// FindVisionEmbed locates the shared vision-embed executable.
// Resolution order: MEZZENGER_VISION_EMBED_BIN, VISION_EMBED_BIN, PATH,
// ~/.local/bin/vision-embed, <dataDir>/bin/vision-embed, and Homebrew prefixes.
func FindVisionEmbed(dataDir string) string {
	for _, envKey := range []string{"MEZZENGER_VISION_EMBED_BIN", "VISION_EMBED_BIN"} {
		if p := strings.TrimSpace(os.Getenv(envKey)); p != "" {
			if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
				return p
			}
		}
	}
	var extra []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		extra = append(extra, filepath.Join(home, ".local", "bin", "vision-embed"))
	}
	if dataDir != "" {
		extra = append(extra, filepath.Join(dataDir, "bin", "vision-embed"))
	}
	return FindBinary("vision-embed", extra...)
}

// VisualAvailable reports whether the vision-embed helper binary is installed.
func VisualAvailable(dataDir string) bool {
	return FindVisionEmbed(dataDir) != ""
}

// VisualBackendInfo queries and caches `vision-embed info`.
func VisualBackendInfo(ctx context.Context, dataDir string) (VisualInfo, error) {
	return visualInfoFn(ctx, dataDir)
}

func visualInfoExec(ctx context.Context, dataDir string) (VisualInfo, error) {
	bin := FindVisionEmbed(dataDir)
	if bin == "" {
		return VisualInfo{}, errors.New("vision-embed binary not found (install to ~/.local/bin/vision-embed or set VISION_EMBED_BIN)")
	}
	visualInfoMu.Lock()
	if info, ok := visualInfoCache[bin]; ok {
		visualInfoMu.Unlock()
		return info, nil
	}
	visualInfoMu.Unlock()

	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(runCtx, bin, "info").Output()
	if err != nil {
		return VisualInfo{}, fmt.Errorf("vision-embed info: %w", err)
	}
	var info VisualInfo
	if err = json.Unmarshal(bytes.TrimSpace(out), &info); err != nil {
		return VisualInfo{}, fmt.Errorf("parse vision-embed info: %w", err)
	}
	if info.Model == "" || info.Dims <= 0 {
		return VisualInfo{}, errors.New("vision-embed info returned empty model or dims")
	}
	visualInfoMu.Lock()
	visualInfoCache[bin] = info
	visualInfoMu.Unlock()
	return info, nil
}

// ExtractVisualQuery extracts visual features + 8-way dihedral dHashes for a query image.
func ExtractVisualQuery(ctx context.Context, dataDir, imagePath string) (*VisualExtract, error) {
	return extractVisualQueryFn(ctx, dataDir, imagePath)
}

func extractVisualQueryExec(ctx context.Context, dataDir, imagePath string) (*VisualExtract, error) {
	bin := FindVisionEmbed(dataDir)
	if bin == "" {
		return nil, errors.New("vision-embed binary not found (install to ~/.local/bin/vision-embed or set VISION_EMBED_BIN)")
	}
	var res *VisualExtract
	err := withHelperSlot(ctx, func() error {
		runCtx, cancel := context.WithTimeout(ctx, visualQueryTimeout)
		defer cancel()
		var stdout = limitedBuffer{max: visualMaxStdoutBytes}
		var stderr = limitedBuffer{max: visualMaxStderrBytes}
		cmd := exec.CommandContext(runCtx, bin, "extract", "--rotations", "--", imagePath)
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			if stdout.overflow {
				return errors.New("vision-embed extract output exceeded limit")
			}
			msg := strings.TrimSpace(stderr.buf.String())
			if msg != "" {
				return fmt.Errorf("vision-embed extract: %s", msg)
			}
			return fmt.Errorf("vision-embed extract: %w", err)
		}
		line := strings.TrimSpace(stdout.buf.String())
		if line == "" {
			return errors.New("vision-embed returned empty output")
		}
		parsed, err := decodeVisualExtractLine([]byte(line))
		if err != nil {
			return err
		}
		if !parsed.OK {
			return fmt.Errorf("cannot analyze image: %s", parsed.Error)
		}
		res = &parsed
		return nil
	})
	return res, err
}

// ExtractVisualBatch extracts visual features for a batch of local image files
// in one `vision-embed extract --stdin` process.
func ExtractVisualBatch(ctx context.Context, dataDir string, paths []string) ([]VisualExtract, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	return extractVisualBatchFn(ctx, dataDir, paths)
}

func extractVisualBatchExec(ctx context.Context, dataDir string, paths []string) ([]VisualExtract, error) {
	bin := FindVisionEmbed(dataDir)
	if bin == "" {
		return nil, errors.New("vision-embed binary not found")
	}
	var out []VisualExtract
	err := withHelperSlot(ctx, func() error {
		runCtx, cancel := context.WithTimeout(ctx, visualBatchTimeout)
		defer cancel()
		var stdin bytes.Buffer
		for _, p := range paths {
			if strings.ContainsRune(p, '\x00') {
				return errors.New("vision-embed batch: image path contains NUL byte")
			}
			stdin.WriteString(p)
			stdin.WriteByte(0)
		}
		var stdout = limitedBuffer{max: visualMaxStdoutBytes}
		var stderr = limitedBuffer{max: visualMaxStderrBytes}
		cmd := exec.CommandContext(runCtx, bin, "extract", "--stdin0")
		cmd.Stdin = &stdin
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			if stdout.overflow {
				return errors.New("vision-embed batch output exceeded limit")
			}
			msg := strings.TrimSpace(stderr.buf.String())
			if msg != "" {
				return fmt.Errorf("vision-embed batch: %s", msg)
			}
			return fmt.Errorf("vision-embed batch: %w", err)
		}
		sc := bufio.NewScanner(&stdout.buf)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			raw := bytes.TrimSpace(sc.Bytes())
			if len(raw) == 0 {
				continue
			}
			parsed, err := decodeVisualExtractLine(raw)
			if err != nil {
				return err
			}
			out = append(out, parsed)
		}
		return sc.Err()
	})
	return out, err
}

func decodeVisualExtractLine(line []byte) (VisualExtract, error) {
	var raw rawVisualExtract
	if err := json.Unmarshal(line, &raw); err != nil {
		return VisualExtract{}, fmt.Errorf("parse vision-embed output: %w", err)
	}
	out := VisualExtract{
		Path:        raw.Path,
		OK:          raw.OK,
		Error:       raw.Error,
		Width:       raw.Width,
		Height:      raw.Height,
		DHash:       raw.DHash,
		DHashRot:    raw.DHashRot,
		Model:       raw.Model,
		Dims:        raw.Dims,
		AnimalLabel: raw.AnimalLabel,
		AnimalConf:  raw.AnimalConf,
	}
	if !raw.OK {
		return out, nil
	}
	vec, err := base64.StdEncoding.DecodeString(raw.Vec)
	if err != nil {
		return VisualExtract{}, fmt.Errorf("decode visual vec: %w", err)
	}
	if raw.Dims <= 0 || len(vec) != raw.Dims {
		return VisualExtract{}, fmt.Errorf("unexpected visual vec length %d (dims=%d)", len(vec), raw.Dims)
	}
	out.FullVec = vec
	if raw.AnimalVec != "" {
		avec, err := base64.StdEncoding.DecodeString(raw.AnimalVec)
		if err == nil && len(avec) == raw.Dims {
			out.AnimalVec = avec
		}
	}
	return out, nil
}
