package mediaproc

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCleanText(t *testing.T) {
	in := "  Linia 1  \r\n\x00\n\n\n  Linia   2 \t cu text  \n"
	got := CleanText(in, 100)
	if got != "Linia 1\nLinia 2 cu text" {
		t.Fatalf("CleanText = %q", got)
	}
	clipped := CleanText("abcdef", 4)
	if clipped != "abcd" {
		t.Fatalf("CleanText clipped = %q", clipped)
	}
}

func TestParsePageRange(t *testing.T) {
	cases := []struct {
		spec    string
		from    int
		to      int
		wantErr bool
	}{
		{"", 1, 0, false},
		{"3", 3, 3, false},
		{"2-5", 2, 5, false},
		{"4-", 4, 0, false},
		{"-3", 1, 3, false},
		{"0", 0, 0, true},
		{"5-2", 0, 0, true},
		{"abc", 0, 0, true},
	}
	for _, tc := range cases {
		got, err := ParsePageRange(tc.spec)
		if (err != nil) != tc.wantErr {
			t.Fatalf("ParsePageRange(%q): err=%v wantErr=%v", tc.spec, err, tc.wantErr)
		}
		if err == nil && (got.From != tc.from || got.To != tc.to) {
			t.Fatalf("ParsePageRange(%q) = %+v, want %d..%d", tc.spec, got, tc.from, tc.to)
		}
	}
}

func makeZipFile(t *testing.T, dir, name string, entries map[string]string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for k, v := range entries {
		w, err := zw.Create(k)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestExtractDocuments(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()

	// DOCX
	docx := makeZipFile(t, dir, "contract.docx", map[string]string{
		"word/document.xml": `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>Contract adoptie</w:t></w:r></w:p><w:p><w:r><w:t>Microcip 642099</w:t></w:r></w:p></w:body></w:document>`,
	})
	res, err := ExtractDocument(ctx, docx, "", "contract.docx", PageRange{From: 1}, DocTextBudget)
	if err != nil || res.Format != "docx" || !strings.Contains(res.Text, "Contract adoptie") || !strings.Contains(res.Text, "642099") {
		t.Fatalf("docx extract = %+v err=%v", res, err)
	}

	// XLSX with shared strings + numbers
	xlsx := makeZipFile(t, dir, "lista.xlsx", map[string]string{
		"xl/workbook.xml":      `<workbook/>`,
		"xl/sharedStrings.xml": `<sst><si><t>Nume</t></si><si><t>Pret</t></si><si><t>Rex</t></si></sst>`,
		"xl/worksheets/sheet1.xml": `<worksheet><sheetData>` +
			`<row><c t="s"><v>0</v></c><c t="s"><v>1</v></c></row>` +
			`<row><c t="s"><v>2</v></c><c><v>250</v></c></row>` +
			`</sheetData></worksheet>`,
	})
	res, err = ExtractDocument(ctx, xlsx, "", "lista.xlsx", PageRange{From: 1}, DocTextBudget)
	if err != nil || res.Format != "xlsx" || !strings.Contains(res.Text, "Rex | 250") {
		t.Fatalf("xlsx extract = %+v err=%v", res, err)
	}

	// PPTX multi-slide pagination
	pptx := makeZipFile(t, dir, "deck.pptx", map[string]string{
		"ppt/presentation.xml":  `<presentation/>`,
		"ppt/slides/slide1.xml": `<sld><p><t>Slide Unu</t></p></sld>`,
		"ppt/slides/slide2.xml": `<sld><p><t>Slide Doi Detalii</t></p></sld>`,
	})
	res, err = ExtractDocument(ctx, pptx, "", "deck.pptx", PageRange{From: 2, To: 2}, DocTextBudget)
	if err != nil || res.Format != "pptx" || res.PagesTotal != 2 || res.Pages != "2" || !strings.Contains(res.Text, "Slide Doi") || strings.Contains(res.Text, "Slide Unu") {
		t.Fatalf("pptx extract = %+v err=%v", res, err)
	}

	// HTML strips scripts and tags
	htmlPath := filepath.Join(dir, "page.html")
	if err := os.WriteFile(htmlPath, []byte(`<html><head><script>alert(1)</script></head><body><h1>Buna ziua</h1><p>Factura &amp; chitanta</p></body></html>`), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err = ExtractDocument(ctx, htmlPath, "text/html", "page.html", PageRange{From: 1}, DocTextBudget)
	if err != nil || strings.Contains(res.Text, "alert") || !strings.Contains(res.Text, "Factura & chitanta") {
		t.Fatalf("html extract = %+v err=%v", res, err)
	}

	// Windows-1250 CSV (Romanian diacritics: "ță" in cp1250: 0xFE = ţ, 0xE3 = ă)
	csvPath := filepath.Join(dir, "export.csv")
	if err := os.WriteFile(csvPath, []byte{'c', 'h', 'i', 't', 'a', 'n', 0xFE, 0xE3, ',', '1', '0', '0'}, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err = ExtractDocument(ctx, csvPath, "text/csv", "export.csv", PageRange{From: 1}, DocTextBudget)
	if err != nil || !strings.Contains(res.Text, "chitan") || !strings.Contains(res.Text, "100") {
		t.Fatalf("cp1250 csv extract = %+v err=%v", res, err)
	}
}

func makePNGBytes(t *testing.T, w, h int, alpha bool) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			a := uint8(255)
			if alpha && x < w/2 {
				a = 0
			}
			img.SetNRGBA(x, y, color.NRGBA{R: uint8((x * 7) % 255), G: uint8((y * 11) % 255), B: 120, A: a})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func injectExifOrientation(jpegBytes []byte, orient uint16) []byte {
	// Build minimal APP1 Exif segment with little-endian TIFF IFD containing 0x0112.
	var tiff bytes.Buffer
	tiff.WriteString("II")
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(42))
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(8))
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(1))      // 1 entry
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(0x0112)) // Orientation
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(3))      // SHORT
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(1))      // count
	_ = binary.Write(&tiff, binary.LittleEndian, orient)
	_ = binary.Write(&tiff, binary.LittleEndian, uint16(0))
	_ = binary.Write(&tiff, binary.LittleEndian, uint32(0)) // next IFD

	payload := append([]byte("Exif\x00\x00"), tiff.Bytes()...)
	var out bytes.Buffer
	out.Write(jpegBytes[:2]) // SOI
	out.Write([]byte{0xFF, 0xE1})
	_ = binary.Write(&out, binary.BigEndian, uint16(len(payload)+2))
	out.Write(payload)
	out.Write(jpegBytes[2:])
	return out.Bytes()
}

func TestRenderImageBytesAndStripsAndExif(t *testing.T) {
	// Standard detail fits within StandardMaxEdge and StandardMaxBytes; alpha flattens on white.
	pngData := makePNGBytes(t, 1600, 1200, true)
	view, err := RenderImageBytes(pngData, "image/png", DetailStandard, 0)
	if err != nil {
		t.Fatal(err)
	}
	if view.Width > StandardMaxEdge || view.Height > StandardMaxEdge {
		t.Fatalf("standard dims = %dx%d", view.Width, view.Height)
	}
	if len(view.JPEG) > StandardMaxBytes {
		t.Fatalf("standard bytes = %d > %d", len(view.JPEG), StandardMaxBytes)
	}
	if view.OrigWidth != 1600 || view.OrigHeight != 1200 {
		t.Fatalf("orig dims = %dx%d", view.OrigWidth, view.OrigHeight)
	}

	// Tall scrolling screenshot -> vertical strips tiled into columns.
	tall := makePNGBytes(t, 300, 1800, false)
	tallView, err := RenderImageBytes(tall, "image/png", DetailStandard, 0)
	if err != nil {
		t.Fatal(err)
	}
	if tallView.Strips < 2 || tallView.StripLayout != "columns" {
		t.Fatalf("tall screenshot not tiled: %+v", tallView)
	}

	// Wide panorama -> horizontal strips tiled into rows.
	wide := makePNGBytes(t, 1800, 300, false)
	wideView, err := RenderImageBytes(wide, "image/png", DetailStandard, 0)
	if err != nil {
		t.Fatal(err)
	}
	if wideView.Strips < 2 || wideView.StripLayout != "rows" {
		t.Fatalf("wide image not tiled: %+v", wideView)
	}

	// EXIF Orientation 6 (90° CW): 400x200 landscape becomes 200x400 portrait.
	src := image.NewRGBA(image.Rect(0, 0, 400, 200))
	var jbuf bytes.Buffer
	if err := jpeg.Encode(&jbuf, src, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	rotated := injectExifOrientation(jbuf.Bytes(), 6)
	rotView, err := RenderImageBytes(rotated, "image/jpeg", DetailStandard, 0)
	if err != nil {
		t.Fatal(err)
	}
	if rotView.OrigWidth != 200 || rotView.OrigHeight != 400 {
		t.Fatalf("EXIF orientation 6 not applied: orig=%dx%d", rotView.OrigWidth, rotView.OrigHeight)
	}
}
