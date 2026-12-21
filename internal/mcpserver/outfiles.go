package mcpserver

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	_ "image/gif" // decode GIF headers and thumbnails
	"image/jpeg"
	_ "image/png" // decode PNG headers and thumbnails
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

// sendableTypes are the files a draft may carry, by sniffed content type.
// Text, archives, scripts and anything unknown are refused: a file goes to
// other people, and a private key or a config file must not be one click
// away from leaving the machine.
var sendableTypes = map[string]string{
	"image/jpeg":      "image",
	"image/png":       "image",
	"image/gif":       "image",
	"image/webp":      "image",
	"video/mp4":       "video",
	"video/quicktime": "video",
	"audio/mpeg":      "audio",
	"audio/mp4":       "audio",
	"audio/aac":       "audio",
	"audio/ogg":       "audio",
	"audio/wave":      "audio",
	"application/pdf": "file",
}

// extensionTypes resolves containers that content sniffing reports
// generically (MP4/MOV and M4A share a header family).
var extensionTypes = map[string]string{
	".mp4": "video/mp4", ".m4v": "video/mp4", ".mov": "video/quicktime",
	".m4a": "audio/mp4", ".aac": "audio/aac", ".mp3": "audio/mpeg", ".ogg": "audio/ogg", ".wav": "audio/wave",
	".webp": "image/webp",
}

// inspectDraftFile checks one local file for a message draft and returns
// what the preview shows and the sender re-checks. dataDir is mezzenger's own
// directory (archive, cookies, session), which is never sendable.
func inspectDraftFile(path, dataDir string) (store.DraftFile, []byte, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return store.DraftFile{}, nil, errors.New("empty file path")
	}
	if !filepath.IsAbs(path) {
		return store.DraftFile{}, nil, fmt.Errorf("%q: use an absolute path", path)
	}
	clean := filepath.Clean(path)
	real, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return store.DraftFile{}, nil, fmt.Errorf("%q: %w", path, err)
	}
	if err := sendablePath(real, dataDir); err != nil {
		return store.DraftFile{}, nil, fmt.Errorf("%q: %w", path, err)
	}
	info, err := os.Stat(real)
	if err != nil {
		return store.DraftFile{}, nil, fmt.Errorf("%q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return store.DraftFile{}, nil, fmt.Errorf("%q is not a regular file", path)
	}
	if info.Size() == 0 {
		return store.DraftFile{}, nil, fmt.Errorf("%q is empty", path)
	}
	if info.Size() > store.MaxDraftFileBytes {
		return store.DraftFile{}, nil, fmt.Errorf("%q is %s; Messenger takes at most 25 MB per file", path, formatBytes(info.Size()))
	}
	f, err := os.Open(real)
	if err != nil {
		return store.DraftFile{}, nil, fmt.Errorf("%q: %w", path, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, store.MaxDraftFileBytes+1))
	if err != nil {
		return store.DraftFile{}, nil, fmt.Errorf("%q: %w", path, err)
	}
	mime := sniffMime(data, real)
	kind, ok := sendableTypes[mime]
	if !ok {
		return store.DraftFile{}, nil, fmt.Errorf("%q is %s; only photos (JPEG, PNG, GIF, WebP), videos (MP4, MOV), audio (MP3, M4A, AAC, OGG, WAV) and PDF files can be sent", path, mime)
	}
	sum := sha256.Sum256(data)
	out := store.DraftFile{
		Path: real, Name: filepath.Base(real), Mime: mime, Kind: kind,
		Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:]),
	}
	var thumb []byte
	if kind == "image" {
		if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
			out.Width, out.Height = cfg.Width, cfg.Height
		}
		thumb = thumbnail(data, 256)
	}
	return out, thumb, nil
}

func sniffMime(data []byte, path string) string {
	mime := http.DetectContentType(data)
	if i := strings.IndexByte(mime, ';'); i >= 0 {
		mime = mime[:i]
	}
	ext := strings.ToLower(filepath.Ext(path))
	switch mime {
	case "application/octet-stream", "video/mp4", "audio/mp4", "video/webm", "audio/wave", "audio/aiff":
		// The sniffer is coarse for these containers; the extension decides
		// within the same family only.
		if byExt, ok := extensionTypes[ext]; ok && (mime == "application/octet-stream" || sameFamily(mime, byExt)) {
			return byExt
		}
	}
	return mime
}

func sameFamily(a, b string) bool {
	isAV := func(m string) bool { return strings.HasPrefix(m, "video/") || strings.HasPrefix(m, "audio/") }
	return isAV(a) && isAV(b)
}

// sendablePath refuses hidden files and folders, mezzenger's own data and
// the usual places for keys and credentials.
func sendablePath(path, dataDir string) error {
	home, _ := os.UserHomeDir()
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if strings.HasPrefix(part, ".") && part != "." && part != ".." {
			return errors.New("hidden files and files inside hidden folders cannot be sent")
		}
	}
	blocked := []string{}
	if dataDir != "" {
		if real, err := filepath.EvalSymlinks(dataDir); err == nil {
			blocked = append(blocked, real)
		}
		blocked = append(blocked, dataDir)
	}
	if home != "" {
		blocked = append(blocked, filepath.Join(home, "Library", "Keychains"), filepath.Join(home, "Library", "Application Support", "mezzenger"))
	}
	for _, dir := range blocked {
		if dir == "" {
			continue
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
			continue
		}
		// Received photos and files under media/ may be forwarded; the
		// archive, cookies and session next to them may not.
		if strings.HasPrefix(rel, "media/") && !strings.Contains(dir, "Keychains") {
			continue
		}
		return errors.New("files from mezzenger's own folder (other than media/) or the keychain cannot be sent")
	}
	return nil
}

// thumbnail returns a small JPEG of an image for the approval preview, or
// nil when it cannot be decoded (WebP has no decoder in the standard library).
func thumbnail(data []byte, maxSide int) []byte {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil
	}
	tw, th := w, h
	if w > maxSide || h > maxSide {
		if w >= h {
			tw, th = maxSide, max(1, h*maxSide/w)
		} else {
			tw, th = max(1, w*maxSide/h), maxSide
		}
	}
	out := image.NewRGBA(image.Rect(0, 0, tw, th))
	// Box filter: average the source pixels that fall in each target pixel.
	for y := 0; y < th; y++ {
		y0, y1 := b.Min.Y+y*h/th, b.Min.Y+max((y+1)*h/th, y*h/th+1)
		for x := 0; x < tw; x++ {
			x0, x1 := b.Min.X+x*w/tw, b.Min.X+max((x+1)*w/tw, x*w/tw+1)
			var r, g, bl, a, n uint64
			// Sample at most 4x4 points per target pixel to bound the cost.
			sy, sx := max(1, (y1-y0)/4), max(1, (x1-x0)/4)
			for yy := y0; yy < y1; yy += sy {
				for xx := x0; xx < x1; xx += sx {
					cr, cg, cb, ca := img.At(xx, yy).RGBA()
					r, g, bl, a, n = r+uint64(cr), g+uint64(cg), bl+uint64(cb), a+uint64(ca), n+1
				}
			}
			if n == 0 {
				continue
			}
			i := out.PixOffset(x, y)
			out.Pix[i], out.Pix[i+1], out.Pix[i+2], out.Pix[i+3] = uint8(r/n>>8), uint8(g/n>>8), uint8(bl/n>>8), uint8(a/n>>8)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, out, &jpeg.Options{Quality: 70}); err != nil {
		return nil
	}
	return buf.Bytes()
}
