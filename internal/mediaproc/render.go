package mediaproc

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Detail selects standard vs high-resolution image rendering.
type Detail string

const (
	DetailStandard Detail = "standard"
	DetailHigh     Detail = "high"

	StandardMaxEdge     = 1024
	StandardMaxBytes    = 110 * 1024
	HighMaxEdge         = 2048
	HighMaxBytes        = 1500 * 1024
	PageBesideTextBytes = 60 * 1024
	MaxBatchItems       = 8
	MaxHighDetailBatch  = 4

	maxDecodePixels  = 100_000_000
	stripAspectRatio = 2.5
	maxStrips        = 6
	videoTimeout     = 25 * time.Second
)

// ImageViewResult is one rendered JPEG view sized for an MCP assistant.
type ImageViewResult struct {
	JPEG        []byte
	Width       int
	Height      int
	OrigWidth   int
	OrigHeight  int
	Detail      Detail
	Strips      int
	StripLayout string // "columns" | "rows"
}

// VideoSheetResult is a multi-frame JPEG contact sheet (or single frame) of a video.
type VideoSheetResult struct {
	JPEG            []byte
	Width           int
	Height          int
	DurationSeconds int
	FramesAt        []int
	Kind            string // "contact_sheet" | "frame"
}

// RenderImageFile decodes an image on disk (JPEG/PNG/GIF natively, HEIC/WebP/TIFF
// via macOS sips or ffmpeg) and returns a token-budgeted JPEG view.
func RenderImageFile(ctx context.Context, path, mime string, detail Detail, maxBytes int) (*ImageViewResult, error) {
	if detail == "" {
		detail = DetailStandard
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	res, err := RenderImageBytes(data, mime, detail, maxBytes)
	if err == nil {
		return res, nil
	}
	// Fallback conversion for HEIC, WebP, TIFF, BMP, etc. using sips (macOS) or ffmpeg.
	conv, convErr := convertToJPEG(ctx, path)
	if convErr != nil {
		return nil, err
	}
	return RenderImageBytes(conv, "image/jpeg", detail, maxBytes)
}

// RenderImageBytes decodes image bytes in memory and returns a JPEG view sized
// to detail and maxBytes (respecting EXIF orientation, flattening alpha onto
// white, and tiling long scrolling screenshots into legible strips).
func RenderImageBytes(data []byte, mime string, detail Detail, maxBytes int) (*ImageViewResult, error) {
	if detail == "" {
		detail = DetailStandard
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxDecodePixels {
		return nil, fmt.Errorf("image dimensions %dx%d out of safe decode bounds", cfg.Width, cfg.Height)
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if format == "jpeg" || strings.Contains(strings.ToLower(mime), "jpeg") || strings.Contains(strings.ToLower(mime), "jpg") {
		if orient := jpegExifOrientation(data); orient > 1 {
			img = applyExifOrientation(img, orient)
		}
	}
	rgba := flattenOnWhite(img)
	origW, origH := rgba.Bounds().Dx(), rgba.Bounds().Dy()

	maxEdge := StandardMaxEdge
	budget := StandardMaxBytes
	if detail == DetailHigh {
		maxEdge = HighMaxEdge
		budget = HighMaxBytes
	}
	if maxBytes > 0 && maxBytes < budget {
		budget = maxBytes
	}

	var composed *image.RGBA
	strips := 0
	layout := ""
	if origH > origW && float64(origH)/float64(origW) >= stripAspectRatio {
		composed, strips = tileVerticalStrips(rgba, maxEdge)
		layout = "columns"
	} else if origW > origH && float64(origW)/float64(origH) >= stripAspectRatio {
		composed, strips = tileHorizontalStrips(rgba, maxEdge)
		layout = "rows"
	} else {
		composed = resizeFit(rgba, maxEdge)
	}

	encoded, finalW, finalH, err := encodeJPEGWithinBudget(composed, budget)
	if err != nil {
		return nil, err
	}
	return &ImageViewResult{
		JPEG:        encoded,
		Width:       finalW,
		Height:      finalH,
		OrigWidth:   origW,
		OrigHeight:  origH,
		Detail:      detail,
		Strips:      strips,
		StripLayout: layout,
	}, nil
}

func convertToJPEG(ctx context.Context, path string) ([]byte, error) {
	tmpDir, err := os.MkdirTemp("", "mezzenger-img-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)
	outPath := filepath.Join(tmpDir, "converted.jpg")

	if runtime.GOOS == "darwin" {
		if sips := FindBinary("sips"); sips != "" {
			err = withHelperSlot(ctx, func() error {
				tctx, cancel := context.WithTimeout(ctx, 15*time.Second)
				defer cancel()
				return exec.CommandContext(tctx, sips, "-s", "format", "jpeg", "-s", "formatOptions", "90", path, "--out", outPath).Run()
			})
			if err == nil {
				if data, rerr := os.ReadFile(outPath); rerr == nil && len(data) > 0 {
					return data, nil
				}
			}
		}
	}
	if ff := FindBinary("ffmpeg"); ff != "" {
		err = withHelperSlot(ctx, func() error {
			tctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			return exec.CommandContext(tctx, ff, "-y", "-v", "error", "-i", path, "-frames:v", "1", outPath).Run()
		})
		if err == nil {
			if data, rerr := os.ReadFile(outPath); rerr == nil && len(data) > 0 {
				return data, nil
			}
		}
	}
	return nil, errors.New("image conversion helper unavailable")
}

// RenderVideoSheet extracts up to 6 evenly spaced frames from a video using
// ffmpeg and tiles them into a single JPEG contact sheet within the view budget.
func RenderVideoSheet(ctx context.Context, path string, detail Detail, maxBytes int) (*VideoSheetResult, error) {
	ff := FindBinary("ffmpeg")
	if ff == "" {
		return nil, errors.New("ffmpeg is not installed")
	}
	if detail == "" {
		detail = DetailStandard
	}
	dur := probeVideoDuration(ctx, path)
	var times []float64
	switch {
	case dur >= 6:
		for i := 0; i < 6; i++ {
			t := dur * (float64(i) + 0.5) / 6.0
			times = append(times, t)
		}
	case dur >= 2:
		for i := 0; i < 4; i++ {
			t := dur * (float64(i) + 0.5) / 4.0
			times = append(times, t)
		}
	default:
		times = []float64{0}
	}

	var frames []*image.RGBA
	var framesAt []int
	err := withHelperSlot(ctx, func() error {
		tctx, cancel := context.WithTimeout(ctx, videoTimeout)
		defer cancel()
		for _, sec := range times {
			var out bytes.Buffer
			args := []string{"-v", "error"}
			if sec > 0 {
				args = append(args, "-ss", fmt.Sprintf("%.2f", sec))
			}
			args = append(args, "-i", path, "-frames:v", "1", "-vf", "scale='min(480,iw)':-2", "-f", "image2pipe", "-vcodec", "mjpeg", "-")
			cmd := exec.CommandContext(tctx, ff, args...)
			cmd.Stdout = &out
			if runErr := cmd.Run(); runErr != nil {
				if tctx.Err() != nil {
					return tctx.Err()
				}
				continue
			}
			if img, _, derr := image.Decode(bytes.NewReader(out.Bytes())); derr == nil {
				frames = append(frames, flattenOnWhite(img))
				framesAt = append(framesAt, int(math.Round(sec)))
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(frames) == 0 {
		return nil, errors.New("could not extract video frames")
	}

	maxEdge := StandardMaxEdge
	budget := StandardMaxBytes
	if detail == DetailHigh {
		maxEdge = HighMaxEdge
		budget = HighMaxBytes
	}
	if maxBytes > 0 && maxBytes < budget {
		budget = maxBytes
	}

	var composed *image.RGBA
	kind := "frame"
	if len(frames) == 1 {
		composed = resizeFit(frames[0], maxEdge)
	} else {
		kind = "contact_sheet"
		composed = tileFramesGrid(frames, maxEdge)
	}
	encoded, w, h, err := encodeJPEGWithinBudget(composed, budget)
	if err != nil {
		return nil, err
	}
	return &VideoSheetResult{
		JPEG:            encoded,
		Width:           w,
		Height:          h,
		DurationSeconds: int(math.Round(dur)),
		FramesAt:        framesAt,
		Kind:            kind,
	}, nil
}

func probeVideoDuration(ctx context.Context, path string) float64 {
	bin := FindBinary("ffprobe")
	if bin == "" {
		return 0
	}
	tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(tctx, bin,
		"-v", "error", "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", path).Output()
	if err != nil {
		return 0
	}
	v, _ := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}

func tileFramesGrid(frames []*image.RGBA, maxEdge int) *image.RGBA {
	cols := 3
	if len(frames) <= 4 {
		cols = 2
	}
	rows := (len(frames) + cols - 1) / cols
	const gap = 4
	cellW := max(64, (maxEdge-(cols-1)*gap)/cols)
	fw, fh := frames[0].Bounds().Dx(), frames[0].Bounds().Dy()
	cellH := max(64, fh*cellW/max(1, fw))
	if rows*cellH+(rows-1)*gap > maxEdge {
		cellH = max(64, (maxEdge-(rows-1)*gap)/rows)
		cellW = max(64, fw*cellH/max(1, fh))
	}
	totalW := cols*cellW + (cols-1)*gap
	totalH := rows*cellH + (rows-1)*gap
	canvas := image.NewRGBA(image.Rect(0, 0, totalW, totalH))
	draw.Draw(canvas, canvas.Bounds(), &image.Uniform{color.RGBA{24, 24, 24, 255}}, image.Point{}, draw.Src)
	for i, f := range frames {
		r, c := i/cols, i%cols
		scaled := resizeExact(f, cellW, cellH)
		dst := image.Rect(c*(cellW+gap), r*(cellH+gap), c*(cellW+gap)+cellW, r*(cellH+gap)+cellH)
		draw.Draw(canvas, dst, scaled, image.Point{}, draw.Src)
	}
	return canvas
}

func tileVerticalStrips(src *image.RGBA, maxEdge int) (*image.RGBA, int) {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	n := int(math.Ceil(float64(h) / float64(w) / 1.5))
	n = max(2, min(maxStrips, n))
	overlap := max(1, h/(n*20))
	stripH := (h + overlap*(n-1) + n - 1) / n
	const gap = 4
	targetH := min(maxEdge, stripH)
	targetW := max(1, w*targetH/stripH)
	if n*targetW+(n-1)*gap > maxEdge {
		targetW = max(1, (maxEdge-(n-1)*gap)/n)
		targetH = max(1, stripH*targetW/w)
	}
	canvas := image.NewRGBA(image.Rect(0, 0, n*targetW+(n-1)*gap, targetH))
	draw.Draw(canvas, canvas.Bounds(), &image.Uniform{color.White}, image.Point{}, draw.Src)
	for i := 0; i < n; i++ {
		y0 := max(0, i*(stripH-overlap))
		y1 := min(h, y0+stripH)
		sub := src.SubImage(image.Rect(0, y0, w, y1)).(*image.RGBA)
		sh := max(1, (y1-y0)*targetW/w)
		scaled := resizeExact(sub, targetW, min(targetH, sh))
		x0 := i * (targetW + gap)
		draw.Draw(canvas, image.Rect(x0, 0, x0+targetW, scaled.Bounds().Dy()), scaled, image.Point{}, draw.Src)
	}
	return canvas, n
}

func tileHorizontalStrips(src *image.RGBA, maxEdge int) (*image.RGBA, int) {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	n := int(math.Ceil(float64(w) / float64(h) / 1.5))
	n = max(2, min(maxStrips, n))
	overlap := max(1, w/(n*20))
	stripW := (w + overlap*(n-1) + n - 1) / n
	const gap = 4
	targetW := min(maxEdge, stripW)
	targetH := max(1, h*targetW/stripW)
	if n*targetH+(n-1)*gap > maxEdge {
		targetH = max(1, (maxEdge-(n-1)*gap)/n)
		targetW = max(1, stripW*targetH/h)
	}
	canvas := image.NewRGBA(image.Rect(0, 0, targetW, n*targetH+(n-1)*gap))
	draw.Draw(canvas, canvas.Bounds(), &image.Uniform{color.White}, image.Point{}, draw.Src)
	for i := 0; i < n; i++ {
		x0 := max(0, i*(stripW-overlap))
		x1 := min(w, x0+stripW)
		sub := src.SubImage(image.Rect(x0, 0, x1, h)).(*image.RGBA)
		sw := max(1, (x1-x0)*targetH/h)
		scaled := resizeExact(sub, min(targetW, sw), targetH)
		y0 := i * (targetH + gap)
		draw.Draw(canvas, image.Rect(0, y0, scaled.Bounds().Dx(), y0+targetH), scaled, image.Point{}, draw.Src)
	}
	return canvas, n
}

func flattenOnWhite(img image.Image) *image.RGBA {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(out, out.Bounds(), &image.Uniform{color.White}, image.Point{}, draw.Src)
	draw.Draw(out, out.Bounds(), img, b.Min, draw.Over)
	return out
}

func resizeFit(src *image.RGBA, maxEdge int) *image.RGBA {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	if w <= maxEdge && h <= maxEdge {
		return src
	}
	var tw, th int
	if w >= h {
		tw, th = maxEdge, max(1, h*maxEdge/w)
	} else {
		tw, th = max(1, w*maxEdge/h), maxEdge
	}
	return resizeExact(src, tw, th)
}

func resizeExact(src *image.RGBA, tw, th int) *image.RGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w == tw && h == th && b.Min == (image.Point{}) {
		return src
	}
	out := image.NewRGBA(image.Rect(0, 0, tw, th))
	for y := 0; y < th; y++ {
		y0 := b.Min.Y + y*h/th
		y1 := b.Min.Y + max((y+1)*h/th, y*h/th+1)
		if y1 > b.Max.Y {
			y1 = b.Max.Y
		}
		sy := max(1, (y1-y0)/4)
		for x := 0; x < tw; x++ {
			x0 := b.Min.X + x*w/tw
			x1 := b.Min.X + max((x+1)*w/tw, x*w/tw+1)
			if x1 > b.Max.X {
				x1 = b.Max.X
			}
			sx := max(1, (x1-x0)/4)
			var r, g, bl, n uint64
			for yy := y0; yy < y1; yy += sy {
				rowOff := (yy - b.Min.Y) * src.Stride
				for xx := x0; xx < x1; xx += sx {
					off := rowOff + (xx-b.Min.X)*4
					r += uint64(src.Pix[off])
					g += uint64(src.Pix[off+1])
					bl += uint64(src.Pix[off+2])
					n++
				}
			}
			if n == 0 {
				continue
			}
			di := out.PixOffset(x, y)
			out.Pix[di] = uint8(r / n)
			out.Pix[di+1] = uint8(g / n)
			out.Pix[di+2] = uint8(bl / n)
			out.Pix[di+3] = 255
		}
	}
	return out
}

func encodeJPEGWithinBudget(img *image.RGBA, maxBytes int) ([]byte, int, int, error) {
	cur := img
	for attempt := 0; attempt < 5; attempt++ {
		for _, q := range []int{82, 70, 58, 46} {
			var buf bytes.Buffer
			if err := jpeg.Encode(&buf, cur, &jpeg.Options{Quality: q}); err != nil {
				return nil, 0, 0, err
			}
			if buf.Len() <= maxBytes || (attempt == 4 && q == 46) {
				return buf.Bytes(), cur.Bounds().Dx(), cur.Bounds().Dy(), nil
			}
		}
		w, h := cur.Bounds().Dx(), cur.Bounds().Dy()
		if w <= 256 && h <= 256 {
			var buf bytes.Buffer
			_ = jpeg.Encode(&buf, cur, &jpeg.Options{Quality: 42})
			return buf.Bytes(), w, h, nil
		}
		cur = resizeExact(cur, max(128, w*80/100), max(128, h*80/100))
	}
	return nil, 0, 0, errors.New("could not encode image")
}

// jpegExifOrientation extracts EXIF orientation tag (0x0112, values 1..8) from
// a JPEG APP1 segment without external dependencies.
func jpegExifOrientation(data []byte) int {
	if len(data) < 12 || data[0] != 0xFF || data[1] != 0xD8 {
		return 1
	}
	i := 2
	for i+4 < len(data) {
		if data[i] != 0xFF {
			return 1
		}
		marker := data[i+1]
		if marker == 0xDA || marker == 0xD9 {
			return 1
		}
		segLen := int(binary.BigEndian.Uint16(data[i+2 : i+4]))
		if segLen < 2 || i+2+segLen > len(data) {
			return 1
		}
		if marker == 0xE1 && segLen >= 16 {
			seg := data[i+4 : i+2+segLen]
			if bytes.HasPrefix(seg, []byte("Exif\x00\x00")) {
				return parseTIFFOrientation(seg[6:])
			}
		}
		i += 2 + segLen
	}
	return 1
}

func parseTIFFOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 1
	}
	var bo binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return 1
	}
	if bo.Uint16(tiff[2:4]) != 42 {
		return 1
	}
	ifdOff := int(bo.Uint32(tiff[4:8]))
	if ifdOff < 8 || ifdOff+2 > len(tiff) {
		return 1
	}
	count := int(bo.Uint16(tiff[ifdOff : ifdOff+2]))
	for j := 0; j < count; j++ {
		off := ifdOff + 2 + j*12
		if off+12 > len(tiff) {
			return 1
		}
		if bo.Uint16(tiff[off:off+2]) == 0x0112 {
			v := int(bo.Uint16(tiff[off+8 : off+10]))
			if v >= 1 && v <= 8 {
				return v
			}
			return 1
		}
	}
	return 1
}

func applyExifOrientation(img image.Image, orient int) image.Image {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	var dst *image.RGBA
	if orient >= 5 && orient <= 8 {
		dst = image.NewRGBA(image.Rect(0, 0, h, w))
	} else {
		dst = image.NewRGBA(image.Rect(0, 0, w, h))
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := img.At(b.Min.X+x, b.Min.Y+y)
			switch orient {
			case 2:
				dst.Set(w-1-x, y, c)
			case 3:
				dst.Set(w-1-x, h-1-y, c)
			case 4:
				dst.Set(x, h-1-y, c)
			case 5:
				dst.Set(y, x, c)
			case 6:
				dst.Set(h-1-y, x, c)
			case 7:
				dst.Set(h-1-y, w-1-x, c)
			case 8:
				dst.Set(y, w-1-x, c)
			default:
				dst.Set(x, y, c)
			}
		}
	}
	return dst
}
