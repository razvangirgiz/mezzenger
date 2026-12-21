// Package mediaproc provides opt-in local OCR (Apple Vision on macOS with
// tesseract fallback), local document text extraction (PDF, Office, ODF, plain
// text/CSV/HTML), local voice note transcription (whisper-cli + ffmpeg), and
// token-budgeted media rendering (resized JPEG views, scrolling-screenshot
// strip tiling, 6-frame video contact sheets, and PDF page renders).
// Everything stays strictly local on the machine.
package mediaproc

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

const (
	// OCRTextMax is the maximum OCR rune length stored per image message.
	OCRTextMax = 2000
	// DocTextIndexMax is the maximum extracted document rune length stored for indexing.
	DocTextIndexMax = 4000
	// TranscriptTextMax is the maximum transcript rune length stored per voice message.
	TranscriptTextMax = 4000

	ocrTimeout           = 20 * time.Second
	visionCompileTimeout = 60 * time.Second
	minAlnumRunes        = 5
)

// helperSem bounds concurrent native helper processes (Vision, tesseract,
// pdftotext, pdftoppm, ffmpeg, sips, whisper-cli) so background indexing and
// batch media reads never overwhelm CPU or RAM.
var helperSem = make(chan struct{}, 2)

func withHelperSlot(ctx context.Context, fn func() error) error {
	select {
	case helperSem <- struct{}{}:
		defer func() { <-helperSem }()
	case <-ctx.Done():
		return ctx.Err()
	}
	return fn()
}

const visionSwiftSource = `import Foundation
import Vision
import ImageIO

guard CommandLine.arguments.count > 1 else { exit(2) }
let url = URL(fileURLWithPath: CommandLine.arguments[1])
guard let src = CGImageSourceCreateWithURL(url as CFURL, nil),
      let img = CGImageSourceCreateImageAtIndex(src, 0, nil) else {
  fputs("cannot decode image\n", stderr)
  exit(1)
}
let req = VNRecognizeTextRequest()
req.recognitionLevel = .accurate
req.usesLanguageCorrection = true
req.recognitionLanguages = ["ro-RO", "en-US"]
let handler = VNImageRequestHandler(cgImage: img, options: [:])
try handler.perform([req])
let lines = (req.results ?? []).compactMap { $0.topCandidates(1).first?.string }
print(lines.joined(separator: "\n"))
`

var (
	visionHash       = shortHash(visionSwiftSource)
	visionMu         sync.Mutex
	visionCompiled   = map[string]string{}
	visionFailed     = map[string]bool{}
	tesseractLangMu  sync.Mutex
	tesseractLangMap = map[string]string{}
	validLangRe      = regexp.MustCompile(`^[a-z]{2,4}(?:_[A-Za-z0-9]+)?$`)
)

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:12]
}

// FindBinary locates an executable on PATH or common macOS/Linux Homebrew prefixes.
func FindBinary(name string, extra ...string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	candidates := append([]string{
		"/opt/homebrew/bin/" + name,
		"/usr/local/bin/" + name,
		"/usr/bin/" + name,
	}, extra...)
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return c
		}
	}
	return ""
}

// VisionBinaryPath returns the deterministic path for the cached macOS Apple
// Vision OCR helper inside dataDir.
func VisionBinaryPath(dataDir string) string {
	if dataDir == "" {
		return ""
	}
	return filepath.Join(dataDir, "bin", "mezzenger-vision-ocr-"+visionHash)
}

func swiftcBin() string {
	if runtime.GOOS != "darwin" {
		return ""
	}
	return FindBinary("swiftc")
}

func tesseractBin() string {
	return FindBinary("tesseract")
}

// OCRAvailable reports whether Apple Vision (macOS) or tesseract is available.
func OCRAvailable(dataDir string) bool {
	if tesseractBin() != "" {
		return true
	}
	if runtime.GOOS == "darwin" && dataDir != "" {
		if p := VisionBinaryPath(dataDir); p != "" {
			if _, err := os.Stat(p); err == nil {
				return true
			}
		}
		return swiftcBin() != ""
	}
	return false
}

// OCRBackend names the preferred local OCR backend on this host.
func OCRBackend(dataDir string) string {
	if runtime.GOOS == "darwin" && dataDir != "" {
		if p := VisionBinaryPath(dataDir); p != "" {
			if _, err := os.Stat(p); err == nil {
				return "apple-vision"
			}
		}
		if swiftcBin() != "" {
			return "apple-vision"
		}
	}
	if tesseractBin() != "" {
		return "tesseract"
	}
	return "unavailable"
}

func ensureVisionBinary(ctx context.Context, dataDir string) string {
	if runtime.GOOS != "darwin" || dataDir == "" {
		return ""
	}
	binPath := VisionBinaryPath(dataDir)
	if info, err := os.Stat(binPath); err == nil && !info.IsDir() {
		return binPath
	}

	visionMu.Lock()
	defer visionMu.Unlock()
	if p, ok := visionCompiled[binPath]; ok {
		return p
	}
	if visionFailed[binPath] {
		return ""
	}
	if info, err := os.Stat(binPath); err == nil && !info.IsDir() {
		visionCompiled[binPath] = binPath
		return binPath
	}
	compiler := swiftcBin()
	if compiler == "" {
		visionFailed[binPath] = true
		return ""
	}
	binDir := filepath.Dir(binPath)
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		visionFailed[binPath] = true
		return ""
	}
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	suffix := hex.EncodeToString(rnd[:])
	srcPath := filepath.Join(binDir, "mezzenger-vision-ocr-"+suffix+".swift")
	tmpBin := filepath.Join(binDir, "mezzenger-vision-ocr-"+suffix+".tmp")
	defer func() {
		_ = os.Remove(srcPath)
		_ = os.Remove(tmpBin)
	}()
	if err := os.WriteFile(srcPath, []byte(visionSwiftSource), 0o600); err != nil {
		return ""
	}
	compileCtx, cancel := context.WithTimeout(ctx, visionCompileTimeout)
	defer cancel()
	cmd := exec.CommandContext(compileCtx, compiler, "-O", srcPath, "-o", tmpBin)
	if err := cmd.Run(); err != nil {
		if ctx.Err() == nil {
			visionFailed[binPath] = true
		}
		return ""
	}
	if err := os.Chmod(tmpBin, 0o700); err != nil {
		return ""
	}
	if err := os.Rename(tmpBin, binPath); err != nil {
		return ""
	}
	visionCompiled[binPath] = binPath
	return binPath
}

func tesseractLanguages(ctx context.Context, bin string) string {
	tesseractLangMu.Lock()
	if cached, ok := tesseractLangMap[bin]; ok {
		tesseractLangMu.Unlock()
		return cached
	}
	tesseractLangMu.Unlock()

	if env := strings.TrimSpace(os.Getenv("MEZZENGER_OCR_LANGS")); env != "" {
		tesseractLangMu.Lock()
		tesseractLangMap[bin] = env
		tesseractLangMu.Unlock()
		return env
	}

	lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(lctx, bin, "--list-langs").CombinedOutput()
	langs := map[string]bool{}
	var first string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if validLangRe.MatchString(line) {
			if first == "" {
				first = line
			}
			langs[line] = true
		}
	}
	pick := "eng"
	switch {
	case langs["eng"] && langs["ron"]:
		pick = "eng+ron"
	case langs["eng"]:
		pick = "eng"
	case langs["ron"]:
		pick = "ron"
	case first != "":
		pick = first
	}
	tesseractLangMu.Lock()
	tesseractLangMap[bin] = pick
	tesseractLangMu.Unlock()
	return pick
}

// CleanText normalizes extracted OCR/document/transcript text: strips control
// characters, collapses horizontal whitespace, drops pure-symbol noise lines,
// returns "" for textless outputs (<5 alphanumeric chars), and caps at maxRunes.
func CleanText(raw string, maxRunes int) string {
	if raw == "" {
		return ""
	}
	var cleanedLines []string
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		var b strings.Builder
		for _, r := range line {
			if r == '\t' || r == ' ' {
				b.WriteByte(' ')
				continue
			}
			if unicode.IsControl(r) {
				b.WriteByte(' ')
				continue
			}
			b.WriteRune(r)
		}
		norm := strings.Join(strings.Fields(b.String()), " ")
		if utf8.RuneCountInString(norm) < 2 {
			continue
		}
		hasAlnum := false
		for _, r := range norm {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				hasAlnum = true
				break
			}
		}
		if !hasAlnum {
			continue
		}
		cleanedLines = append(cleanedLines, norm)
	}
	joined := strings.TrimSpace(strings.Join(cleanedLines, "\n"))
	alnum := 0
	for _, r := range joined {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			alnum++
			if alnum >= minAlnumRunes {
				break
			}
		}
	}
	if alnum < minAlnumRunes {
		return ""
	}
	if maxRunes > 0 && utf8.RuneCountInString(joined) > maxRunes {
		return string([]rune(joined)[:maxRunes])
	}
	return joined
}

// OCRFile runs local OCR on a single image file on disk. Prefers macOS Apple
// Vision when available, falling back cleanly to tesseract.
func OCRFile(ctx context.Context, dataDir, imagePath string) (string, error) {
	if _, err := os.Stat(imagePath); err != nil {
		return "", err
	}
	if vision := ensureVisionBinary(ctx, dataDir); vision != "" {
		var stdout bytes.Buffer
		err := withHelperSlot(ctx, func() error {
			tctx, cancel := context.WithTimeout(ctx, ocrTimeout)
			defer cancel()
			cmd := exec.CommandContext(tctx, vision, imagePath)
			cmd.Stdout = &stdout
			return cmd.Run()
		})
		if err == nil {
			return CleanText(stdout.String(), OCRTextMax), nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		// Vision failed (e.g. animated WebP or unsupported format): fall back to tesseract.
	}
	return runTesseract(ctx, imagePath)
}

func runTesseract(ctx context.Context, imagePath string) (string, error) {
	bin := tesseractBin()
	if bin == "" {
		return "", errors.New("no local OCR engine available (Apple Vision / tesseract)")
	}
	langs := tesseractLanguages(ctx, bin)
	var stdout bytes.Buffer
	err := withHelperSlot(ctx, func() error {
		tctx, cancel := context.WithTimeout(ctx, ocrTimeout)
		defer cancel()
		cmd := exec.CommandContext(tctx, bin, imagePath, "stdout", "-l", langs)
		cmd.Stdout = &stdout
		return cmd.Run()
	})
	if err != nil {
		return "", err
	}
	return CleanText(stdout.String(), OCRTextMax), nil
}

// IsImageAttachment reports whether an attachment is an image or sticker suitable for OCR.
func IsImageAttachment(a store.Attachment) bool {
	if a.Path == "" {
		return false
	}
	if strings.HasPrefix(strings.ToLower(a.Mime), "image/") {
		return true
	}
	switch strings.ToLower(a.Kind) {
	case "image", "photo", "sticker":
		return true
	}
	ext := strings.ToLower(filepath.Ext(a.Path))
	switch ext {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".heic", ".heif", ".bmp", ".tiff":
		return true
	}
	return false
}

// OCRAttachments runs OCR across all image attachments of one message (supporting
// multi-photo albums) and joins non-empty extracted text up to OCRTextMax runes.
func OCRAttachments(ctx context.Context, dataDir string, atts []store.Attachment) (string, error) {
	var parts []string
	var lastErr error
	anyOK := false
	for _, a := range atts {
		if !IsImageAttachment(a) {
			continue
		}
		if _, err := os.Stat(a.Path); err != nil {
			lastErr = err
			continue
		}
		txt, err := OCRFile(ctx, dataDir, a.Path)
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
	if utf8.RuneCountInString(joined) > OCRTextMax {
		return string([]rune(joined)[:OCRTextMax]), nil
	}
	return joined, nil
}
