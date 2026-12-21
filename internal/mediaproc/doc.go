package mediaproc

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

const (
	// DocTextBudget is the per-call character budget for get_media document reads.
	DocTextBudget = 12000

	docTimeout       = 20 * time.Second
	maxDocFileBytes  = 32 << 20
	maxPlainDocBytes = 4 << 20
	maxZipEntries    = 500
	maxZipInflated   = 64 << 20
	maxZipRatio      = 100
)

// PageRange specifies 1-based inclusive page/slide/part bounds. To == 0 means unbounded.
type PageRange struct {
	From int
	To   int
}

// ParsePageRange parses specs like "1", "2-4", "5-", or "-3".
func ParsePageRange(spec string) (PageRange, error) {
	s := strings.TrimSpace(spec)
	if s == "" {
		return PageRange{From: 1}, nil
	}
	left, right, hasDash := strings.Cut(s, "-")
	if !hasDash {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || n < 1 {
			return PageRange{}, fmt.Errorf("pages %q: use a positive page number or range like 1, 2-4, or 5-", spec)
		}
		return PageRange{From: n, To: n}, nil
	}
	from := 1
	if strings.TrimSpace(left) != "" {
		n, err := strconv.Atoi(strings.TrimSpace(left))
		if err != nil || n < 1 {
			return PageRange{}, fmt.Errorf("pages %q: start page must be a positive integer", spec)
		}
		from = n
	}
	to := 0
	if strings.TrimSpace(right) != "" {
		n, err := strconv.Atoi(strings.TrimSpace(right))
		if err != nil || n < 1 {
			return PageRange{}, fmt.Errorf("pages %q: end page must be a positive integer", spec)
		}
		if n < from {
			return PageRange{}, fmt.Errorf("pages %q: end page %d is before start page %d", spec, n, from)
		}
		to = n
	}
	return PageRange{From: from, To: to}, nil
}

// DocResult is the extracted text and pagination metadata of one document.
type DocResult struct {
	Format     string
	Text       string
	PagesTotal int
	Pages      string
	Unit       string // "page" | "slide" | "part"
	Truncated  bool
	Scanned    bool
	Note       string
}

// IsDocumentAttachment reports whether an attachment is a readable document.
func IsDocumentAttachment(a store.Attachment) bool {
	if a.Path == "" || IsImageAttachment(a) {
		return false
	}
	k := strings.ToLower(a.Kind)
	m := strings.ToLower(a.Mime)
	if k == "video" || k == "audio" || k == "voice" || strings.HasPrefix(m, "video/") || strings.HasPrefix(m, "audio/") {
		return false
	}
	return DetectDocFormat(a.Mime, a.Filename, a.Path) != ""
}

// DetectDocFormat classifies a file by MIME, filename extension, and magic bytes.
func DetectDocFormat(mime, filename, path string) string {
	base := strings.ToLower(strings.TrimSpace(strings.Split(mime, ";")[0]))
	ext := strings.ToLower(filepath.Ext(filename))
	if ext == "" && path != "" {
		ext = strings.ToLower(filepath.Ext(path))
	}
	switch base {
	case "application/pdf":
		return "pdf"
	case "application/vnd.openxmlformats-officedocument.wordprocessingml.document":
		return "docx"
	case "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":
		return "xlsx"
	case "application/vnd.openxmlformats-officedocument.presentationml.presentation":
		return "pptx"
	case "application/vnd.oasis.opendocument.text":
		return "odt"
	case "application/vnd.oasis.opendocument.spreadsheet":
		return "ods"
	case "application/vnd.oasis.opendocument.presentation":
		return "odp"
	case "text/html", "application/xhtml+xml":
		return "html"
	case "text/xml", "application/xml":
		return "xml"
	case "text/csv":
		return "csv"
	case "application/json":
		return "json"
	case "text/markdown":
		return "markdown"
	case "text/plain":
		return "text"
	}
	switch ext {
	case ".pdf":
		return "pdf"
	case ".docx":
		return "docx"
	case ".xlsx":
		return "xlsx"
	case ".pptx":
		return "pptx"
	case ".odt":
		return "odt"
	case ".ods":
		return "ods"
	case ".odp":
		return "odp"
	case ".html", ".htm":
		return "html"
	case ".xml":
		return "xml"
	case ".csv", ".tsv":
		return "csv"
	case ".json":
		return "json"
	case ".md", ".markdown":
		return "markdown"
	case ".txt", ".log":
		return "text"
	}
	if path != "" {
		if f, err := os.Open(path); err == nil {
			var head [8]byte
			n, _ := f.Read(head[:])
			_ = f.Close()
			if n >= 5 && bytes.Equal(head[:5], []byte("%PDF-")) {
				return "pdf"
			}
			if n >= 4 && bytes.Equal(head[:4], []byte("PK\x03\x04")) {
				return sniffZipOfficeFormat(path)
			}
		}
	}
	return ""
}

func sniffZipOfficeFormat(path string) string {
	r, err := zip.OpenReader(path)
	if err != nil {
		return ""
	}
	defer r.Close()
	for _, f := range r.File {
		switch {
		case f.Name == "word/document.xml":
			return "docx"
		case f.Name == "xl/workbook.xml":
			return "xlsx"
		case f.Name == "ppt/presentation.xml":
			return "pptx"
		case f.Name == "mimetype":
			if rc, err := f.Open(); err == nil {
				data, _ := io.ReadAll(io.LimitReader(rc, 128))
				_ = rc.Close()
				mt := strings.TrimSpace(string(data))
				switch mt {
				case "application/vnd.oasis.opendocument.text":
					return "odt"
				case "application/vnd.oasis.opendocument.spreadsheet":
					return "ods"
				case "application/vnd.oasis.opendocument.presentation":
					return "odp"
				}
			}
		}
	}
	return ""
}

// ExtractDocument extracts bounded text from a local document file.
func ExtractDocument(ctx context.Context, path, mime, filename string, pages PageRange, charBudget int) (DocResult, error) {
	format := DetectDocFormat(mime, filename, path)
	if format == "" {
		return DocResult{}, fmt.Errorf("unsupported document format (%s)", mime)
	}
	info, err := os.Stat(path)
	if err != nil {
		return DocResult{}, err
	}
	if info.Size() > maxDocFileBytes {
		return DocResult{Format: format}, fmt.Errorf("document is too large (%d MB; limit %d MB)", info.Size()>>20, maxDocFileBytes>>20)
	}
	if pages.From <= 0 {
		pages.From = 1
	}
	if charBudget <= 0 {
		charBudget = DocTextBudget
	}
	switch format {
	case "pdf":
		return extractPDF(ctx, path, pages, charBudget)
	case "docx":
		raw, err := extractDOCX(path)
		if err != nil {
			return DocResult{Format: format}, err
		}
		return paginateParts(format, raw, pages, charBudget), nil
	case "xlsx":
		raw, err := extractXLSX(path)
		if err != nil {
			return DocResult{Format: format}, err
		}
		return paginateParts(format, raw, pages, charBudget), nil
	case "pptx":
		slides, err := extractPPTX(path)
		if err != nil {
			return DocResult{Format: format}, err
		}
		return paginateSections(format, "slide", slides, pages, charBudget), nil
	case "odt", "ods", "odp":
		raw, err := extractODF(path)
		if err != nil {
			return DocResult{Format: format}, err
		}
		return paginateParts(format, raw, pages, charBudget), nil
	case "html":
		raw, err := readDecodedText(path)
		if err != nil {
			return DocResult{Format: format}, err
		}
		return paginateParts(format, stripHTML(raw), pages, charBudget), nil
	default:
		raw, err := readDecodedText(path)
		if err != nil {
			return DocResult{Format: format}, err
		}
		return paginateParts(format, raw, pages, charBudget), nil
	}
}

// ExtractDocumentForIndex extracts cleaned document text capped at DocTextIndexMax
// for FTS5 and semantic indexing.
func ExtractDocumentForIndex(ctx context.Context, path, mime, filename string) (string, error) {
	if DetectDocFormat(mime, filename, path) == "" {
		return "", nil
	}
	res, err := ExtractDocument(ctx, path, mime, filename, PageRange{From: 1}, DocTextIndexMax)
	if err != nil {
		return "", err
	}
	if res.Scanned {
		return "", nil
	}
	return CleanText(res.Text, DocTextIndexMax), nil
}

// ExtractDocAttachments extracts indexable text across all document attachments
// of one message.
func ExtractDocAttachments(ctx context.Context, atts []store.Attachment) (string, error) {
	var parts []string
	var lastErr error
	anyOK := false
	for _, a := range atts {
		if !IsDocumentAttachment(a) {
			continue
		}
		if _, err := os.Stat(a.Path); err != nil {
			lastErr = err
			continue
		}
		txt, err := ExtractDocumentForIndex(ctx, a.Path, a.Mime, a.Filename)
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
	if utf8.RuneCountInString(joined) > DocTextIndexMax {
		return string([]rune(joined)[:DocTextIndexMax]), nil
	}
	return joined, nil
}

func extractPDF(ctx context.Context, path string, pages PageRange, charBudget int) (DocResult, error) {
	bin := FindBinary("pdftotext")
	if bin == "" {
		return DocResult{Format: "pdf"}, errors.New("pdftotext (poppler) is not installed")
	}
	var stdout bytes.Buffer
	err := withHelperSlot(ctx, func() error {
		tctx, cancel := context.WithTimeout(ctx, docTimeout)
		defer cancel()
		cmd := exec.CommandContext(tctx, bin, "-enc", "UTF-8", path, "-")
		cmd.Stdout = &stdout
		return cmd.Run()
	})
	if err != nil {
		return DocResult{Format: "pdf"}, fmt.Errorf("pdftotext failed: %w", err)
	}
	raw := stdout.String()
	// pdftotext separates pages with form-feed (\f) and adds a trailing \f.
	pageTexts := strings.Split(raw, "\f")
	if len(pageTexts) > 1 && strings.TrimSpace(pageTexts[len(pageTexts)-1]) == "" {
		pageTexts = pageTexts[:len(pageTexts)-1]
	}
	if len(pageTexts) == 0 {
		pageTexts = []string{""}
	}
	hasAnyText := false
	for _, p := range pageTexts {
		if strings.TrimSpace(p) != "" {
			hasAnyText = true
			break
		}
	}
	if !hasAnyText {
		return DocResult{
			Format:     "pdf",
			PagesTotal: len(pageTexts),
			Unit:       "page",
			Scanned:    true,
			Note:       fmt.Sprintf("A scanned PDF with no text layer (%d page(s)).", len(pageTexts)),
		}, nil
	}
	return paginateSections("pdf", "page", pageTexts, pages, charBudget), nil
}

// RenderPDFPage renders a 1-based PDF page as a JPEG view via pdftoppm (poppler)
// or macOS Quick Look (page 1 fallback).
func RenderPDFPage(ctx context.Context, path string, page int, detail Detail, maxBytes int) (*ImageViewResult, error) {
	if page <= 0 {
		page = 1
	}
	edge := StandardMaxEdge
	if detail == DetailHigh {
		edge = HighMaxEdge
	}
	tmpDir, err := os.MkdirTemp("", "mezzenger-pdf-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)

	if bin := FindBinary("pdftoppm"); bin != "" {
		prefix := filepath.Join(tmpDir, "page")
		err = withHelperSlot(ctx, func() error {
			tctx, cancel := context.WithTimeout(ctx, docTimeout)
			defer cancel()
			return exec.CommandContext(tctx, bin,
				"-png", "-f", strconv.Itoa(page), "-l", strconv.Itoa(page),
				"-singlefile", "-scale-to", strconv.Itoa(edge), path, prefix).Run()
		})
		if err == nil {
			pngPath := prefix + ".png"
			if _, statErr := os.Stat(pngPath); statErr == nil {
				return RenderImageFile(ctx, pngPath, "image/png", detail, maxBytes)
			}
		}
	}
	if page == 1 {
		if ql := FindBinary("qlmanage"); ql != "" {
			err = withHelperSlot(ctx, func() error {
				tctx, cancel := context.WithTimeout(ctx, docTimeout)
				defer cancel()
				return exec.CommandContext(tctx, ql, "-t", "-s", strconv.Itoa(edge), "-o", tmpDir, path).Run()
			})
			if err == nil {
				entries, _ := os.ReadDir(tmpDir)
				for _, e := range entries {
					if strings.HasSuffix(strings.ToLower(e.Name()), ".png") {
						return RenderImageFile(ctx, filepath.Join(tmpDir, e.Name()), "image/png", detail, maxBytes)
					}
				}
			}
		}
	}
	return nil, errors.New("could not render PDF page")
}

func paginateSections(format, unit string, sections []string, pages PageRange, charBudget int) DocResult {
	total := len(sections)
	if pages.From > total {
		return DocResult{
			Format:     format,
			PagesTotal: total,
			Unit:       unit,
			Note:       fmt.Sprintf("Requested %s %d, but the document only has %d %s(s).", unit, pages.From, total, unit),
		}
	}
	end := total
	if pages.To > 0 && pages.To < end {
		end = pages.To
	}
	var b strings.Builder
	firstShown, lastShown := 0, 0
	truncated := false
	for p := pages.From; p <= end; p++ {
		sec := strings.TrimSpace(sections[p-1])
		header := fmt.Sprintf("--- %s %d ---\n", unit, p)
		block := header + sec
		if b.Len() > 0 {
			block = "\n\n" + block
		}
		if b.Len() > 0 && utf8.RuneCountInString(b.String())+utf8.RuneCountInString(block) > charBudget {
			truncated = true
			break
		}
		if utf8.RuneCountInString(block) > charBudget {
			runes := []rune(block)
			b.WriteString(string(runes[:charBudget]))
			truncated = true
			if firstShown == 0 {
				firstShown = p
			}
			lastShown = p
			break
		}
		b.WriteString(block)
		if firstShown == 0 {
			firstShown = p
		}
		lastShown = p
	}
	if lastShown < total {
		truncated = true
	}
	pageSpec := ""
	if firstShown > 0 {
		if firstShown == lastShown {
			pageSpec = strconv.Itoa(firstShown)
		} else {
			pageSpec = fmt.Sprintf("%d-%d", firstShown, lastShown)
		}
	}
	return DocResult{
		Format:     format,
		Text:       strings.TrimSpace(b.String()),
		PagesTotal: total,
		Pages:      pageSpec,
		Unit:       unit,
		Truncated:  truncated,
	}
}

func paginateParts(format, raw string, pages PageRange, charBudget int) DocResult {
	text := strings.TrimSpace(raw)
	if text == "" {
		return DocResult{Format: format, Unit: "part"}
	}
	runes := []rune(text)
	var parts []string
	for start := 0; start < len(runes); start += charBudget {
		end := min(len(runes), start+charBudget)
		parts = append(parts, string(runes[start:end]))
	}
	if len(parts) == 1 && pages.From == 1 {
		return DocResult{
			Format:     format,
			Text:       parts[0],
			PagesTotal: 1,
			Pages:      "1",
			Unit:       "part",
		}
	}
	return paginateSections(format, "part", parts, pages, charBudget)
}

func safeReadZip(path string) (map[string][]byte, error) {
	r, err := zip.OpenReader(path)
	if err != nil {
		return nil, fmt.Errorf("open zip: %w", err)
	}
	defer r.Close()
	if len(r.File) > maxZipEntries {
		return nil, fmt.Errorf("archive has too many entries (%d > %d)", len(r.File), maxZipEntries)
	}
	out := make(map[string][]byte, len(r.File))
	var total int64
	for _, f := range r.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if f.CompressedSize64 > 0 && f.UncompressedSize64/f.CompressedSize64 > maxZipRatio && f.UncompressedSize64 > 1<<20 {
			return nil, errors.New("archive rejected: suspicious compression ratio")
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		rem := maxZipInflated - total
		if rem <= 0 {
			_ = rc.Close()
			return nil, errors.New("archive rejected: exceeds inflated size limit")
		}
		data, err := io.ReadAll(io.LimitReader(rc, rem+1))
		_ = rc.Close()
		if err != nil {
			return nil, err
		}
		if int64(len(data)) > rem {
			return nil, errors.New("archive rejected: exceeds inflated size limit")
		}
		total += int64(len(data))
		out[f.Name] = data
	}
	return out, nil
}

func extractDOCX(path string) (string, error) {
	files, err := safeReadZip(path)
	if err != nil {
		return "", err
	}
	doc, ok := files["word/document.xml"]
	if !ok {
		return "", errors.New("invalid docx: missing word/document.xml")
	}
	return extractXMLText(doc, map[string]bool{"p": true, "tr": true, "br": true}, map[string]bool{"tc": true, "tab": true}), nil
}

func extractODF(path string) (string, error) {
	files, err := safeReadZip(path)
	if err != nil {
		return "", err
	}
	doc, ok := files["content.xml"]
	if !ok {
		return "", errors.New("invalid opendocument: missing content.xml")
	}
	return extractXMLText(doc, map[string]bool{"p": true, "h": true, "table-row": true, "line-break": true}, map[string]bool{"table-cell": true, "tab": true}), nil
}

var slideNumRe = regexp.MustCompile(`^ppt/slides/slide(\d+)\.xml$`)

func extractPPTX(path string) ([]string, error) {
	files, err := safeReadZip(path)
	if err != nil {
		return nil, err
	}
	type slide struct {
		num  int
		data []byte
	}
	var slides []slide
	for name, data := range files {
		if m := slideNumRe.FindStringSubmatch(name); m != nil {
			n, _ := strconv.Atoi(m[1])
			slides = append(slides, slide{num: n, data: data})
		}
	}
	sort.Slice(slides, func(i, j int) bool { return slides[i].num < slides[j].num })
	out := make([]string, 0, len(slides))
	for _, s := range slides {
		out = append(out, extractXMLText(s.data, map[string]bool{"p": true, "br": true}, map[string]bool{"tab": true}))
	}
	return out, nil
}

func extractXLSX(path string) (string, error) {
	files, err := safeReadZip(path)
	if err != nil {
		return "", err
	}
	var shared []string
	if raw, ok := files["xl/sharedStrings.xml"]; ok {
		shared = parseXLSXSharedStrings(raw)
	}
	sheetRe := regexp.MustCompile(`^xl/worksheets/sheet(\d+)\.xml$`)
	type sheet struct {
		num  int
		data []byte
	}
	var sheets []sheet
	for name, data := range files {
		if m := sheetRe.FindStringSubmatch(name); m != nil {
			n, _ := strconv.Atoi(m[1])
			sheets = append(sheets, sheet{num: n, data: data})
		}
	}
	sort.Slice(sheets, func(i, j int) bool { return sheets[i].num < sheets[j].num })
	var b strings.Builder
	for i, sh := range sheets {
		if i > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "--- sheet %d ---\n", sh.num)
		b.WriteString(parseXLSXSheet(sh.data, shared))
	}
	return b.String(), nil
}

func parseXLSXSharedStrings(data []byte) []string {
	dec := xml.NewDecoder(bytes.NewReader(data))
	var out []string
	var cur strings.Builder
	inSI := false
	inT := false
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == "si" {
				inSI = true
				cur.Reset()
			} else if inSI && t.Name.Local == "t" {
				inT = true
			}
		case xml.EndElement:
			if t.Name.Local == "t" {
				inT = false
			} else if t.Name.Local == "si" {
				inSI = false
				out = append(out, cur.String())
			}
		case xml.CharData:
			if inSI && inT {
				cur.Write(t)
			}
		}
	}
	return out
}

func parseXLSXSheet(data []byte, shared []string) string {
	dec := xml.NewDecoder(bytes.NewReader(data))
	var out strings.Builder
	var rowVals []string
	var cellType string
	var val strings.Builder
	inCell, inVal, inInline := false, false, false
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "row":
				rowVals = rowVals[:0]
			case "c":
				inCell = true
				cellType = ""
				val.Reset()
				for _, a := range t.Attr {
					if a.Name.Local == "t" {
						cellType = a.Value
					}
				}
			case "v":
				if inCell {
					inVal = true
				}
			case "t":
				if inCell {
					inInline = true
				}
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "v":
				inVal = false
			case "t":
				inInline = false
			case "c":
				if inCell {
					v := strings.TrimSpace(val.String())
					if cellType == "s" {
						if idx, err := strconv.Atoi(v); err == nil && idx >= 0 && idx < len(shared) {
							v = shared[idx]
						}
					}
					if v != "" {
						rowVals = append(rowVals, v)
					}
					inCell = false
				}
			case "row":
				if len(rowVals) > 0 {
					if out.Len() > 0 {
						out.WriteByte('\n')
					}
					out.WriteString(strings.Join(rowVals, " | "))
				}
			}
		case xml.CharData:
			if inVal || inInline {
				val.Write(t)
			}
		}
	}
	return out.String()
}

func extractXMLText(data []byte, breakTags, spaceTags map[string]bool) string {
	dec := xml.NewDecoder(bytes.NewReader(data))
	var b strings.Builder
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if spaceTags[t.Name.Local] && b.Len() > 0 {
				b.WriteByte('\t')
			}
		case xml.EndElement:
			if breakTags[t.Name.Local] && b.Len() > 0 {
				b.WriteByte('\n')
			}
		case xml.CharData:
			b.Write(t)
		}
	}
	return b.String()
}

func readDecodedText(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxPlainDocBytes))
	if err != nil {
		return "", err
	}
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	if utf8.Valid(data) {
		return string(data), nil
	}
	// Romanian Excel CSVs on Windows often use Windows-1250; fall back to Windows-1252.
	if decoded, err := charmap.Windows1250.NewDecoder().Bytes(data); err == nil {
		return string(decoded), nil
	}
	if decoded, err := charmap.Windows1252.NewDecoder().Bytes(data); err == nil {
		return string(decoded), nil
	}
	return string(data), nil
}

var (
	htmlScriptRe = regexp.MustCompile(`(?is)<(script|style)[^>]*>.*?</(script|style)>`)
	htmlBlockRe  = regexp.MustCompile(`(?i)</?(p|div|br|li|tr|h[1-6]|section|article|header|footer)[^>]*>`)
	htmlTagRe    = regexp.MustCompile(`<[^>]+>`)
)

func stripHTML(raw string) string {
	s := htmlScriptRe.ReplaceAllString(raw, " ")
	s = htmlBlockRe.ReplaceAllString(s, "\n")
	s = htmlTagRe.ReplaceAllString(s, " ")
	return html.UnescapeString(s)
}
