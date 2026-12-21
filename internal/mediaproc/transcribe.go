package mediaproc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

const transcribeTimeout = 60 * time.Second

// IsAudioAttachment reports whether an attachment is an audio or voice clip.
func IsAudioAttachment(a store.Attachment) bool {
	if a.Path == "" {
		return false
	}
	k := strings.ToLower(a.Kind)
	m := strings.ToLower(a.Mime)
	if k == "audio" || k == "voice" || strings.HasPrefix(m, "audio/") {
		return true
	}
	ext := strings.ToLower(filepath.Ext(a.Path))
	switch ext {
	case ".ogg", ".opus", ".m4a", ".mp3", ".wav", ".aac", ".flac":
		return true
	}
	return false
}

// ResolveWhisperModel finds a local ggml whisper model path. Checks explicit
// paths first, then <dataDir>/models and ~/.wazap/models so machines that
// already have wazap's local whisper model reuse it with zero duplication.
func ResolveWhisperModel(dataDir, configured string) string {
	configured = strings.TrimSpace(configured)
	if configured != "" {
		if info, err := os.Stat(configured); err == nil && !info.IsDir() {
			return configured
		}
	}
	var dirs []string
	if dataDir != "" {
		dirs = append(dirs, filepath.Join(dataDir, "models"))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		dirs = append(dirs, filepath.Join(home, ".wazap", "models"))
	}
	var names []string
	if configured != "" {
		names = append(names,
			configured,
			"ggml-"+configured+"-q5_0.bin",
			"ggml-"+configured+".bin",
		)
	} else {
		names = []string{
			"ggml-large-v3-turbo-q5_0.bin",
			"ggml-large-v3-q5_0.bin",
			"ggml-medium-q5_0.bin",
			"ggml-small-q5_0.bin",
			"ggml-base.bin",
		}
	}
	for _, dir := range dirs {
		for _, name := range names {
			p := filepath.Join(dir, name)
			if info, err := os.Stat(p); err == nil && !info.IsDir() {
				return p
			}
		}
	}
	return ""
}

// TranscribeAvailable reports whether whisper-cli, ffmpeg, and a local model are present.
func TranscribeAvailable(dataDir, model string) bool {
	return FindBinary("whisper-cli") != "" && FindBinary("ffmpeg") != "" && ResolveWhisperModel(dataDir, model) != ""
}

// TranscribeFile converts an audio file to 16kHz mono WAV via ffmpeg and
// transcribes it locally with whisper-cli.
func TranscribeFile(ctx context.Context, dataDir, model, audioPath, language string) (string, error) {
	whisper := FindBinary("whisper-cli")
	if whisper == "" {
		return "", errors.New("whisper-cli is not installed")
	}
	ff := FindBinary("ffmpeg")
	if ff == "" {
		return "", errors.New("ffmpeg is not installed")
	}
	modelPath := ResolveWhisperModel(dataDir, model)
	if modelPath == "" {
		return "", errors.New("no local whisper model found; set MEZZENGER_WHISPER_MODEL")
	}
	if _, err := os.Stat(audioPath); err != nil {
		return "", err
	}
	tmpDir, err := os.MkdirTemp("", "mezzenger-whisper-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmpDir)
	wavPath := filepath.Join(tmpDir, "clip.wav")

	var stdout bytes.Buffer
	err = withHelperSlot(ctx, func() error {
		tctx, cancel := context.WithTimeout(ctx, transcribeTimeout)
		defer cancel()
		if convErr := exec.CommandContext(tctx, ff,
			"-y", "-v", "error", "-i", audioPath,
			"-ar", "16000", "-ac", "1", "-c:a", "pcm_s16le", wavPath).Run(); convErr != nil {
			return fmt.Errorf("ffmpeg audio convert: %w", convErr)
		}
		lang := strings.TrimSpace(language)
		if lang == "" {
			lang = "auto"
		}
		cmd := exec.CommandContext(tctx, whisper,
			"-m", modelPath, "-f", wavPath, "-l", lang, "-nt", "-np")
		cmd.Stdout = &stdout
		return cmd.Run()
	})
	if err != nil {
		return "", err
	}
	return CleanText(stdout.String(), TranscriptTextMax), nil
}

// TranscribeAttachments transcribes all audio/voice attachments of one message.
func TranscribeAttachments(ctx context.Context, dataDir, model string, atts []store.Attachment, language string) (string, error) {
	var parts []string
	var lastErr error
	anyOK := false
	for _, a := range atts {
		if !IsAudioAttachment(a) {
			continue
		}
		if _, err := os.Stat(a.Path); err != nil {
			lastErr = err
			continue
		}
		txt, err := TranscribeFile(ctx, dataDir, model, a.Path, language)
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			lastErr = err
			continue
		}
		anyOK = true
		if txt != "" {
			parts = append(parts, txt)
		}
	}
	if !anyOK && lastErr != nil {
		return "", lastErr
	}
	if len(parts) == 0 {
		return "", nil
	}
	joined := strings.Join(parts, "\n---\n")
	if utf8.RuneCountInString(joined) > TranscriptTextMax {
		return string([]rune(joined)[:TranscriptTextMax]), nil
	}
	return joined, nil
}
